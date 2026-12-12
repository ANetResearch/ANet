package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// options are the EasyTier-specific start options (the opts object).
// Unknown keys are ignored.
type options struct {
	Network      string          `json:"network"`
	Secret       string          `json:"secret"`
	VIP          string          `json:"vip"`
	VNet         string          `json:"vnet"`
	Secure       *bool           `json:"secure"`
	Transport    string          `json:"transport"`
	STUN         json.RawMessage `json:"stun"`
	UPnP         bool            `json:"upnp"`
	DisableP2P   bool            `json:"disable_p2p"`
	Advertise    []string        `json:"advertise"`
	RelayNetwork string          `json:"relay_network"`
	RelayMember  bool            `json:"relay_member"`
	ExtraArgs    []string        `json:"extra_args"`
	ReadyMS      float64         `json:"ready_timeout_ms"`
}

// peer is one bench peer: one endpoint, one easytier-core child.
type peer struct {
	out   *emitter
	level int

	startSeen atomic.Bool
	started   chan struct{} // closed when start has finished
	startErr  error

	// Set by start.
	role       string
	id         identity
	disableP2P bool            // opts.disable_p2p: no connectors to dialled peers either
	ownURLs    map[string]bool // this peer's own listener URLs, never added as connectors
	vip        netip.Prefix
	transport  string
	socks      string // 127.0.0.1:<port> of the child's SOCKS5 server
	svc        net.Listener
	cli        *cliRunner
	tmpDir     string

	mu         sync.Mutex
	core       *coreProc
	closing    bool
	conns      map[string]*conn
	nextConn   int
	connectors map[string]int  // listener URLs wanted as connectors, by use count
	added      map[string]bool // listener URLs easytier-core holds as connectors
	connOpMu   sync.Mutex      // serialises connector changes

	inbound atomic.Int64 // open inbound streams

	updMu sync.Mutex
	updCh chan struct{} // closed and replaced after every route refresh

	refreshMu sync.Mutex
	kick      chan struct{}
	fast      atomic.Int32 // wait_direct requests in progress

	stopOnce sync.Once
}

func newPeer(stdout io.Writer, level int) *peer {
	return &peer{
		out:        &emitter{w: bufio.NewWriter(stdout)},
		level:      level,
		started:    make(chan struct{}),
		conns:      map[string]*conn{},
		connectors: map[string]int{},
		added:      map[string]bool{},
		updCh:      make(chan struct{}),
		kick:       make(chan struct{}, 1),
	}
}

// start creates the endpoint: a relay (a public shared node) or a peer.
func (p *peer) start(req *request) (result, error) {
	var o options
	if len(req.Opts) > 0 && string(req.Opts) != "null" {
		if err := json.Unmarshal(req.Opts, &o); err != nil {
			return nil, fmt.Errorf("opts: %v", err)
		}
	}
	role := req.Role
	if role == "" {
		role = "peer"
	}
	if role != "peer" && role != "relay" {
		return nil, fmt.Errorf("unknown role %q", role)
	}
	p.role = role
	id, err := newIdentity(req.KeySeed)
	if err != nil {
		return nil, err
	}
	p.id = id
	if o.Network == "" {
		o.Network = defaultNetwork
	}
	if o.Secret == "" {
		o.Secret = defaultSecret(o.Network)
	}
	secure := o.Secure == nil || *o.Secure
	p.transport = o.Transport
	if p.transport == "" {
		p.transport = "udp"
	}
	if p.transport != "udp" && p.transport != "tcp" {
		return nil, fmt.Errorf("opts.transport %q: udp or tcp", p.transport)
	}
	listenIP := req.ListenIP
	if listenIP == "" {
		listenIP = "0.0.0.0"
	}
	if net.ParseIP(listenIP) == nil {
		return nil, fmt.Errorf("listen_ip %q is not an IP address", listenIP)
	}
	stun, err := stunArgs(o.STUN)
	if err != nil {
		return nil, err
	}
	ready := 20 * time.Second
	if o.ReadyMS > 0 {
		ready = time.Duration(o.ReadyMS * float64(time.Millisecond))
	}
	coreBin, err := findBinary("EASYTIER_CORE", "easytier-core")
	if err != nil {
		return nil, err
	}
	cliBin, err := findBinary("EASYTIER_CLI", "easytier-cli")
	if err != nil {
		return nil, err
	}

	port := req.Port
	if port == 0 {
		if port, err = freeDualPort(listenIP); err != nil {
			return nil, fmt.Errorf("listener port: %v", err)
		}
	}
	rpcPort, err := freeTCPPort("127.0.0.1")
	if err != nil {
		return nil, err
	}
	p.cli = newCLIRunner(cliBin, "127.0.0.1:"+strconv.Itoa(rpcPort))
	if p.tmpDir, err = os.MkdirTemp("", "peer-easytier-"); err != nil {
		return nil, err
	}

	network, secret := o.Network, o.Secret
	schemes := []string{"udp", "tcp"}
	args := []string{
		"--no-tun",
		"--rpc-portal", p.cli.rpc,
		"--instance-name", id.name,
		"--hostname", id.name,
		"--bind-device", "false",
		"--default-protocol", p.transport,
		"--console-log-level", "info",
	}
	for _, s := range schemes {
		args = append(args, "--listeners", s+"://"+net.JoinHostPort(listenIP, strconv.Itoa(port)))
	}
	if !o.UPnP {
		args = append(args, "--disable-upnp", "true")
	}
	if secure {
		args = append(args, "--secure-mode", "true")
	}
	if role == "relay" {
		if !o.RelayMember {
			// A public shared node: its own network, with a secret nobody
			// else holds. Members of other networks join through it.
			network = o.RelayNetwork
			if network == "" {
				network = defaultNetwork + "-relay"
			}
			secret = hex.EncodeToString(derive(id.seed, "relay-secret")[:16])
		}
	} else {
		if p.vip, err = virtualIP(o.VIP, o.VNet, id.seed); err != nil {
			return nil, err
		}
		if p.svc, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return nil, err
		}
		svcPort := strconv.Itoa(p.svc.Addr().(*net.TCPAddr).Port)
		socksPort, err := freeTCPPort("127.0.0.1")
		if err != nil {
			return nil, err
		}
		p.socks = "127.0.0.1:" + strconv.Itoa(socksPort)
		// The SOCKS5 flag binds every interface; the configuration file
		// binds it to the loopback address only.
		conf := filepath.Join(p.tmpDir, "socks5.toml")
		if err := os.WriteFile(conf, []byte("socks5_proxy = \"socks5://"+p.socks+"\"\n"), 0o600); err != nil {
			return nil, err
		}
		args = append(args,
			"--config-file", conf,
			"--ipv4", p.vip.String(),
			// Only the service port is open to other members: an empty
			// whitelist would expose every localhost port of this host.
			"--tcp-whitelist", svcPort,
			"--udp-whitelist", svcPort,
		)
		if req.Relay != "" {
			u, err := pickRelayURL(req.Relay, p.transport)
			if err != nil {
				return nil, err
			}
			args = append(args, "--peers", u)
		}
		if o.DisableP2P {
			args = append(args, "--disable-p2p", "true")
			p.disableP2P = true
		}
	}
	args = append(args, "--network-name", network)
	args = append(args, o.ExtraArgs...)
	args = append(args, stun...) // last: the flag takes a variable number of values
	env := childEnv("ET_NETWORK_SECRET=" + secret)
	if secure {
		env = append(env, "ET_LOCAL_PRIVATE_KEY="+id.privateKey)
	}

	t0 := time.Now()
	core, err := startCore(coreBin, args, env, p.coreLine)
	if err != nil {
		return nil, fmt.Errorf("easytier-core: %v", err)
	}
	p.mu.Lock()
	p.core = core
	closing := p.closing
	p.mu.Unlock()
	if closing {
		core.stop(3 * time.Second)
		return nil, fmt.Errorf("stopped during start")
	}
	p.logf(levelInfo, "easytier-core pid %d started (%s, network %s, secure %v)", core.pid, role, network, secure)

	deadline := t0.Add(ready)
	node, err := p.waitNode(deadline)
	if err != nil {
		return nil, err
	}
	p.logf(levelInfo, "easytier-core answered after %.0f ms", ms(time.Since(t0)))

	hosts := advertisedHosts(listenIP, o.Advertise)
	var peerID string
	if secure {
		peerID = id.publicKey
	} else {
		peerID = strconv.FormatInt(int64(node.PeerID), 10)
	}
	if role == "relay" {
		return result{
			"peer_id": peerID,
			"addr":    strings.Join(listenerURLs(schemes, hosts, port), ","),
		}, nil
	}

	go p.serveStreams(p.svc)
	go p.monitor()
	if req.Relay != "" {
		if err := p.waitLinked(deadline); err != nil {
			return nil, err
		}
		p.logf(levelInfo, "connected to the relay after %.0f ms", ms(time.Since(t0)))
	}
	own := listenerURLs(schemes, hosts, port)
	p.ownURLs = map[string]bool{}
	for _, u := range own {
		p.ownURLs[u] = true
	}
	var urls []string
	if req.Direct == nil || *req.Direct {
		urls = own
	}
	return result{
		"peer_id": peerID,
		"addr":    formatAddr(p.vip.Addr(), p.svc.Addr().(*net.TCPAddr).Port, urls),
	}, nil
}

// stunArgs maps opts.stun: absent or empty disables STUN (no traffic to
// public servers), "default" keeps EasyTier's own list, and a list of
// servers replaces it.
func stunArgs(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return []string{"--stun-servers"}, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "default":
			return nil, nil
		case "", "none":
			return []string{"--stun-servers"}, nil
		}
		return []string{"--stun-servers", s}, nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf(`opts.stun: "default", "none", a server or a list of servers`)
	}
	return append([]string{"--stun-servers"}, list...), nil
}

// pickRelayURL chooses the relay listener URL for this peer's transport.
func pickRelayURL(relay, transport string) (string, error) {
	var first string
	for _, u := range strings.Split(relay, ",") {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if first == "" {
			first = u
		}
		if strings.HasPrefix(u, transport+"://") {
			return u, nil
		}
	}
	if first == "" {
		return "", fmt.Errorf("relay %q lists no listener URL", relay)
	}
	return first, nil
}

// waitNode polls the RPC portal until easytier-core answers.
func (p *peer) waitNode(deadline time.Time) (nodeInfo, error) {
	var last error
	for time.Now().Before(deadline) {
		if p.core.exited() {
			return nodeInfo{}, fmt.Errorf("%s", p.core.exitReport())
		}
		n, err := p.cli.node(5 * time.Second)
		if err == nil {
			return n, nil
		}
		last = err
		time.Sleep(50 * time.Millisecond)
	}
	return nodeInfo{}, fmt.Errorf("easytier-core did not answer in time: %v", last)
}

// waitLinked waits until the node holds a live connection to the relay.
func (p *peer) waitLinked(deadline time.Time) error {
	var last error
	for time.Now().Before(deadline) {
		if p.core.exited() {
			return fmt.Errorf("%s", p.core.exitReport())
		}
		v, err := p.cli.peers(5 * time.Second)
		if err == nil && v.linked {
			return nil
		}
		last = err
		time.Sleep(50 * time.Millisecond)
	}
	if last != nil {
		return fmt.Errorf("no connection to the relay in time: %v", last)
	}
	return fmt.Errorf("no connection to the relay in time")
}

// coreLine receives each output line of easytier-core. Connection events
// trigger an immediate route refresh; the line itself reaches standard
// error only at debug level.
func (p *peer) coreLine(line string) {
	if strings.Contains(line, "peer connection added") || strings.Contains(line, "peer connection removed") ||
		strings.Contains(line, "new peer added") || strings.Contains(line, "peer removed") {
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
	p.logf(levelDebug, "easytier-core: %s", line)
}

// shutdown closes every connection and stops easytier-core. It is safe to
// call more than once and from any goroutine.
func (p *peer) shutdown() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.closing = true
		p.mu.Unlock()
		if p.startSeen.Load() {
			select {
			case <-p.started:
			case <-time.After(30 * time.Second):
			}
		}
		p.mu.Lock()
		conns := make([]*conn, 0, len(p.conns))
		for _, c := range p.conns {
			conns = append(conns, c)
		}
		p.conns = map[string]*conn{}
		core := p.core
		p.mu.Unlock()
		for _, c := range conns {
			c.closeStreams()
		}
		if p.svc != nil {
			p.svc.Close()
		}
		if core != nil {
			core.stop(5 * time.Second)
			p.logf(levelInfo, "easytier-core pid %d stopped", core.pid)
		}
		if p.tmpDir != "" {
			os.RemoveAll(p.tmpDir)
		}
	})
}

// stats reports memory, connections, streams and EasyTier's byte counters.
func (p *peer) stats() result {
	rss := vmRSS("self")
	p.mu.Lock()
	core := p.core
	nconns := len(p.conns)
	var streams int64
	for _, c := range p.conns {
		streams += int64(c.streamCount())
	}
	p.mu.Unlock()
	streams += p.inbound.Load()
	var wire any
	if core != nil && !core.exited() {
		rss += vmRSS(strconv.Itoa(core.pid))
		if w, err := p.wire(); err == nil {
			wire = w
		} else {
			p.logf(levelDebug, "wire counters: %v", err)
		}
	}
	return result{"rss_kb": rss, "conns": nconns, "streams": streams, "wire": wire}
}

// wire sums the byte counters of every live EasyTier connection of this
// node, including the connections a shared node holds for foreign networks.
func (p *peer) wire() (map[string]int64, error) {
	if p.cli == nil {
		return nil, fmt.Errorf("not started")
	}
	v, err := p.cli.peers(5 * time.Second)
	if err != nil {
		return nil, err
	}
	all := v.conns
	if p.role == "relay" {
		f, err := p.cli.foreignConns(5 * time.Second)
		if err != nil {
			return nil, err
		}
		all = append(all, f...)
	}
	seen := map[string]bool{}
	var tx, rx int64
	for _, c := range all {
		if c.ConnID != "" {
			if seen[c.ConnID] {
				continue
			}
			seen[c.ConnID] = true
		}
		tx += int64(c.Stats.TxBytes)
		rx += int64(c.Stats.RxBytes)
	}
	return map[string]int64{"tx": tx, "rx": rx}, nil
}

// ms converts a duration to milliseconds, rounded to the microsecond.
func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

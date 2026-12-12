package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	noise "github.com/libp2p/go-libp2p/p2p/security/noise"
	tls "github.com/libp2p/go-libp2p/p2p/security/tls"
	quic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/quicreuse"
	"github.com/libp2p/go-libp2p/x/rate"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// Relay limits: the libp2p defaults reset a circuit after 128 KiB in either
// direction or 2 minutes. These keep circuits limited (so they are marked
// Limited, as a production hub's would be) but far above any bench run.
const (
	relayLimitData     = 1 << 40 // bytes per direction per circuit
	relayLimitDuration = 24 * time.Hour
	relayMaxSlots      = 4096 // reservations in all, per IP and per ASN
	relayMaxCircuits   = 1024 // open circuits per peer
	startTimeout       = 20 * time.Second
	dcutrArmTimeout    = 6 * time.Second
)

// stackOpts are the libp2p-specific start options (the "opts" object).
// Unknown keys are ignored.
type stackOpts struct {
	// Transports limits listening and dialling to "quic" and/or "tcp".
	// Default: both.
	Transports []string `json:"transports"`
	// Security selects the handshake offered first on TCP and on relayed
	// connections: "noise" (default) or "tls". QUIC always uses TLS 1.3.
	Security string `json:"security"`
	// HolePunch enables DCUtR (default true on role peer).
	HolePunch *bool `json:"holepunch"`
	// PublicCIDRs are IP ranges this process treats as public addresses.
	// DCUtR only exchanges and dials public addresses; a NAT lab whose
	// outside network uses private, CGNAT or benchmark ranges lists them
	// here. Default: none.
	PublicCIDRs []string `json:"public_cidrs"`
	// AutoNATv2 runs the AutoNAT v2 client and server. Default false.
	AutoNATv2 bool `json:"autonat_v2"`
	// RelayBuffer is the relay's per-circuit, per-direction copy buffer in
	// bytes (role relay). Default: libp2p's 2048.
	RelayBuffer int `json:"relay_buffer"`
	// ConnRateLimit keeps go-libp2p's default limit on new connections per
	// IP address (0.2 per second per IPv4 address after a burst; loopback
	// exempt). Off by default: the bench dials one peer many times in quick
	// succession, which the limit refuses with "rate limit exceeded".
	ConnRateLimit bool `json:"conn_rate_limit"`
}

type node struct {
	h    host.Host
	role string
	log  *slog.Logger
	emit func(map[string]any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	relayInfo *peer.AddrInfo // the static relay of a peer, if any
	relayDown chan struct{}  // signalled when the connection to the relay closes

	mu      sync.Mutex
	handles map[string]*handle
	nextID  int
	change  chan struct{} // closed and replaced when any connection opens or closes
}

// handle is one "conn" of the protocol: the association with one remote
// peer made by a dial. Streams go over the connection libp2p prefers for
// that peer (a direct one once it exists, else the relayed one).
type handle struct {
	id     string
	peer   peer.ID
	dialed time.Time
	closed bool
	held   []network.Stream
	path   string // last path reported, for path events
}

func startNode(req *request, log *slog.Logger, emit func(map[string]any)) (*node, result, error) {
	role := req.Role
	if role == "" {
		role = "peer"
	}
	if role != "peer" && role != "relay" {
		return nil, nil, fmt.Errorf("unknown role %q", role)
	}
	var opts stackOpts
	if len(req.Opts) > 0 && string(req.Opts) != "null" {
		if err := json.Unmarshal(req.Opts, &opts); err != nil {
			return nil, nil, fmt.Errorf("opts: %w", err)
		}
	}
	if err := treatAsPublic(opts.PublicCIDRs); err != nil {
		return nil, nil, err
	}
	useQUIC, useTCP, err := transportsFrom(opts.Transports)
	if err != nil {
		return nil, nil, err
	}
	key, err := identityKey(req.KeySeed)
	if err != nil {
		return nil, nil, err
	}
	port, err := intArg("port", req.Port, 0, 0, 65535)
	if err != nil {
		return nil, nil, err
	}
	listen, err := listenAddrs(req.ListenIP, int(port), useQUIC, useTCP)
	if err != nil {
		return nil, nil, err
	}

	// No resource-manager or connection-manager limits: the bench needs
	// 256 inbound connections and hundreds of streams on one connection,
	// beyond libp2p's auto-scaled defaults (and its 160/192 connection
	// trimming).
	lo := []libp2p.Option{
		libp2p.Identity(key),
		libp2p.ListenAddrs(listen...),
		libp2p.Muxer(yamux.ID, yamux.DefaultTransport),
		libp2p.ConnectionManager(connmgr.NullConnMgr{}),
		libp2p.DisableMetrics(),
	}
	if useQUIC {
		lo = append(lo,
			libp2p.QUICReuse(quicreuse.NewConnManager, quicreuse.OverrideListenUDP(listenUDPCounted)),
			libp2p.Transport(quic.NewTransport))
	}
	if useTCP {
		lo = append(lo, libp2p.Transport(newCountedTCP))
	}
	switch strings.ToLower(opts.Security) {
	case "", "noise":
		lo = append(lo, libp2p.Security(noise.ID, noise.New), libp2p.Security(tls.ID, tls.New))
	case "tls":
		lo = append(lo, libp2p.Security(tls.ID, tls.New), libp2p.Security(noise.ID, noise.New))
	default:
		return nil, nil, fmt.Errorf("unknown security %q", opts.Security)
	}
	if opts.AutoNATv2 {
		lo = append(lo, libp2p.EnableAutoNATv2())
	}
	holePunch := role == "peer" && (opts.HolePunch == nil || *opts.HolePunch)
	ctx, cancel := context.WithCancel(context.Background())
	n := &node{
		role:      role,
		log:       log,
		emit:      emit,
		ctx:       ctx,
		cancel:    cancel,
		handles:   map[string]*handle{},
		change:    make(chan struct{}),
		relayDown: make(chan struct{}, 1),
	}
	switch role {
	case "relay":
		res := relay.DefaultResources()
		res.Limit = &relay.RelayLimit{Duration: relayLimitDuration, Data: relayLimitData}
		res.MaxReservations = relayMaxSlots
		res.MaxReservationsPerIP = relayMaxSlots
		res.MaxReservationsPerASN = relayMaxSlots
		res.MaxCircuits = relayMaxCircuits
		if opts.RelayBuffer > 0 {
			res.BufferSize = opts.RelayBuffer
		}
		// The relay service starts only on a host that believes it is
		// public; on a lab or loopback address nothing would tell it so.
		lo = append(lo, libp2p.EnableRelayService(relay.WithResources(res)), libp2p.ForceReachabilityPublic())
	case "peer":
		lo = append(lo, libp2p.EnableRelay())
		if holePunch {
			lo = append(lo, libp2p.EnableHolePunching(holepunch.WithTracer(hpTracer{log})))
		}
	}

	if req.Relay != "" && role == "peer" {
		ai, err := parsePeerAddr(req.Relay)
		if err != nil {
			cancel()
			return nil, nil, fmt.Errorf("relay: %w", err)
		}
		if len(ai.Addrs) == 0 {
			cancel()
			return nil, nil, errors.New("relay: no addresses")
		}
		n.relayInfo = &ai
	}

	var rmOpts []rcmgr.Option
	if !opts.ConnRateLimit {
		rmOpts = append(rmOpts, rcmgr.WithConnRateLimiters(&rate.Limiter{}))
	}
	rm, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(rcmgr.InfiniteLimits), rmOpts...)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	h, err := libp2p.New(append(lo, libp2p.ResourceManager(rm))...)
	if err != nil {
		_ = rm.Close()
		cancel()
		return nil, nil, err
	}
	n.h = h
	h.SetStreamHandler(protoID, n.serveStream)
	h.Network().Notify(&network.NotifyBundle{
		ConnectedF:    func(_ network.Network, c network.Conn) { n.connChanged(c) },
		DisconnectedF: func(_ network.Network, c network.Conn) { n.connChanged(c) },
	})

	var circuits []string
	if n.relayInfo != nil {
		sctx, scancel := context.WithTimeout(ctx, startTimeout)
		rsv, err := n.reserve(sctx)
		scancel()
		if err != nil {
			n.close()
			return nil, nil, err
		}
		log.Info("relay slot reserved", "relay", n.relayInfo.ID, "expires", rsv.Expiration.Format(time.RFC3339),
			"limit_data", rsv.LimitData, "limit_duration", rsv.LimitDuration.String())
		n.wg.Add(1)
		go n.keepReservation(rsv.Expiration)
		for _, a := range n.relayInfo.Addrs {
			circuits = append(circuits, fmt.Sprintf("%s/p2p/%s/p2p-circuit/p2p/%s", a, n.relayInfo.ID, h.ID()))
		}
	}

	direct := req.Direct == nil || *req.Direct
	var parts []string
	if role == "relay" || direct {
		for _, a := range directAddrs(h) {
			parts = append(parts, fmt.Sprintf("%s/p2p/%s", a, h.ID()))
		}
	}
	parts = append(parts, circuits...)
	if len(parts) == 0 {
		parts = []string{"/p2p/" + h.ID().String()}
	}
	addr := strings.Join(parts, ",")
	res := result{"peer_id": h.ID().String(), "addr": addr}
	if role == "peer" && holePunch {
		res["dcutr"] = n.armDCUtR()
	}
	log.Info("started", "role", role, "peer_id", h.ID(), "addr", addr)
	return n, res, nil
}

// armDCUtR waits until libp2p's hole punching service is active. The
// service arms only once the host knows a public address of its own, and
// it looks for one with a back-off of 250 ms up to 5 s; a relayed
// connection that arrives before then is never upgraded. When a public
// address is to be expected (a public listen address, or a public relay
// that will report the address it observes), start waits for the service
// for up to 6 s, so that the first dial after start finds it armed. It
// reports whether the service is active.
func (n *node) armDCUtR() bool {
	expect := false
	for _, a := range directAddrs(n.h) {
		expect = expect || manet.IsPublicAddr(a)
	}
	if n.relayInfo != nil {
		for _, a := range n.relayInfo.Addrs {
			expect = expect || manet.IsPublicAddr(a)
		}
	}
	armed := func() bool { return slices.Contains(n.h.Mux().Protocols(), holepunch.Protocol) }
	if !expect {
		return armed()
	}
	t0 := time.Now()
	for !armed() {
		if time.Since(t0) > dcutrArmTimeout {
			n.log.Warn("DCUtR not active after start", "waited_ms", ms(time.Since(t0)))
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
	n.log.Info("DCUtR active", "after_ms", ms(time.Since(t0)))
	return true
}

// identityKey derives the Ed25519 identity from 64 hexadecimal digits used
// as the RFC 8032 seed, or makes a random one.
func identityKey(seedHex string) (crypto.PrivKey, error) {
	if seedHex == "" {
		k, _, err := crypto.GenerateEd25519Key(nil)
		return k, err
	}
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("key_seed must be 64 hexadecimal digits")
	}
	return crypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(seed))
}

func transportsFrom(names []string) (useQUIC, useTCP bool, err error) {
	if len(names) == 0 {
		return true, true, nil
	}
	for _, t := range names {
		switch strings.ToLower(t) {
		case "quic", "quic-v1":
			useQUIC = true
		case "tcp":
			useTCP = true
		default:
			return false, false, fmt.Errorf("unknown transport %q", t)
		}
	}
	return useQUIC, useTCP, nil
}

func listenAddrs(ip string, port int, useQUIC, useTCP bool) ([]ma.Multiaddr, error) {
	if ip == "" {
		ip = "0.0.0.0"
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return nil, fmt.Errorf("listen_ip %q is not an IP address", ip)
	}
	family := "ip6"
	if parsed.To4() != nil {
		family = "ip4"
	}
	var out []ma.Multiaddr
	if useQUIC {
		a, err := ma.NewMultiaddr(fmt.Sprintf("/%s/%s/udp/%d/quic-v1", family, parsed, port))
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if useTCP {
		a, err := ma.NewMultiaddr(fmt.Sprintf("/%s/%s/tcp/%d", family, parsed, port))
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// directAddrs are the host's own socket addresses, with unspecified listen
// addresses expanded to the interface addresses; IPv6 link-local addresses
// are left out since a dial string carries no zone.
func directAddrs(h host.Host) []ma.Multiaddr {
	all, err := h.Network().InterfaceListenAddresses()
	if err != nil {
		all = h.Network().ListenAddresses()
	}
	var out []ma.Multiaddr
	for _, a := range all {
		if manet.IsIP6LinkLocal(a) || isCircuit(a) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// parsePeerAddr reads an addr string: multiaddrs ending in /p2p/<id>,
// separated by commas or white space, all for the same peer.
func parsePeerAddr(s string) (peer.AddrInfo, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
	if len(fields) == 0 {
		return peer.AddrInfo{}, errors.New("empty addr")
	}
	var ai peer.AddrInfo
	for _, f := range fields {
		m, err := ma.NewMultiaddr(f)
		if err != nil {
			return peer.AddrInfo{}, fmt.Errorf("addr %q: %w", f, err)
		}
		tpt, id := peer.SplitAddr(m)
		if id == "" {
			return peer.AddrInfo{}, fmt.Errorf("addr %q has no /p2p/ identity", f)
		}
		if ai.ID != "" && ai.ID != id {
			return peer.AddrInfo{}, errors.New("addr names more than one peer")
		}
		ai.ID = id
		if len(tpt) > 0 {
			ai.Addrs = append(ai.Addrs, tpt)
		}
	}
	return ai, nil
}

// treatAsPublic removes the given ranges from go-multiaddr's private and
// unroutable tables, so that libp2p classifies addresses in them as public.
func treatAsPublic(cidrs []string) error {
	if len(cidrs) == 0 {
		return nil
	}
	var nets []*net.IPNet
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return fmt.Errorf("public_cidrs: %w", err)
		}
		nets = append(nets, n)
	}
	keep := func(list []*net.IPNet) []*net.IPNet {
		var out []*net.IPNet
		for _, r := range list {
			overlap := false
			for _, n := range nets {
				if r.Contains(n.IP) || n.Contains(r.IP) {
					overlap = true
					break
				}
			}
			if !overlap {
				out = append(out, r)
			}
		}
		return out
	}
	manet.Private4 = keep(manet.Private4)
	manet.Private6 = keep(manet.Private6)
	manet.Unroutable4 = keep(manet.Unroutable4)
	manet.Unroutable6 = keep(manet.Unroutable6)
	return nil
}

// reserve connects to the static relay and takes a slot on it.
func (n *node) reserve(ctx context.Context) (*client.Reservation, error) {
	ai := *n.relayInfo
	if err := n.h.Connect(ctx, ai); err != nil {
		return nil, fmt.Errorf("connect to relay: %w", err)
	}
	rsv, err := client.Reserve(ctx, n.h, ai)
	if err != nil {
		return nil, fmt.Errorf("reserve on relay: %w", err)
	}
	return rsv, nil
}

// keepReservation refreshes the slot halfway to its expiry, and at once
// when the connection to the relay closes.
func (n *node) keepReservation(expires time.Time) {
	defer n.wg.Done()
	backoff := time.Second
	for {
		wait := time.Until(expires) / 2
		if wait < 5*time.Second {
			wait = 5 * time.Second
		}
		t := time.NewTimer(wait)
		select {
		case <-n.ctx.Done():
			t.Stop()
			return
		case <-n.relayDown:
			t.Stop()
		case <-t.C:
		}
		for {
			ctx, cancel := context.WithTimeout(n.ctx, startTimeout)
			rsv, err := n.reserve(ctx)
			cancel()
			if err == nil {
				expires = rsv.Expiration
				backoff = time.Second
				n.log.Debug("relay slot refreshed", "expires", expires.Format(time.RFC3339))
				break
			}
			if n.ctx.Err() != nil {
				return
			}
			n.log.Warn("relay slot refresh failed", "err", err, "retry_in", backoff.String())
			select {
			case <-n.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 30*time.Second)
		}
	}
}

// connChanged runs on every connection opened or closed.
func (n *node) connChanged(c network.Conn) {
	n.mu.Lock()
	close(n.change)
	n.change = make(chan struct{})
	n.mu.Unlock()
	if n.relayInfo != nil && c.RemotePeer() == n.relayInfo.ID && c.IsClosed() {
		select {
		case n.relayDown <- struct{}{}:
		default:
		}
	}
	// Path events are computed off the notification goroutine.
	go n.reportPath(c.RemotePeer())
}

// changed returns a channel closed at the next connection change.
func (n *node) changed() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.change
}

func (n *node) reportPath(p peer.ID) {
	path, _ := n.pathTo(p)
	var events []map[string]any
	n.mu.Lock()
	for _, hd := range n.handles {
		if hd.peer == p && !hd.closed && hd.path != "" && hd.path != path {
			hd.path = path
			events = append(events, map[string]any{"event": "path", "conn": hd.id, "path": path})
		}
	}
	n.mu.Unlock()
	for _, e := range events {
		n.emit(e)
	}
}

// pathTo names the path new streams to p take: "direct" when any direct
// connection exists (libp2p prefers it), "relay" when only relayed ones do.
func (n *node) pathTo(p peer.ID) (string, network.Conn) {
	var relayed network.Conn
	for _, c := range n.h.Network().ConnsToPeer(p) {
		if c.IsClosed() {
			continue
		}
		if isRelayed(c) {
			if relayed == nil {
				relayed = c
			}
			continue
		}
		return "direct", c
	}
	if relayed != nil {
		return "relay", relayed
	}
	return "unknown", nil
}

// isRelayed: a Circuit Relay v2 connection is marked Limited when the
// relay sets limits, and its remote address always holds /p2p-circuit.
func isRelayed(c network.Conn) bool {
	return c.Stat().Limited || isCircuit(c.RemoteMultiaddr())
}

func isCircuit(a ma.Multiaddr) bool {
	_, err := a.ValueForProtocol(ma.P_CIRCUIT)
	return err == nil
}

func (n *node) close() {
	n.cancel()
	n.mu.Lock()
	for _, hd := range n.handles {
		hd.closed = true
		for _, s := range hd.held {
			_ = s.Reset()
		}
		hd.held = nil
	}
	n.mu.Unlock()
	if err := n.h.Close(); err != nil {
		n.log.Warn("closing host", "err", err)
	}
	n.wg.Wait()
}

// hpTracer logs DCUtR events to standard error.
type hpTracer struct{ log *slog.Logger }

func (t hpTracer) Trace(evt *holepunch.Event) {
	t.log.Info("dcutr", "type", evt.Type, "remote", evt.Remote, "detail", fmt.Sprintf("%+v", evt.Evt))
}

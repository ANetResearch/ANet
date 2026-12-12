// Shared bench-peer core for the overlay stacks (Ironwood and Pinecone).
//
// This file is kept byte-identical in tools/netbench/peers/ironwood and
// tools/netbench/peers/pinecone; TestCommonFileInSync checks it. Only
// overlay.go differs between the two modules.
//
// The core implements tools/netbench/PROTOCOL.md: a line-delimited JSON
// request/response protocol on standard input and output, TCP links between
// overlay nodes, QUIC (quic-go) layered on the overlay's packet connection,
// and the E/S/H stream services.

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/url"
	"os"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	alpn = "anet-netbench/1"

	// QUIC never builds packets larger than 1452 bytes (quic-go
	// protocol.MaxPacketBufferSize). The overlay datagram MTU is far larger,
	// and Path MTU discovery is unavailable on a non-UDP packet connection, so
	// the packet size is fixed at this value from the first packet.
	quicPacketSize = 1452
	quicMinPacket  = 1200

	defaultDialTimeout = 15 * time.Second
	defaultKeepalive   = 15 * time.Second
	defaultIdleTimeout = 30 * time.Second

	linkHandshakeTimeout = 10 * time.Second
	linkStartWait        = 5 * time.Second
	closeFlushDelay      = 50 * time.Millisecond
	maxEchoFrame         = 16 << 20
)

// ---------------------------------------------------------------------------
// Addresses and logging

// keyAddr is an overlay address: an ed25519 public key. It is comparable, so
// quic-go may use it freely; the overlay adapters translate it to and from
// the stack's own address type.
type keyAddr [ed25519.PublicKeySize]byte

func (k keyAddr) Network() string { return "ed25519" }
func (k keyAddr) String() string  { return hex.EncodeToString(k[:]) }

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

const (
	levelDebug = iota
	levelInfo
	levelWarn
	levelError
)

var logLevel = levelInfo

func logf(level int, format string, args ...any) {
	if level >= logLevel {
		log.Printf(format, args...)
	}
}

func parseLevel(s string) int {
	switch strings.ToLower(s) {
	case "debug", "trace":
		return levelDebug
	case "warn", "warning":
		return levelWarn
	case "error":
		return levelError
	}
	return levelInfo
}

func msSince(t time.Time) float64 { return durMs(time.Since(t)) }
func durMs(d time.Duration) float64 {
	return float64(d.Nanoseconds()) / 1e6
}
func msDur(ms float64) time.Duration { return time.Duration(ms * float64(time.Millisecond)) }

// ---------------------------------------------------------------------------
// Link connections and wire accounting

var wireTx, wireRx atomic.Uint64

// linkConn wraps a link socket: it counts every byte read and written and
// signals when the connection has been closed by anyone (the overlay closes
// it when the link fails).
type linkConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func newLinkConn(c net.Conn) *linkConn {
	return &linkConn{Conn: c, closed: make(chan struct{})}
}

func (c *linkConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	wireRx.Add(uint64(n))
	return n, err
}

func (c *linkConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	wireTx.Add(uint64(n))
	return n, err
}

func (c *linkConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}

type linkKind byte

const (
	kindOverlay linkKind = 1 // configured link (opts.links, relay)
	kindDirect  linkKind = 2 // link opened by dial towards a peer's own URL
)

type link struct {
	key      keyAddr
	kind     linkKind
	outbound bool
	uri      string
	conn     *linkConn
	refs     int // connections holding a direct link opened by dial
}

// ---------------------------------------------------------------------------
// Protocol messages

type request struct {
	ID         int64           `json:"id"`
	Op         string          `json:"op"`
	Role       string          `json:"role"`
	ListenIP   string          `json:"listen_ip"`
	Port       float64         `json:"port"`
	Relay      string          `json:"relay"`
	Direct     *bool           `json:"direct"`
	KeySeed    string          `json:"key_seed"`
	Opts       json.RawMessage `json:"opts"`
	Addr       string          `json:"addr"`
	TimeoutMs  *float64        `json:"timeout_ms"`
	Fresh      *bool           `json:"fresh"`
	Conn       string          `json:"conn"`
	Size       *float64        `json:"size"`
	Count      *float64        `json:"count"`
	IntervalMs float64         `json:"interval_ms"`
	Bytes      float64         `json:"bytes"`
	Chunk      float64         `json:"chunk"`
	Streams    float64         `json:"streams"`
}

// startOptions holds the stack-specific `opts` of `start`. Unknown keys are
// ignored.
type startOptions struct {
	Links         []string `json:"links"`
	Encrypted     bool     `json:"encrypted"`
	KeepaliveMs   *float64 `json:"keepalive_ms"`
	IdleTimeoutMs *float64 `json:"idle_timeout_ms"`
}

type output struct {
	mu sync.Mutex
	w  *bufio.Writer
}

func (o *output) send(v map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		logf(levelError, "encode response: %v", err)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.w.Write(b)
	o.w.WriteByte('\n')
	o.w.Flush()
}

// ---------------------------------------------------------------------------
// Node state

type qconn struct {
	handle    string
	remote    keyAddr
	qc        *quic.Conn
	dialStart time.Time
	viaLink   bool  // the target's addr listed a link URL and a link was used
	dlink     *link // direct link reference held by this connection
	holds     []*quic.Stream
	closed    bool
	lastPath  string
	directAt  time.Time
}

type node struct {
	out *output

	mu      sync.Mutex
	started bool
	priv    ed25519.PrivateKey
	pub     keyAddr
	role    string
	urls    []string

	ov    overlay
	tr    *quic.Transport
	qln   *quic.Listener
	tcpLn net.Listener
	cert  tls.Certificate

	keepalive   time.Duration
	idleTimeout time.Duration
	packetSize  uint16

	ctx    context.Context
	cancel context.CancelFunc

	links  map[keyAddr]map[*link]struct{}
	linkCh chan struct{} // closed and replaced whenever the link set changes
	conns  map[string]*qconn
	live   map[*quic.Conn]struct{}
	nextID uint64

	streams  atomic.Int64
	shutOnce sync.Once
}

func newNode(out *output) *node {
	ctx, cancel := context.WithCancel(context.Background())
	return &node{
		out:    out,
		ctx:    ctx,
		cancel: cancel,
		links:  make(map[keyAddr]map[*link]struct{}),
		linkCh: make(chan struct{}),
		conns:  make(map[string]*qconn),
		live:   make(map[*quic.Conn]struct{}),
	}
}

// ---------------------------------------------------------------------------
// Main loop

func main() {
	stdio := flag.Bool("stdio", false, "speak the bench peer protocol on standard input and output")
	level := flag.String("log-level", "info", "log level: debug, info, warn, error")
	flag.Parse()
	log.SetOutput(os.Stderr)
	log.SetPrefix("peer-" + stackName + ": ")
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if !*stdio {
		fmt.Fprintf(os.Stderr, "usage: peer-%s --stdio [--log-level info]\n", stackName)
		os.Exit(2)
	}
	logLevel = parseLevel(*level)
	os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")

	// Diagnostics: NETBENCH_CPUPROFILE=<file> writes a CPU profile until exit.
	if path := os.Getenv("NETBENCH_CPUPROFILE"); path != "" {
		if f, err := os.Create(path); err == nil && pprof.StartCPUProfile(f) == nil {
			exitHook = func() { pprof.StopCPUProfile(); f.Close() }
		}
	}

	out := &output{w: bufio.NewWriter(os.Stdout)}
	n := newNode(out)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			var idOnly struct {
				ID *int64 `json:"id"`
			}
			if json.Unmarshal(line, &idOnly) == nil && idOnly.ID != nil {
				out.send(map[string]any{"id": *idOnly.ID, "ok": false, "error": "malformed request: " + err.Error()})
			} else {
				out.send(map[string]any{"event": "log", "level": "error", "msg": "malformed request: " + err.Error()})
			}
			continue
		}
		switch req.Op {
		case "start":
			n.reply(&req)
		case "stop":
			out.send(map[string]any{"id": req.ID, "ok": true})
			n.shutdown()
			exit(0)
		default:
			go n.reply(&req)
		}
	}
	n.shutdown()
	exit(0)
}

var exitHook func()

func exit(code int) {
	if exitHook != nil {
		exitHook()
	}
	os.Exit(code)
}

func (n *node) reply(req *request) {
	res, err := n.handle(req)
	if err != nil {
		n.out.send(map[string]any{"id": req.ID, "ok": false, "error": err.Error()})
		return
	}
	if res == nil {
		res = map[string]any{}
	}
	res["id"] = req.ID
	res["ok"] = true
	n.out.send(res)
}

func (n *node) handle(req *request) (map[string]any, error) {
	if req.Op == "start" {
		return n.opStart(req)
	}
	n.mu.Lock()
	started := n.started
	n.mu.Unlock()
	if !started {
		return nil, errors.New("not started")
	}
	switch req.Op {
	case "dial":
		return n.opDial(req)
	case "path":
		return n.opPath(req)
	case "wait_direct":
		return n.opWaitDirect(req)
	case "rtt":
		return n.opRTT(req)
	case "send":
		return n.opSend(req)
	case "hold":
		return n.opHold(req)
	case "close":
		return n.opClose(req)
	case "stats":
		return n.opStats()
	}
	return nil, fmt.Errorf("unknown op %q", req.Op)
}

// ---------------------------------------------------------------------------
// start

func (n *node) opStart(req *request) (map[string]any, error) {
	n.mu.Lock()
	if n.started {
		n.mu.Unlock()
		return nil, errors.New("already started")
	}
	n.mu.Unlock()

	role := req.Role
	if role == "" {
		role = "peer"
	}
	if role != "peer" && role != "relay" {
		return nil, fmt.Errorf("unknown role %q", role)
	}
	direct := true
	if req.Direct != nil {
		direct = *req.Direct
	}
	var opts startOptions
	if len(req.Opts) > 0 && !bytes.Equal(req.Opts, []byte("null")) {
		if err := json.Unmarshal(req.Opts, &opts); err != nil {
			return nil, fmt.Errorf("opts: %w", err)
		}
	}

	var priv ed25519.PrivateKey
	if req.KeySeed != "" {
		seed, err := hex.DecodeString(req.KeySeed)
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, errors.New("key_seed must be 64 hexadecimal digits")
		}
		priv = ed25519.NewKeyFromSeed(seed)
	} else {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		priv = k
	}
	var pub keyAddr
	copy(pub[:], priv.Public().(ed25519.PublicKey))

	n.keepalive = defaultKeepalive
	if opts.KeepaliveMs != nil {
		n.keepalive = msDur(*opts.KeepaliveMs)
	}
	n.idleTimeout = defaultIdleTimeout
	if opts.IdleTimeoutMs != nil && *opts.IdleTimeoutMs > 0 {
		n.idleTimeout = msDur(*opts.IdleTimeoutMs)
	}

	// Configured link targets: opts.links and the relay.
	var targets [][]string
	for _, u := range opts.Links {
		targets = append(targets, []string{u})
	}
	if req.Relay != "" {
		_, _, rurls, err := parseAddr(req.Relay)
		if err != nil || len(rurls) == 0 {
			return nil, fmt.Errorf("relay: no link URL in %q", req.Relay)
		}
		targets = append(targets, rurls)
	}
	for _, t := range targets {
		for _, u := range t {
			if _, err := parseLinkURL(u); err != nil {
				return nil, err
			}
		}
	}

	cert, err := makeCert(priv)
	if err != nil {
		return nil, fmt.Errorf("certificate: %w", err)
	}

	// Link listener.
	ip := req.ListenIP
	if ip == "" {
		ip = "0.0.0.0"
	}
	tcpLn, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(int(req.Port))))
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	port := tcpLn.Addr().(*net.TCPAddr).Port
	urls := listenURLs(ip, port)

	// Overlay and QUIC on top of it.
	ov, err := newOverlay(priv, opts)
	if err != nil {
		tcpLn.Close()
		return nil, fmt.Errorf("overlay: %w", err)
	}
	mtu := ov.mtu()
	if mtu < quicMinPacket {
		ov.close()
		tcpLn.Close()
		return nil, fmt.Errorf("overlay MTU %d is below the QUIC minimum of %d", mtu, quicMinPacket)
	}
	ps := quicPacketSize
	if mtu < ps {
		ps = mtu
	}

	n.mu.Lock()
	n.priv, n.pub, n.role, n.urls = priv, pub, role, urls
	n.cert, n.ov, n.tcpLn, n.packetSize = cert, ov, tcpLn, uint16(ps)
	n.mu.Unlock()

	n.tr = &quic.Transport{Conn: ov.packetConn()}
	qln, err := n.tr.Listen(n.serverTLS(), n.quicConfig(defaultDialTimeout))
	if err != nil {
		ov.close()
		tcpLn.Close()
		return nil, fmt.Errorf("quic listen: %w", err)
	}
	n.qln = qln

	n.mu.Lock()
	n.started = true
	n.mu.Unlock()

	go n.acceptLinks()
	go n.acceptQUIC()

	// Configured links: opts.links and the relay. start answers once each
	// has finished its first attempt (bounded), so that a scenario that
	// starts nodes in order finds the overlay links in place.
	var firsts []chan struct{}
	for _, t := range targets {
		ch := make(chan struct{})
		firsts = append(firsts, ch)
		go n.keepLink(t, ch)
	}
	deadline := time.After(linkStartWait)
wait:
	for _, ch := range firsts {
		select {
		case <-ch:
		case <-deadline:
			break wait
		}
	}

	var addr string
	switch {
	case role == "relay":
		addr = strings.Join(urls, ",")
	case direct:
		addr = pub.String() + "@" + strings.Join(urls, ",")
	default:
		addr = pub.String()
	}
	logf(levelInfo, "started %s %s, links on %s, packet size %d", role, pub, strings.Join(urls, ","), ps)
	return map[string]any{"peer_id": pub.String(), "addr": addr}, nil
}

func listenURLs(ip string, port int) []string {
	p := strconv.Itoa(port)
	parsed := net.ParseIP(ip)
	if parsed == nil || !parsed.IsUnspecified() {
		return []string{"tcp://" + net.JoinHostPort(ip, p)}
	}
	v4only := parsed.To4() != nil
	var v4, v6 []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsLoopback() {
				continue
			}
			if ipn.IP.To4() != nil {
				v4 = append(v4, "tcp://"+net.JoinHostPort(ipn.IP.String(), p))
			} else if !v4only {
				v6 = append(v6, "tcp://"+net.JoinHostPort(ipn.IP.String(), p))
			}
		}
	}
	all := append(v4, v6...)
	if len(all) == 0 {
		return []string{"tcp://" + net.JoinHostPort("127.0.0.1", p)}
	}
	return all
}

// parseAddr splits a dial string: "<hex key>", "<hex key>@<url>[,<url>...]"
// or "<url>[,<url>...]" (a relay's addr, whose key is learned on linking).
func parseAddr(s string) (key keyAddr, haveKey bool, urls []string, err error) {
	s = strings.TrimSpace(s)
	keyPart, urlPart := s, ""
	if i := strings.IndexByte(s, '@'); i >= 0 {
		keyPart, urlPart = s[:i], s[i+1:]
	} else if strings.Contains(s, "://") {
		keyPart, urlPart = "", s
	}
	if keyPart != "" {
		b, derr := hex.DecodeString(keyPart)
		if derr != nil || len(b) != len(key) {
			return key, false, nil, fmt.Errorf("bad key in addr %q", s)
		}
		copy(key[:], b)
		haveKey = true
	}
	for _, u := range strings.Split(urlPart, ",") {
		if u = strings.TrimSpace(u); u != "" {
			urls = append(urls, u)
		}
	}
	if !haveKey && len(urls) == 0 {
		return key, false, nil, fmt.Errorf("empty addr")
	}
	return key, haveKey, urls, nil
}

func parseLinkURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("link URL %q: %w", s, err)
	}
	if u.Scheme != "tcp" {
		return "", fmt.Errorf("link URL %q: only tcp:// is supported", s)
	}
	if u.Hostname() == "" || u.Port() == "" {
		return "", fmt.Errorf("link URL %q: host and port required", s)
	}
	return u.Host, nil
}

// ---------------------------------------------------------------------------
// TLS and QUIC configuration

// makeCert returns a self-signed certificate for the node's own ed25519 key.
// QUIC peers check that the certificate key equals the overlay address, so
// the QUIC handshake authenticates the overlay identity end to end.
func makeCert(priv ed25519.PrivateKey) (tls.Certificate, error) {
	pub := priv.Public().(ed25519.PublicKey)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hex.EncodeToString(pub)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, nil
}

func certKey(raw [][]byte) (keyAddr, error) {
	if len(raw) == 0 {
		return keyAddr{}, errors.New("no peer certificate")
	}
	c, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return keyAddr{}, err
	}
	return leafKey([]*x509.Certificate{c})
}

func leafKey(certs []*x509.Certificate) (keyAddr, error) {
	var k keyAddr
	if len(certs) == 0 {
		return k, errors.New("no peer certificate")
	}
	pk, ok := certs[0].PublicKey.(ed25519.PublicKey)
	if !ok || len(pk) != len(k) {
		return k, errors.New("peer certificate key is not ed25519")
	}
	copy(k[:], pk)
	return k, nil
}

func (n *node) serverTLS() *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{n.cert},
		ClientAuth:   tls.RequireAnyClientCert,
		NextProtos:   []string{alpn},
		MinVersion:   tls.VersionTLS13,
	}
}

func (n *node) clientTLS(target keyAddr) *tls.Config {
	return &tls.Config{
		Certificates:       []tls.Certificate{n.cert},
		InsecureSkipVerify: true, // replaced by the key check below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			k, err := certKey(raw)
			if err != nil {
				return err
			}
			if k != target {
				return errors.New("peer certificate does not match the dialled key")
			}
			return nil
		},
		NextProtos: []string{alpn},
		ServerName: "netbench",
		MinVersion: tls.VersionTLS13,
	}
}

func (n *node) quicConfig(handshake time.Duration) *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout:  handshake,
		MaxIdleTimeout:        n.idleTimeout,
		KeepAlivePeriod:       n.keepalive,
		InitialPacketSize:     n.packetSize,
		MaxIncomingStreams:    1 << 20,
		MaxIncomingUniStreams: -1,
	}
}

// ---------------------------------------------------------------------------
// Links

func (n *node) acceptLinks() {
	for {
		c, err := n.tcpLn.Accept()
		if err != nil {
			if n.ctx.Err() != nil {
				return
			}
			logf(levelWarn, "link accept: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go func() {
			if _, err := n.setupLink(n.ctx, c, 0, false, nil, ""); err != nil {
				logf(levelDebug, "inbound link from %s: %v", c.RemoteAddr(), err)
			}
		}()
	}
}

const (
	hsMagic   = "ANBL"
	hsVersion = 1
	hsSigned  = 4 + 1 + 1 + ed25519.PublicKeySize
	hsLen     = hsSigned + ed25519.SignatureSize
)

// handshake exchanges magic, version, link kind and public key, each side
// signing its own message, so a link proves possession of its key before the
// overlay sees it. The overlay protocols authenticate their own messages too.
// priv is the identity the overlay chose for this link (the node key, or a
// Pinecone shard key).
func (n *node) handshake(ctx context.Context, c net.Conn, kind linkKind, priv ed25519.PrivateKey) (keyAddr, linkKind, error) {
	var key keyAddr
	dl := time.Now().Add(linkHandshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	c.SetDeadline(dl)
	msg := make([]byte, 0, hsLen)
	msg = append(msg, hsMagic...)
	msg = append(msg, hsVersion, byte(kind))
	msg = append(msg, priv.Public().(ed25519.PublicKey)...)
	msg = append(msg, ed25519.Sign(priv, msg)...)
	if _, err := c.Write(msg); err != nil {
		return key, 0, err
	}
	buf := make([]byte, hsLen)
	if _, err := io.ReadFull(c, buf); err != nil {
		return key, 0, err
	}
	if string(buf[:4]) != hsMagic || buf[4] != hsVersion {
		return key, 0, errors.New("link handshake: bad magic or version")
	}
	if !ed25519.Verify(ed25519.PublicKey(buf[6:hsSigned]), buf[:hsSigned], buf[hsSigned:]) {
		return key, 0, errors.New("link handshake: bad signature")
	}
	copy(key[:], buf[6:hsSigned])
	if key == n.pub || bytes.Equal(key[:], priv.Public().(ed25519.PublicKey)) {
		return key, 0, errors.New("link handshake: link to self")
	}
	c.SetDeadline(time.Time{})
	return key, linkKind(buf[5]), nil
}

func (n *node) setupLink(ctx context.Context, raw net.Conn, kind linkKind, outbound bool, expect *keyAddr, uri string) (*link, error) {
	lc := newLinkConn(raw)
	priv, slot, err := n.ov.linkIdentity()
	if err != nil {
		lc.Close()
		return nil, err
	}
	key, rkind, err := n.handshake(ctx, lc, kind, priv)
	if err != nil {
		n.ov.release(slot)
		lc.Close()
		return nil, err
	}
	if expect != nil && key != *expect {
		n.ov.release(slot)
		lc.Close()
		return nil, fmt.Errorf("link key %s does not match the expected %s", key, *expect)
	}
	if !outbound {
		kind = rkind
		if kind != kindDirect {
			kind = kindOverlay
		}
	}
	if uri == "" {
		uri = "tcp://" + raw.RemoteAddr().String()
	}
	l := &link{key: key, kind: kind, outbound: outbound, uri: uri, conn: lc}
	if err := n.ov.attach(lc, key, uri, slot); err != nil {
		lc.Close()
		return nil, err
	}
	n.mu.Lock()
	m := n.links[key]
	if m == nil {
		m = make(map[*link]struct{})
		n.links[key] = m
	}
	m[l] = struct{}{}
	n.linkChangedLocked()
	n.mu.Unlock()
	logf(levelDebug, "link up: %s %s (kind %d, outbound %v)", key, uri, kind, outbound)
	go func() {
		<-lc.closed
		n.mu.Lock()
		if m := n.links[key]; m != nil {
			delete(m, l)
			if len(m) == 0 {
				delete(n.links, key)
			}
		}
		n.linkChangedLocked()
		n.mu.Unlock()
		logf(levelDebug, "link down: %s %s", key, uri)
		n.checkPaths()
	}()
	n.checkPaths()
	return l, nil
}

func (n *node) linkChangedLocked() {
	close(n.linkCh)
	n.linkCh = make(chan struct{})
}

// dialLink connects to the first URL that answers and completes the link
// handshake.
func (n *node) dialLink(ctx context.Context, urls []string, kind linkKind, expect *keyAddr) (*link, error) {
	type result struct {
		c   net.Conn
		uri string
		err error
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan result, len(urls))
	for _, u := range urls {
		go func(u string) {
			hp, err := parseLinkURL(u)
			if err != nil {
				ch <- result{err: err}
				return
			}
			var d net.Dialer
			c, err := d.DialContext(dctx, "tcp", hp)
			ch <- result{c: c, uri: u, err: err}
		}(u)
	}
	var lastErr error
	pending := len(urls)
	for pending > 0 {
		r := <-ch
		pending--
		if r.err != nil {
			lastErr = r.err
			continue
		}
		l, err := n.setupLink(ctx, r.c, kind, true, expect, r.uri)
		if err != nil {
			lastErr = err
			continue
		}
		cancel()
		go func(p int) {
			for ; p > 0; p-- {
				if r := <-ch; r.c != nil {
					r.c.Close()
				}
			}
		}(pending)
		return l, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no link URL")
	}
	return nil, lastErr
}

// keepLink maintains a configured link, reconnecting with backoff.
func (n *node) keepLink(urls []string, first chan struct{}) {
	var once sync.Once
	signal := func() { once.Do(func() { close(first) }) }
	defer signal()
	backoff := 500 * time.Millisecond
	for n.ctx.Err() == nil {
		l, err := n.dialLink(n.ctx, urls, kindOverlay, nil)
		signal()
		if err != nil {
			logf(levelWarn, "link %s: %v", strings.Join(urls, ","), err)
			if !sleepCtx(n.ctx, backoff) {
				return
			}
			if backoff *= 2; backoff > 8*time.Second {
				backoff = 8 * time.Second
			}
			continue
		}
		backoff = 500 * time.Millisecond
		select {
		case <-l.conn.closed:
		case <-n.ctx.Done():
			return
		}
		if !sleepCtx(n.ctx, 500*time.Millisecond) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// directLink returns a link to the target, opening a direct link to one of
// its URLs when none exists. The bool reports whether the caller holds a
// reference that it must release.
func (n *node) directLink(ctx context.Context, key *keyAddr, urls []string) (*link, bool, error) {
	if key != nil {
		n.mu.Lock()
		var found *link
		for l := range n.links[*key] {
			if found == nil || (l.kind == kindDirect && found.kind != kindDirect) {
				found = l
			}
		}
		if found != nil {
			held := found.outbound && found.kind == kindDirect
			if held {
				found.refs++
			}
			n.mu.Unlock()
			return found, held, nil
		}
		n.mu.Unlock()
	}
	l, err := n.dialLink(ctx, urls, kindDirect, key)
	if err != nil {
		return nil, false, err
	}
	n.mu.Lock()
	l.refs++
	n.mu.Unlock()
	return l, true, nil
}

func (n *node) releaseLink(l *link) {
	if l == nil {
		return
	}
	n.mu.Lock()
	l.refs--
	last := l.refs <= 0
	n.mu.Unlock()
	if last {
		l.conn.Close()
	}
}

// ---------------------------------------------------------------------------
// Paths

// pathLocked reports "direct" when the two endpoints share a direct link (one
// opened because the target's addr listed its link URL), and "overlay"
// otherwise, including when the endpoints are adjacent only through a
// configured overlay link.
func (n *node) pathLocked(c *qconn) string {
	for l := range n.links[c.remote] {
		if l.kind == kindDirect {
			return "direct"
		}
	}
	if c.viaLink && len(n.links[c.remote]) > 0 {
		return "direct"
	}
	return "overlay"
}

func (n *node) checkPaths() {
	type ev struct{ handle, path string }
	var evs []ev
	n.mu.Lock()
	for _, c := range n.conns {
		if c.closed {
			continue
		}
		p := n.pathLocked(c)
		if p == "direct" && c.directAt.IsZero() {
			c.directAt = time.Now()
		}
		if p != c.lastPath {
			c.lastPath = p
			evs = append(evs, ev{c.handle, p})
		}
	}
	n.mu.Unlock()
	for _, e := range evs {
		n.out.send(map[string]any{"event": "path", "conn": e.handle, "path": e.path})
	}
}

// ---------------------------------------------------------------------------
// QUIC connections

func (n *node) acceptQUIC() {
	for {
		qc, err := n.qln.Accept(n.ctx)
		if err != nil {
			return
		}
		go func() {
			remote, ok := qc.RemoteAddr().(keyAddr)
			k, err := leafKey(qc.ConnectionState().TLS.PeerCertificates)
			if !ok || err != nil || k != remote {
				logf(levelWarn, "rejecting QUIC connection: certificate does not match source key")
				qc.CloseWithError(1, "key mismatch")
				return
			}
			n.track(qc, nil)
			n.serveConn(qc)
		}()
	}
}

func (n *node) track(qc *quic.Conn, c *qconn) {
	n.mu.Lock()
	n.live[qc] = struct{}{}
	n.mu.Unlock()
	go func() {
		<-qc.Context().Done()
		n.mu.Lock()
		delete(n.live, qc)
		var dropped int
		if c != nil {
			dropped = len(c.holds)
			c.holds = nil
		}
		n.mu.Unlock()
		n.streams.Add(-int64(dropped))
	}()
}

func (n *node) serveConn(qc *quic.Conn) {
	for {
		s, err := qc.AcceptStream(n.ctx)
		if err != nil {
			return
		}
		n.streams.Add(1)
		go func() {
			defer n.streams.Add(-1)
			serveStream(s)
		}()
	}
}

func serveStream(s *quic.Stream) {
	var sel [1]byte
	if _, err := io.ReadFull(s, sel[:]); err != nil {
		s.CancelWrite(0)
		return
	}
	switch sel[0] {
	case 'E':
		var hdr [4]byte
		var buf []byte
		for {
			if _, err := io.ReadFull(s, hdr[:]); err != nil {
				break
			}
			ln := binary.BigEndian.Uint32(hdr[:])
			if ln > maxEchoFrame {
				s.CancelRead(1)
				s.CancelWrite(1)
				return
			}
			if cap(buf) < 4+int(ln) {
				buf = make([]byte, 4+int(ln))
			}
			buf = buf[:4+int(ln)]
			copy(buf, hdr[:])
			if _, err := io.ReadFull(s, buf[4:]); err != nil {
				break
			}
			if _, err := s.Write(buf); err != nil {
				return
			}
		}
		s.Close()
	case 'S':
		var hdr [8]byte
		if _, err := io.ReadFull(s, hdr[:]); err != nil {
			s.CancelWrite(1)
			return
		}
		want := binary.BigEndian.Uint64(hdr[:])
		got, _ := io.CopyBuffer(io.Discard, io.LimitReader(s, int64(want)), make([]byte, 256<<10))
		binary.BigEndian.PutUint64(hdr[:], uint64(got))
		s.Write(hdr[:])
		s.Close()
		s.SetReadDeadline(time.Now().Add(10 * time.Second))
		io.Copy(io.Discard, s)
	case 'H':
		io.Copy(io.Discard, s)
		s.Close()
	default:
		s.CancelRead(1)
		s.CancelWrite(1)
	}
}

// ---------------------------------------------------------------------------
// dial, path, wait_direct, close

func (n *node) connByHandle(h string) (*qconn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.conns[h]
	if c == nil || c.closed {
		return nil, fmt.Errorf("unknown conn %q", h)
	}
	return c, nil
}

func (n *node) opDial(req *request) (map[string]any, error) {
	t0 := time.Now()
	timeout := defaultDialTimeout
	if req.TimeoutMs != nil && *req.TimeoutMs > 0 {
		timeout = msDur(*req.TimeoutMs)
	}
	fresh := true
	if req.Fresh != nil {
		fresh = *req.Fresh
	}
	key, haveKey, urls, err := parseAddr(req.Addr)
	if err != nil {
		return nil, err
	}
	if haveKey && key == n.pub {
		return nil, errors.New("cannot dial self")
	}
	ctx, cancel := context.WithTimeout(n.ctx, timeout)
	defer cancel()

	reuse := func() map[string]any {
		if fresh {
			n.closeConnsTo(key)
			return nil
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, c := range n.conns {
			if c.remote == key && !c.closed && c.qc.Context().Err() == nil {
				return map[string]any{"conn": c.handle, "ms": msSince(t0), "path": n.pathLocked(c)}
			}
		}
		return nil
	}
	if haveKey {
		if r := reuse(); r != nil {
			return r, nil
		}
	}

	var held *link
	viaLink := false
	if len(urls) > 0 {
		lctx := ctx
		if haveKey {
			// Leave half of the budget for routing through the overlay
			// when the direct link cannot be opened.
			var lcancel context.CancelFunc
			lctx, lcancel = context.WithTimeout(ctx, timeout/2)
			defer lcancel()
		}
		var kp *keyAddr
		if haveKey {
			kp = &key
		}
		l, holds, err := n.directLink(lctx, kp, urls)
		switch {
		case err == nil:
			viaLink = true
			if holds {
				held = l
			}
			if !haveKey {
				key, haveKey = l.key, true
				if r := reuse(); r != nil {
					n.releaseLink(held)
					return r, nil
				}
			}
		case !haveKey:
			return nil, fmt.Errorf("link: %w", err)
		default:
			logf(levelInfo, "direct link to %s failed (%v); routing through the overlay", key, err)
		}
	}

	tr0 := time.Now()
	n.ov.route(ctx, key)
	tq0 := time.Now()
	qc, err := n.tr.Dial(ctx, key, n.clientTLS(key), n.quicConfig(timeout))
	logf(levelDebug, "dial %s: link %.1f ms, route %.1f ms, quic %.1f ms", key, durMs(tr0.Sub(t0)), durMs(tq0.Sub(tr0)), msSince(tq0))
	if err != nil {
		n.releaseLink(held)
		if ctx.Err() != nil && n.ctx.Err() == nil {
			return nil, fmt.Errorf("timeout: %v", err)
		}
		return nil, fmt.Errorf("dial: %w", err)
	}
	ms := msSince(t0)
	c := &qconn{remote: key, qc: qc, dialStart: t0, viaLink: viaLink, dlink: held}
	n.mu.Lock()
	n.nextID++
	c.handle = "c" + strconv.FormatUint(n.nextID, 10)
	n.conns[c.handle] = c
	path := n.pathLocked(c)
	c.lastPath = path
	if path == "direct" {
		c.directAt = time.Now()
	}
	n.mu.Unlock()
	n.track(qc, c)
	go n.serveConn(qc)
	return map[string]any{"conn": c.handle, "ms": ms, "path": path}, nil
}

func (n *node) opPath(req *request) (map[string]any, error) {
	c, err := n.connByHandle(req.Conn)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	path := n.pathLocked(c)
	n.mu.Unlock()
	var rtt any
	if st := c.qc.ConnectionStats(); st.SmoothedRTT > 0 {
		rtt = durMs(st.SmoothedRTT)
	}
	return map[string]any{"path": path, "rtt_ms": rtt}, nil
}

// opWaitDirect answers when the connection has a direct link. The overlays
// never create one on their own (no hole punching), so an overlay connection
// times out unless a direct link to the same key appears meanwhile (for
// example because either side dials the other's link URL).
func (n *node) opWaitDirect(req *request) (map[string]any, error) {
	t0 := time.Now()
	c, err := n.connByHandle(req.Conn)
	if err != nil {
		return nil, err
	}
	timeout := defaultDialTimeout
	if req.TimeoutMs != nil && *req.TimeoutMs >= 0 {
		timeout = msDur(*req.TimeoutMs)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	first := true
	for {
		n.mu.Lock()
		ch := n.linkCh
		direct := n.pathLocked(c) == "direct"
		if direct && c.directAt.IsZero() {
			c.directAt = time.Now()
		}
		directAt := c.directAt
		n.mu.Unlock()
		if direct {
			if first {
				// Already direct: the time from dial until it became direct.
				return map[string]any{"ms": durMs(directAt.Sub(c.dialStart))}, nil
			}
			return map[string]any{"ms": msSince(t0)}, nil
		}
		first = false
		select {
		case <-ch:
		case <-timer.C:
			return nil, errors.New("timeout")
		case <-c.qc.Context().Done():
			return nil, errors.New("connection closed")
		}
	}
}

func (n *node) opClose(req *request) (map[string]any, error) {
	c, err := n.connByHandle(req.Conn)
	if err != nil {
		return nil, err
	}
	n.closeConn(c)
	return map[string]any{}, nil
}

func (n *node) closeConn(c *qconn) {
	n.mu.Lock()
	if c.closed {
		n.mu.Unlock()
		return
	}
	c.closed = true
	delete(n.conns, c.handle)
	holds := len(c.holds)
	c.holds = nil
	n.mu.Unlock()
	c.qc.CloseWithError(0, "close")
	n.streams.Add(-int64(holds))
	if c.dlink != nil {
		// Let CONNECTION_CLOSE reach the link before the link goes away.
		time.Sleep(closeFlushDelay)
		n.releaseLink(c.dlink)
	}
}

func (n *node) closeConnsTo(key keyAddr) {
	n.mu.Lock()
	var old []*qconn
	for _, c := range n.conns {
		if c.remote == key && !c.closed {
			old = append(old, c)
		}
	}
	n.mu.Unlock()
	for _, c := range old {
		n.closeConn(c)
	}
}

// ---------------------------------------------------------------------------
// rtt, send, hold

func (n *node) openStream(c *qconn, sel byte) (*quic.Stream, error) {
	s, err := c.qc.OpenStreamSync(n.ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.Write([]byte{sel}); err != nil {
		s.CancelWrite(0)
		s.CancelRead(0)
		return nil, err
	}
	return s, nil
}

// finishStream closes the write side and waits briefly for the peer's FIN.
func finishStream(s *quic.Stream) {
	s.Close()
	s.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, s); err != nil {
		s.CancelRead(0)
	}
}

func (n *node) opRTT(req *request) (map[string]any, error) {
	c, err := n.connByHandle(req.Conn)
	if err != nil {
		return nil, err
	}
	size, count := 64, 100
	if req.Size != nil {
		size = int(*req.Size)
	}
	if req.Count != nil {
		count = int(*req.Count)
	}
	if size < 0 || size > maxEchoFrame || count < 0 {
		return nil, errors.New("bad size or count")
	}
	s, err := n.openStream(c, 'E')
	if err != nil {
		return nil, err
	}
	n.streams.Add(1)
	defer n.streams.Add(-1)
	frame := make([]byte, 4+size)
	binary.BigEndian.PutUint32(frame, uint32(size))
	rand.Read(frame[4:])
	back := make([]byte, 4+size)
	samples := make([]float64, 0, count)
	interval := msDur(req.IntervalMs)
	for i := 0; i < count; i++ {
		if i > 0 && interval > 0 {
			time.Sleep(interval)
		}
		t := time.Now()
		if _, err := s.Write(frame); err != nil {
			s.CancelRead(0)
			return nil, err
		}
		if _, err := io.ReadFull(s, back); err != nil {
			s.CancelWrite(0)
			return nil, err
		}
		samples = append(samples, msSince(t))
		if !bytes.Equal(back, frame) {
			s.CancelWrite(0)
			s.CancelRead(0)
			return nil, errors.New("echo mismatch")
		}
	}
	finishStream(s)
	return map[string]any{"samples_ms": samples}, nil
}

func (n *node) opSend(req *request) (map[string]any, error) {
	c, err := n.connByHandle(req.Conn)
	if err != nil {
		return nil, err
	}
	total := int64(req.Bytes)
	if total < 0 {
		return nil, errors.New("bad bytes")
	}
	chunk := int(req.Chunk)
	if chunk <= 0 {
		chunk = 65536
	}
	if chunk > 16<<20 {
		chunk = 16 << 20
	}
	buf := make([]byte, chunk)
	rand.Read(buf)

	s, err := c.qc.OpenStreamSync(n.ctx)
	if err != nil {
		return nil, err
	}
	n.streams.Add(1)
	defer n.streams.Add(-1)
	var hdr [9]byte
	hdr[0] = 'S'
	binary.BigEndian.PutUint64(hdr[1:], uint64(total))
	t0 := time.Now()
	if _, err := s.Write(hdr[:]); err != nil {
		s.CancelRead(0)
		return nil, err
	}
	for left := total; left > 0; {
		w := int64(len(buf))
		if left < w {
			w = left
		}
		if _, err := s.Write(buf[:w]); err != nil {
			s.CancelRead(0)
			return nil, err
		}
		left -= w
	}
	s.Close()
	var cnt [8]byte
	if _, err := io.ReadFull(s, cnt[:]); err != nil {
		s.CancelRead(0)
		return nil, err
	}
	ms := msSince(t0)
	if logLevel <= levelDebug {
		st := c.qc.ConnectionStats()
		logf(levelDebug, "send %d bytes in %.0f ms: packets sent %d lost %d, cwnd %d, srtt %v",
			total, ms, st.PacketsSent, st.PacketsLost, st.CongestionWindow, st.SmoothedRTT)
	}
	s.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, s); err != nil {
		s.CancelRead(0)
	}
	return map[string]any{"ms": ms, "bytes": binary.BigEndian.Uint64(cnt[:])}, nil
}

func (n *node) opHold(req *request) (map[string]any, error) {
	c, err := n.connByHandle(req.Conn)
	if err != nil {
		return nil, err
	}
	want := int(req.Streams)
	if want < 0 {
		return nil, errors.New("bad streams")
	}
	opened := make([]*quic.Stream, 0, want)
	var openErr error
	for i := 0; i < want; i++ {
		s, err := n.openStream(c, 'H')
		if err != nil {
			openErr = err
			break
		}
		opened = append(opened, s)
	}
	n.mu.Lock()
	if c.closed || c.qc.Context().Err() != nil {
		n.mu.Unlock()
		for _, s := range opened {
			s.CancelWrite(0)
			s.CancelRead(0)
		}
		if openErr == nil {
			openErr = errors.New("connection closed")
		}
		return nil, openErr
	}
	c.holds = append(c.holds, opened...)
	n.mu.Unlock()
	n.streams.Add(int64(len(opened)))
	if openErr != nil {
		return nil, fmt.Errorf("opened %d of %d streams: %w", len(opened), want, openErr)
	}
	return map[string]any{"open": len(opened)}, nil
}

// ---------------------------------------------------------------------------
// stats and shutdown

func (n *node) opStats() (map[string]any, error) {
	n.mu.Lock()
	conns := len(n.live)
	n.mu.Unlock()
	return map[string]any{
		"rss_kb":  rssKB(),
		"conns":   conns,
		"streams": n.streams.Load(),
		"wire":    map[string]any{"tx": wireTx.Load(), "rx": wireRx.Load()},
	}, nil
}

func rssKB() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				v, _ := strconv.ParseInt(f[1], 10, 64)
				return v
			}
		}
	}
	return 0
}

func (n *node) shutdown() {
	n.shutOnce.Do(func() {
		n.mu.Lock()
		started := n.started
		var qcs []*quic.Conn
		for qc := range n.live {
			qcs = append(qcs, qc)
		}
		var lcs []*linkConn
		for _, m := range n.links {
			for l := range m {
				lcs = append(lcs, l.conn)
			}
		}
		n.mu.Unlock()
		if !started {
			n.cancel()
			return
		}
		for _, qc := range qcs {
			qc.CloseWithError(0, "stop")
		}
		if len(qcs) > 0 {
			time.Sleep(closeFlushDelay)
		}
		n.cancel()
		n.tcpLn.Close()
		n.ov.close()
		for _, lc := range lcs {
			lc.Close()
		}
	})
}

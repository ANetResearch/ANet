package main

// role "peer": one go-iroh endpoint, one ALPN, the E/S/H services, and the
// connection-level requests of PROTOCOL.md.

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/key"
	"github.com/tmc/go-iroh/netaddr"
	"github.com/tmc/go-iroh/relay"
)

// alpn is the one ALPN of the bench, the same as peer-iroh's.
const alpn = "anet-bench/1"

const (
	defaultDialTimeout   = 15 * time.Second
	defaultMaxStreams    = 8192
	defaultOnlineTimeout = 10 * time.Second
	pathPoll             = 100 * time.Millisecond // fallback when a path event is missed
)

// peerOpts are the stack-specific options of role "peer" (start's opts).
type peerOpts struct {
	RelayOnly       bool     `json:"relay_only"`
	QAD             *bool    `json:"qad"`
	IPv6            bool     `json:"ipv6"`
	MaxStreams      *float64 `json:"max_streams"`
	OnlineTimeoutMS *float64 `json:"online_timeout_ms"`
	NetReport       *bool    `json:"net_report"`
	HandshakeFirst  bool     `json:"handshake_first"`
}

type node struct {
	ep   *iroh.Endpoint
	log  *slog.Logger
	emit func(map[string]any)
	ctx  context.Context
	stop context.CancelFunc

	// handshakeFirst waits for the full handshake before a dialled
	// connection's first stream, so that no stream data is sent as 0-RTT
	// (opts.handshake_first; see README.md, Findings, item 2).
	handshakeFirst bool

	conns   gauge // open QUIC connections, both directions
	streams gauge // open streams, both directions
	wire    wireCounter

	mu      sync.Mutex
	handles map[string]*handle
	nextID  int
}

// handle is one dialled connection.
type handle struct {
	id     string
	conn   *iroh.Conn
	remote key.EndpointID
	dialed time.Time

	mu          sync.Mutex
	kind        string    // selected path kind as last observed
	firstDirect time.Time // first moment the selected path was direct
	reported    string    // kind last reported to the driver; "" until dial answered
	changed     chan struct{}
	held        []*heldStream
	closed      bool
}

func startPeer(req *request, log *slog.Logger, emit func(map[string]any)) (*node, result, error) {
	t0 := time.Now()
	var o peerOpts
	if len(req.Opts) > 0 && string(req.Opts) != "null" {
		if err := json.Unmarshal(req.Opts, &o); err != nil {
			return nil, nil, fmt.Errorf("opts: %w", err)
		}
	}
	listen := req.ListenIP
	if listen == "" {
		listen = "0.0.0.0"
	}
	ip, err := netip.ParseAddr(listen)
	if err != nil {
		return nil, nil, fmt.Errorf("listen_ip: %w", err)
	}
	port, err := intArg("port", req.Port, 0, 0, 65535)
	if err != nil {
		return nil, nil, err
	}
	direct := req.Direct == nil || *req.Direct
	maxStreams, err := intArg("opts.max_streams", o.MaxStreams, defaultMaxStreams, 1, 1<<30)
	if err != nil {
		return nil, nil, err
	}
	onlineWait, err := durationArg("opts.online_timeout_ms", o.OnlineTimeoutMS, defaultOnlineTimeout)
	if err != nil {
		return nil, nil, err
	}
	if o.RelayOnly && req.Relay == "" {
		return nil, nil, errors.New("opts.relay_only requires relay")
	}

	opts := []iroh.Option{
		iroh.WithALPNs(alpn),
		iroh.WithTransportConfig(&iroh.QUICTransportConfig{MaxIncomingStreams: maxStreams}),
	}
	if o.RelayOnly {
		opts = append(opts, iroh.WithoutIPTransports())
	} else {
		bind := ip
		if o.IPv6 && ip == netip.IPv4Unspecified() {
			bind = netip.IPv6Unspecified() // one dual-stack socket
		}
		opts = append(opts, iroh.WithBindAddr(netip.AddrPortFrom(bind, uint16(port))))
	}
	if req.KeySeed != "" {
		if len(req.KeySeed) != 64 {
			return nil, nil, errors.New("key_seed must be 64 hexadecimal digits")
		}
		sk, err := key.ParseSecretKey(req.KeySeed)
		if err != nil {
			return nil, nil, fmt.Errorf("key_seed: %w", err)
		}
		opts = append(opts, iroh.WithSecretKey(sk))
	}
	var ra *relayAddr
	if req.Relay != "" {
		r, err := parseRelay(req.Relay)
		if err != nil {
			return nil, nil, fmt.Errorf("relay: %w", err)
		}
		ra = &r
		if len(r.caDER) > 0 {
			if err := trustOnly(r.caDER); err != nil {
				return nil, nil, fmt.Errorf("relay certificate: %w", err)
			}
		}
		var quic *relay.QUICConfig
		if r.qadPort != 0 && (o.QAD == nil || *o.QAD) {
			quic = &relay.QUICConfig{Port: r.qadPort}
		}
		opts = append(opts, iroh.WithRelayMode(relay.ModeCustom(relay.NewMap(relay.NewConfig(r.url, quic)))))
		if o.NetReport != nil && !*o.NetReport {
			opts = append(opts, iroh.WithoutNetReport())
		}
	}

	ctx, stop := context.WithCancel(context.Background())
	ep, err := iroh.Bind(ctx, opts...)
	if err != nil {
		stop()
		return nil, nil, fmt.Errorf("bind: %w", err)
	}
	bindMS := ms(time.Since(t0))
	var onlineMS any
	if ra != nil {
		octx, cancel := context.WithTimeout(ctx, onlineWait)
		err := ep.Online(octx)
		cancel()
		if err != nil {
			sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = ep.Shutdown(sctx)
			scancel()
			stop()
			return nil, nil, fmt.Errorf("relay %s not reachable within %d ms", ra.url, onlineWait.Milliseconds())
		}
		onlineMS = ms(time.Since(t0))
	}

	ea := netaddr.NewEndpointAddr(ep.ID())
	if ra != nil {
		ea = ea.WithRelayURL(ra.url)
	}
	if direct && !o.RelayOnly {
		for _, a := range directAddrs(ep, ip) {
			ea = ea.WithIP(a)
		}
	}
	n := &node{
		ep:      ep,
		log:     log,
		emit:    emit,
		ctx:     ctx,
		stop:    stop,
		handles: map[string]*handle{},

		handshakeFirst: o.HandshakeFirst,
	}
	n.wire.init()
	go n.acceptLoop()
	if ra != nil {
		go n.logNetReport()
	}
	log.Info("endpoint ready", "id", ep.ID().Short(), "bind_ms", bindMS, "online_ms", onlineMS,
		"local", ep.LocalAddr(), "addr", ea.String())
	return n, result{"peer_id": ep.ID().String(), "addr": encodePeer(ea)}, nil
}

// directAddrs are the addresses to publish when direct is true. A specific
// bind address is published as bound; a wildcard bind publishes the
// host's non-loopback interface addresses with the bound port.
func directAddrs(ep *iroh.Endpoint, listen netip.Addr) []netip.AddrPort {
	local := ep.LocalAddr()
	if !listen.IsUnspecified() {
		return []netip.AddrPort{netip.AddrPortFrom(listen, local.Port())}
	}
	var out []netip.AddrPort
	ifaddrs, _ := net.InterfaceAddrs()
	for _, a := range ifaddrs {
		pfx, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}
		ip := pfx.Addr()
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || (ip.Is6() && local.Addr().Is4()) {
			continue
		}
		out = append(out, netip.AddrPortFrom(ip, local.Port()))
	}
	return out
}

// trustOnly makes cert the only root certificate of this process. go-iroh
// verifies the relay's TLS certificate (relay connection and QAD) against
// the system roots and has no option for other roots, so the certificate is
// written to a temporary directory that SSL_CERT_FILE and SSL_CERT_DIR name,
// the roots are loaded at once, and the directory is removed.
func trustOnly(der []byte) error {
	if _, err := x509.ParseCertificate(der); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "peer-goiroh-ca-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	f := filepath.Join(dir, "relay.pem")
	if err := os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return err
	}
	os.Setenv("SSL_CERT_FILE", f)
	os.Setenv("SSL_CERT_DIR", dir)
	pool, err := x509.SystemCertPool()
	if err != nil {
		return err
	}
	if !pool.Equal(certPool(der)) {
		return errors.New("the system roots were loaded before the relay certificate was installed")
	}
	return nil
}

func certPool(der []byte) *x509.CertPool {
	p := x509.NewCertPool()
	if c, err := x509.ParseCertificate(der); err == nil {
		p.AddCert(c)
	}
	return p
}

func (n *node) acceptLoop() {
	for {
		c, err := n.ep.Accept(n.ctx)
		if err != nil {
			select {
			case <-n.ctx.Done():
				return
			case <-n.ep.Closed():
				return
			default:
			}
			if errors.Is(err, iroh.ErrEndpointClosed) {
				return
			}
			n.log.Warn("incoming connection failed", "err", err)
			// An error that repeats must not spin.
			select {
			case <-n.ctx.Done():
				return
			case <-n.ep.Closed():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		n.track(c)
		go serveConn(c, &n.streams, n.log)
	}
}

// track counts c in conns and in the wire counters until it closes.
func (n *node) track(c *iroh.Conn) {
	n.conns.inc()
	n.wire.add(c)
	go func() {
		<-c.Context().Done()
		n.conns.dec()
		n.wire.remove(c)
	}()
}

// pathKind is the kind of the path go-iroh selects for application data:
// an IP path is direct, a relay path is relay, none is unknown.
func pathKind(paths []iroh.PathInfo) (string, *iroh.PathInfo) {
	for i := range paths {
		p := &paths[i]
		if !p.Selected {
			continue
		}
		switch {
		case p.Relayed:
			return "relay", p
		case p.HasAddr:
			if _, ok := p.Addr.(netaddr.IPAddr); ok {
				return "direct", p
			}
		}
		return "unknown", p
	}
	return "unknown", nil
}

func (n *node) lookup(id string) (*handle, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	h, ok := n.handles[id]
	if !ok {
		return nil, fmt.Errorf("unknown conn %s", id)
	}
	return h, nil
}

func (h *handle) release(reason string) {
	h.mu.Lock()
	held := h.held
	h.held = nil
	h.closed = true
	h.mu.Unlock()
	for _, s := range held {
		s.release()
	}
	_ = h.conn.CloseWithError(0, reason)
}

func (n *node) dial(req *request) (result, error) {
	t0 := time.Now()
	target, err := parsePeer(req.Addr)
	if err != nil {
		return nil, err
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, defaultDialTimeout)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, timeout)
	defer cancel()
	fresh := req.Fresh == nil || *req.Fresh

	// fresh: drop every handle to this remote; otherwise reuse an open one.
	n.mu.Lock()
	var old []*handle
	var reuse *handle
	for id, h := range n.handles {
		if !h.remote.Equal(target.ID) {
			continue
		}
		if fresh {
			old = append(old, h)
			delete(n.handles, id)
		} else if h.conn.Context().Err() == nil && (reuse == nil || h.dialed.After(reuse.dialed)) {
			reuse = h
		}
	}
	n.mu.Unlock()
	if reuse != nil {
		if err := emptyEcho(ctx, reuse.conn, &n.streams); err != nil {
			return nil, timeoutOr(ctx, err)
		}
		kind, _ := pathKind(reuse.conn.Paths())
		return result{"conn": reuse.id, "ms": ms(time.Since(t0)), "path": kind}, nil
	}
	for _, h := range old {
		h.release("fresh dial")
	}

	c, err := n.ep.Connect(ctx, target, alpn)
	if err != nil {
		return nil, timeoutOr(ctx, fmt.Errorf("connect: %w", err))
	}
	if n.handshakeFirst {
		select {
		case <-c.HandshakeComplete():
		case <-c.Context().Done():
			return nil, fmt.Errorf("connect: %w", context.Cause(c.Context()))
		case <-ctx.Done():
			_ = c.CloseWithError(1, "dial timeout")
			return nil, errors.New("timeout")
		}
	}
	handshake := time.Since(t0)
	n.track(c)
	go serveConn(c, &n.streams, n.log)

	n.mu.Lock()
	n.nextID++
	h := &handle{id: "c" + strconv.Itoa(n.nextID), conn: c, remote: target.ID, dialed: t0, kind: "unknown", changed: make(chan struct{})}
	n.mu.Unlock()
	go n.watchPaths(h)

	if err := emptyEcho(ctx, c, &n.streams); err != nil {
		_ = c.CloseWithError(1, "dial failed")
		return nil, timeoutOr(ctx, fmt.Errorf("first echo exchange: %w", err))
	}
	elapsed := time.Since(t0)
	// Read the path under the lock the watcher uses, so that the reported
	// kind and later path events stay in order.
	h.mu.Lock()
	kind, _ := pathKind(c.Paths())
	h.observe(kind, time.Now())
	h.reported = kind
	h.mu.Unlock()

	n.mu.Lock()
	n.handles[h.id] = h
	n.mu.Unlock()
	n.log.Info("dialled", "conn", h.id, "remote", target.ID.Short(), "handshake_ms", ms(handshake),
		"ms", ms(elapsed), "path", kind)
	return result{"conn": h.id, "ms": ms(elapsed), "path": kind}, nil
}

func timeoutOr(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("timeout")
	}
	return err
}

// observe records kind as the current path kind; the caller holds h.mu.
// It reports whether the kind changed.
func (h *handle) observe(kind string, now time.Time) bool {
	if kind == "direct" && h.firstDirect.IsZero() {
		h.firstDirect = now
	}
	if kind == h.kind {
		return false
	}
	h.kind = kind
	close(h.changed)
	h.changed = make(chan struct{})
	return true
}

// watchPaths follows the connection's paths, records the first direct
// path and emits path events once the dial has answered.
func (n *node) watchPaths(h *handle) {
	c := h.conn
	ctx := c.Context()
	events, err := c.WatchPaths(ctx)
	if err != nil {
		n.log.Debug("path events unavailable; polling", "conn", h.id, "err", err)
	}
	tick := time.NewTicker(pathPoll)
	defer tick.Stop()
	for {
		var paths []iroh.PathInfo
		select {
		case <-ctx.Done():
			return
		case p, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			paths = p
		case <-tick.C:
			paths = c.Paths()
		}
		now := time.Now()
		kind, sel := pathKind(paths)
		h.mu.Lock()
		changed := h.observe(kind, now)
		// wait_direct may have observed the change first; the event depends
		// only on what the driver was last told.
		emit := h.reported != "" && h.reported != kind
		if emit {
			h.reported = kind
		}
		h.mu.Unlock()
		if changed {
			var addr any
			if sel != nil && sel.HasAddr {
				addr = sel.Addr.String()
			}
			n.log.Info("selected path changed", "conn", h.id, "since_dial_ms", ms(now.Sub(h.dialed)), "path", kind, "addr", addr)
		}
		if emit {
			n.emit(map[string]any{"event": "path", "conn": h.id, "path": kind})
		}
	}
}

func (n *node) path(req *request) (result, error) {
	h, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	kind, sel := pathKind(h.conn.Paths())
	var rtt any
	switch {
	case sel != nil && sel.HasRTT:
		rtt = ms(sel.RTT)
	case h.conn.Stats().SmoothedRTT > 0:
		rtt = ms(h.conn.Stats().SmoothedRTT)
	}
	return result{"path": kind, "rtt_ms": rtt}, nil
}

func (n *node) waitDirect(req *request) (result, error) {
	t0 := time.Now()
	h, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, defaultDialTimeout)
	if err != nil {
		return nil, err
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	poll := time.NewTicker(pathPoll)
	defer poll.Stop()
	first := true
	for {
		h.mu.Lock()
		kind, _ := pathKind(h.conn.Paths())
		now := time.Now()
		h.observe(kind, now)
		ch := h.changed
		since := h.firstDirect
		h.mu.Unlock()
		if kind == "direct" {
			if first {
				d := ms(since.Sub(h.dialed))
				return result{"ms": d, "since_dial_ms": d, "already": true}, nil
			}
			return result{"ms": ms(now.Sub(t0)), "since_dial_ms": ms(now.Sub(h.dialed)), "already": false}, nil
		}
		first = false
		select {
		case <-ch:
		case <-poll.C:
		case <-h.conn.Context().Done():
			return nil, errors.New("connection closed")
		case <-deadline.C:
			return nil, errors.New("timeout")
		}
	}
}

func (n *node) rtt(req *request) (result, error) {
	h, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	size, err := intArg("size", req.Size, 64, 0, maxFrame)
	if err != nil {
		return nil, err
	}
	count, err := intArg("count", req.Count, 100, 1, 1_000_000)
	if err != nil {
		return nil, err
	}
	interval, err := durationArg("interval_ms", req.IntervalMS, 0)
	if err != nil {
		return nil, err
	}
	s, err := echoRTT(n.ctx, h.conn, &n.streams, int(size), int(count), interval)
	if err != nil {
		return nil, err
	}
	return result{"samples_ms": s}, nil
}

func (n *node) send(req *request) (result, error) {
	h, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	if req.Bytes == nil {
		return nil, errors.New("missing bytes")
	}
	total, err := intArg("bytes", req.Bytes, 0, 0, 1<<50)
	if err != nil {
		return nil, err
	}
	chunk, err := intArg("chunk", req.Chunk, 65536, 1, 16<<20)
	if err != nil {
		return nil, err
	}
	d, got, err := sinkSend(n.ctx, h.conn, &n.streams, total, chunk)
	if err != nil {
		return nil, err
	}
	return result{"ms": ms(d), "bytes": got}, nil
}

func (n *node) hold(req *request) (result, error) {
	h, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	if req.Streams == nil {
		return nil, errors.New("missing streams")
	}
	want, err := intArg("streams", req.Streams, 0, 0, 1_000_000)
	if err != nil {
		return nil, err
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, 30*time.Second)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, timeout)
	defer cancel()
	opened := int64(0)
	var stopErr error
	for opened < want {
		s, err := openHold(ctx, h.conn, &n.streams)
		if err != nil {
			stopErr = err
			break
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			s.release()
			return nil, fmt.Errorf("conn %s closed while opening streams", h.id)
		}
		h.held = append(h.held, s)
		h.mu.Unlock()
		opened++
	}
	if stopErr == nil {
		// Barrier: one echo exchange after the H streams were opened.
		stopErr = emptyEcho(ctx, h.conn, &n.streams)
	}
	if stopErr != nil {
		return nil, fmt.Errorf("%d of %d streams opened: %w", opened, want, timeoutOr(ctx, stopErr))
	}
	return result{"open": opened}, nil
}

func (n *node) closeConn(req *request) (result, error) {
	n.mu.Lock()
	h, ok := n.handles[req.Conn]
	delete(n.handles, req.Conn)
	n.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown conn %s", req.Conn)
	}
	h.release("close")
	return result{}, nil
}

func (n *node) stats() result {
	tx, rx := n.wire.total()
	m := n.ep.Metrics().Socket
	return result{
		"rss_kb":  rssKB(),
		"conns":   n.conns.value(),
		"streams": n.streams.value(),
		"wire":    map[string]uint64{"tx": tx, "rx": rx},
		// go-iroh's socket counters, in datagrams (not bytes).
		"socket": map[string]uint64{
			"send_ipv4": m.SendIPv4, "send_relay": m.SendRelay, "send_blackholed": m.SendBlackholed,
			"recv_ipv4": m.RecvDataIPv4, "recv_relay": m.RecvDataRelay,
			"holepunch_attempts": m.HolepunchAttempts,
		},
	}
}

func (n *node) shutdown() {
	n.mu.Lock()
	hs := make([]*handle, 0, len(n.handles))
	for id, h := range n.handles {
		hs = append(hs, h)
		delete(n.handles, id)
	}
	n.mu.Unlock()
	n.stop() // ends the accept loop and any exchange in progress
	for _, h := range hs {
		h.release("stop")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = n.ep.Shutdown(ctx)
}

// wireCounter sums the QUIC packet bytes of every connection of this
// endpoint, open or closed. go-iroh counts datagrams, not bytes, on its
// socket and does not let the caller supply the UDP socket, so the bytes
// come from each connection's own statistics (all paths, retransmissions
// included). They agree with packet captures (README.md, "wire").
type wireCounter struct {
	mu     sync.Mutex
	live   map[*iroh.Conn]struct{}
	doneTx uint64
	doneRx uint64
}

func (w *wireCounter) init() { w.live = map[*iroh.Conn]struct{}{} }

func (w *wireCounter) add(c *iroh.Conn) {
	w.mu.Lock()
	w.live[c] = struct{}{}
	w.mu.Unlock()
}

func (w *wireCounter) remove(c *iroh.Conn) {
	s := c.Stats()
	w.mu.Lock()
	if _, ok := w.live[c]; ok {
		delete(w.live, c)
		w.doneTx += s.BytesSent
		w.doneRx += s.BytesReceived
	}
	w.mu.Unlock()
}

func (w *wireCounter) total() (tx, rx uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	tx, rx = w.doneTx, w.doneRx
	for c := range w.live {
		s := c.Stats()
		tx += s.BytesSent
		rx += s.BytesReceived
	}
	return tx, rx
}

// logNetReport logs the endpoint's first network report: whether QUIC
// address discovery worked and the reflexive address the relay observed,
// the candidates NAT traversal works with.
func (n *node) logNetReport() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-deadline:
			n.log.Info("no network report within 15 s")
			return
		case <-t.C:
		}
		r, ok := n.ep.NetReport()
		if !ok {
			continue
		}
		var global any
		if r.GlobalV4.IsValid() {
			global = r.GlobalV4.String()
		}
		var varies any
		if r.MappingVariesByDestV4 != nil {
			varies = *r.MappingVariesByDestV4
		}
		n.log.Info("network report", "udp_v4", r.UDPv4, "global_v4", global, "mapping_varies_by_dest", varies,
			"preferred_relay", r.PreferredRelay.String(), "addr", n.ep.Addr().String())
		return
	}
}

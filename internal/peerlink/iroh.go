package peerlink

// iroh.go: the go-iroh implementation of nodesvc.PeerStack (4.1.2, 4.1.3, 4.1.4, 4.1.8).
//
// Endpoint configuration (4.1.3, fork README ANET.md "Configuration used by ANet"): key = node
// peer key; ALPN anet/1 only; no address lookup; relay map = the node's own relays (home first)
// with their QAD ports; net report on; relay-first dialing; WithoutSessionResumption (F6, no 0-RTT
// and no tickets); WithSNIKnock (F7, X25519MLKEM768 only); WithPathFilter (4.1.5 and the roster
// relay allowlist, SR-17); WithCandidateFilter (F2); WithRelayAdmission (F3, AdmittedConn);
// WithRelayDialContext (F9, resolve once and test the address dialled); WithRetireRelayPathAfter
// (F10, 30 s); an AfterHandshake hook that applies AdmittedConn to the authenticated endpoint of
// every accepted connection (4.1.4 point 3); keep-alive 5 s; QUIC MaxIncomingStreams 32.
//
// handshake_first (F6): Connect returns after the full handshake (no session resumption, so no
// 0-RTT path exists), and Deliver waits for HandshakeComplete before it opens a stream.

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/key"
	"github.com/tmc/go-iroh/netaddr"
	"github.com/tmc/go-iroh/relay"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// Stack is the node's peer endpoint over go-iroh. The zero value is not usable; use New.
type Stack struct {
	o    options
	ctr  counters
	lim  *limits
	resp *responder

	mu      sync.Mutex
	cfg     *Config
	ep      *iroh.Endpoint
	ctx     context.Context // node layer (owner nodeOwner)
	cancel  context.CancelFunc
	relays  map[string]Relay // the relay map, by normalized URL
	conns   map[*peerConn]struct{}
	best    map[EndpointID]*peerConn
	dialing map[EndpointID]*dialCall
	cache   *pathCache
	events  chan Event
	started bool
	closed  bool
	lastLoc Locator
	lastOK  bool
}

// peerConn is one connection to a remote endpoint.
type peerConn struct {
	c  *iroh.Conn
	id EndpointID

	mu       sync.Mutex
	active   int // streams open, both directions
	outbound int // deliveries using the connection
	last     time.Time
	path     PathKind
	closed   bool
}

// dialCall is one dial in progress; concurrent Deliver calls to the same endpoint wait for it.
type dialCall struct {
	done chan struct{}
	pc   *peerConn
	err  error
}

var _ nodesvc.PeerStack = (*Stack)(nil)

// New returns a stack that is not started.
func New(opts ...Option) *Stack {
	s := &Stack{lim: newLimits(), relays: map[string]Relay{}, conns: map[*peerConn]struct{}{},
		best: map[EndpointID]*peerConn{}, dialing: map[EndpointID]*dialCall{}}
	for _, f := range opts {
		f(&s.o)
	}
	s.ctr.init()
	s.resp = &responder{lim: s.lim, ctr: &s.ctr, now: s.o.clock, cfg: s.config}
	return s
}

func (s *Stack) config() *Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// Start binds the endpoint and begins accepting. ctx carries the node layer's safego owner; the
// stack's goroutines belong to it.
func (s *Stack) Start(ctx context.Context, cfg Config) error {
	if len(cfg.Key) != ed25519.PrivateKeySize {
		return errors.New("peerlink: the node peer key is not an Ed25519 private key")
	}
	if cfg.IdleClose <= 0 {
		cfg.IdleClose = DefaultIdleClose
	}
	if cfg.KeepAlive <= 0 {
		cfg.KeepAlive = DefaultKeepAlive
	}
	if cfg.RetireRelay <= 0 {
		cfg.RetireRelay = DefaultRetireRelay
	}
	if cfg.RelayMaxEnvelope == 0 {
		cfg.RelayMaxEnvelope = DefaultRelayMaxEnvelope
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("peerlink: already started")
	}
	s.started = true
	c := cfg
	s.cfg = &c
	s.o.rule.lan = cfg.LAN
	s.setRelaysLocked(cfg.Relays, cfg.HomeRelay)
	s.mu.Unlock()

	sk, err := key.SecretKeyFromEd25519(cfg.Key)
	if err != nil {
		return fmt.Errorf("peerlink: peer key: %w", err)
	}
	bind := netip.AddrPortFrom(netip.IPv4Unspecified(), cfg.Port)
	if cfg.IPv6 {
		bind = netip.AddrPortFrom(netip.IPv6Unspecified(), cfg.Port) // one dual-stack socket
	}
	if s.o.rule.loopback {
		bind = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), cfg.Port)
	}
	opts := []iroh.Option{
		iroh.WithSecretKey(sk),
		iroh.WithALPNs(ALPN),
		iroh.WithBindAddr(bind),
		iroh.WithRelayMode(relay.ModeCustom(s.relayMap())),
		iroh.WithNetReport(),
		iroh.WithRelayFirstDial(),
		iroh.WithoutSessionResumption(),
		iroh.WithSNIKnock(),
		iroh.WithPathFilter(s.pathAllowed),
		iroh.WithCandidateFilter(s.o.rule.allowed),
		iroh.WithRelayAdmission(s.relayAdmitted),
		iroh.WithRelayDialContext(s.dialRelay),
		iroh.WithRetireRelayPathAfter(cfg.RetireRelay),
		iroh.WithHooks(hooks{s}),
		iroh.WithTransportConfig(&iroh.QUICTransportConfig{KeepAlivePeriod: cfg.KeepAlive, MaxIncomingStreams: MaxIncomingStreams}),
		iroh.WithProxy(proxyFromEnvironment),
	}
	ep, err := iroh.Bind(ctx, opts...)
	if err != nil {
		return fmt.Errorf("peerlink: bind: %w", err)
	}
	rctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.ep, s.ctx, s.cancel = ep, rctx, cancel
	s.resp.ctx = rctx
	s.cache = newPathCache(s.o.cache, s.o.clock())
	s.events = make(chan Event, 256)
	s.mu.Unlock()
	safego.Go(rctx, "peerlink.accept", func() { s.acceptLoop(rctx) })
	safego.Go(rctx, "peerlink.events", func() { s.eventLoop(rctx) })
	safego.Go(rctx, "peerlink.janitor", func() { s.janitor(rctx) })
	safego.Go(rctx, "peerlink.home", func() { s.watchHome(rctx) })
	safego.Go(rctx, "peerlink.addr", func() { s.watchAddr(rctx) })
	return nil
}

// proxyFromEnvironment is HTTPS_PROXY for the relay WebSocket only (4.1.3). With a proxy the proxy
// resolves the relay host, so the address test of the relay dial hook is not applied (anet doctor
// says so).
func proxyFromEnvironment(u *url.URL) (*url.URL, error) {
	return http.ProxyFromEnvironment(&http.Request{URL: u})
}

// relayMap is the go-iroh relay map of the node's own relays, the home relay first.
func (s *Stack) relayMap() *relay.Map {
	s.mu.Lock()
	defer s.mu.Unlock()
	var home []relay.Config
	var rest []relay.Config
	urls := make([]string, 0, len(s.relays))
	for u := range s.relays {
		urls = append(urls, u)
	}
	sort.Strings(urls)
	for _, u := range urls {
		r := s.relays[u]
		c, ok := relayConfig(r)
		if !ok {
			continue
		}
		if r.Home {
			home = append(home, c)
		} else {
			rest = append(rest, c)
		}
	}
	return relay.NewMap(append(home, rest...)...)
}

func relayConfig(r Relay) (relay.Config, bool) {
	u, err := netaddr.ParseRelayURL(r.URL)
	if err != nil {
		return relay.Config{}, false
	}
	var q *relay.QUICConfig
	if r.QADPort != 0 {
		q = &relay.QUICConfig{Port: r.QADPort}
	}
	return relay.NewConfig(u, q), true
}

// normRelay is the normalized form of a relay URL ("" when it does not parse).
func normRelay(s string) string {
	u, err := netaddr.ParseRelayURL(s)
	if err != nil {
		return ""
	}
	return u.String()
}

func (s *Stack) setRelaysLocked(relays []Relay, home string) {
	s.relays = map[string]Relay{}
	nh := normRelay(home)
	for _, r := range relays {
		n := normRelay(r.URL)
		if n == "" {
			continue
		}
		r.Home = r.Home || (nh != "" && n == nh)
		s.relays[n] = r
	}
}

// SetRelays replaces the relay map (4.1.3: Endpoint.InsertRelay and RemoveRelay on pool changes).
func (s *Stack) SetRelays(relays []Relay, home string) {
	s.mu.Lock()
	old := s.relays
	s.setRelaysLocked(relays, home)
	now := s.relays
	ep := s.ep
	s.mu.Unlock()
	if ep == nil {
		return
	}
	for u := range old {
		if _, ok := now[u]; !ok {
			if ru, err := netaddr.ParseRelayURL(u); err == nil {
				ep.RemoveRelay(ru)
			}
		}
	}
	for u, r := range now {
		if _, ok := old[u]; ok {
			continue
		}
		if c, ok := relayConfig(r); ok {
			_, _ = ep.InsertRelay(c.URL, &c)
		}
	}
}

// relayAllowed reports whether a relay URL may be used: one of the node's relays or a roster relay
// (4.1.5). A pinned relay (P2 peer relays) is not supported yet and refused.
func (s *Stack) relayAllowed(u string) bool {
	n := normRelay(u)
	if n == "" {
		return false
	}
	s.mu.Lock()
	_, own := s.relays[n]
	cfg := s.cfg
	s.mu.Unlock()
	if own {
		return true
	}
	if cfg == nil || cfg.RosterRelay == nil {
		return false
	}
	return cfg.RosterRelay(u) || cfg.RosterRelay(n)
}

// pathAllowed is the path filter (WithPathFilter): IP paths pass the address rules, relay paths
// only for an allowed relay.
func (s *Stack) pathAllowed(_ key.EndpointID, a netaddr.TransportAddr) bool {
	switch t := a.(type) {
	case netaddr.IPAddr:
		return s.o.rule.allowed(t.Addr)
	case *netaddr.IPAddr:
		return s.o.rule.allowed(t.Addr)
	case netaddr.RelayAddr:
		return s.relayAllowed(t.URL.String())
	case *netaddr.RelayAddr:
		return s.relayAllowed(t.URL.String())
	}
	return false
}

// dialRelay is the relay dial hook (F9, SR-17): the host is resolved once, and only an address
// that passes the address rules is dialled.
func (s *Stack) dialRelay(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
	}
	var d net.Dialer
	var lastErr error = errors.New("peerlink: the relay host resolves to no address this node may dial")
	for _, ip := range ips {
		if s.o.rule.refusedIP(ip) != "" {
			continue
		}
		c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// endpointOf converts a go-iroh endpoint ID.
func endpointOf(id key.EndpointID) EndpointID { return EndpointID(id.Bytes()) }

// admittedConn is AdmittedConn plus the endpoints this node is dialing or delivering to (4.1.4).
func (s *Stack) admittedConn(id EndpointID) bool {
	s.mu.Lock()
	cfg := s.cfg
	_, dialing := s.dialing[id]
	pc := s.best[id]
	s.mu.Unlock()
	if dialing {
		return true
	}
	if pc != nil {
		pc.mu.Lock()
		out := pc.outbound > 0
		pc.mu.Unlock()
		if out {
			return true
		}
	}
	return cfg != nil && cfg.AdmittedConn != nil && cfg.AdmittedConn(id)
}

// relayAdmitted is the F3 predicate on a relay datagram's source.
func (s *Stack) relayAdmitted(id key.EndpointID) bool { return s.admittedConn(endpointOf(id)) }

// hooks are the endpoint hooks: AfterHandshake applies AdmittedConn to every accepted connection.
type hooks struct{ s *Stack }

func (hooks) BeforeConnect(context.Context, netaddr.EndpointAddr, string) error { return nil }

func (h hooks) AfterHandshake(_ context.Context, c *iroh.Conn) error {
	if c.Side() == iroh.SideClient {
		return nil // dialled: TLS authenticated the endpoint this node chose to dial
	}
	if !h.s.admittedConn(endpointOf(c.RemoteID())) {
		h.s.ctr.inc(CtrConnRefused)
		return iroh.RejectHandshake(CodeRefused, "refused")
	}
	return nil
}

// acceptLoop accepts connections until the stack closes.
func (s *Stack) acceptLoop(ctx context.Context) {
	for {
		c, err := s.endpoint().Accept(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, iroh.ErrEndpointClosed) {
				return
			}
			continue // a refused or failed handshake
		}
		if c.ALPN() != ALPN {
			_ = c.CloseWithError(CodeRefused, "refused")
			continue
		}
		s.ctr.inc(CtrAccept)
		s.register(c)
	}
}

func (s *Stack) endpoint() *iroh.Endpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ep
}

// register adds a connection and starts its stream and path watchers, within MaxConnsPerEndpoint
// and MaxConns (4.1.8, security review H-1): past either bound the least recently used idle
// connection (of the endpoint, then of the node) is closed, and when none is idle the new
// connection is refused. It returns the connection to use for the endpoint: c's own, or for a
// refused c the endpoint's existing one (nil when there is none).
func (s *Stack) register(c *iroh.Conn) *peerConn {
	pc := &peerConn{c: c, id: endpointOf(c.RemoteID()), last: s.o.clock()}
	s.mu.Lock()
	ctx := s.ctx
	var evict []*peerConn
	refuse := false
	n := 0
	for other := range s.conns {
		if other.id == pc.id {
			n++
		}
	}
	if n >= MaxConnsPerEndpoint {
		if old := s.lruIdleLocked(func(o *peerConn) bool { return o.id == pc.id }); old != nil {
			evict = append(evict, old)
		} else {
			refuse = true
		}
	}
	if !refuse && len(s.conns)+1-len(evict) > MaxConns {
		if old := s.lruIdleLocked(func(o *peerConn) bool { return len(evict) == 0 || o != evict[0] }); old != nil {
			evict = append(evict, old)
		} else {
			refuse = true
		}
	}
	var keep *peerConn
	if refuse {
		keep = s.best[pc.id]
	} else {
		s.conns[pc] = struct{}{}
		s.best[pc.id] = pc
	}
	s.mu.Unlock()
	if refuse {
		s.ctr.inc(CtrConnLimit)
		_ = c.CloseWithError(CodeRefused, "busy")
		return keep
	}
	for _, e := range evict {
		s.closeConn(e, CodeIdle, "idle")
	}
	safego.Go(ctx, "peerlink.streams", func() { s.streamLoop(ctx, pc) })
	safego.Go(ctx, "peerlink.paths", func() { s.pathLoop(ctx, pc) })
	return pc
}

// lruIdleLocked is the least recently used idle connection for which ok holds.
func (s *Stack) lruIdleLocked(ok func(*peerConn) bool) *peerConn {
	var lru *peerConn
	var at time.Time
	for pc := range s.conns {
		if !ok(pc) {
			continue
		}
		pc.mu.Lock()
		idle := pc.active == 0 && pc.outbound == 0
		last := pc.last
		pc.mu.Unlock()
		if idle && (lru == nil || last.Before(at)) {
			lru, at = pc, last
		}
	}
	return lru
}

func (s *Stack) closeConn(pc *peerConn, code uint64, reason string) {
	_ = pc.c.CloseWithError(code, reason)
	s.forget(pc)
}

// forget removes a connection that closed.
func (s *Stack) forget(pc *peerConn) {
	s.mu.Lock()
	_, had := s.conns[pc]
	delete(s.conns, pc)
	if s.best[pc.id] == pc {
		delete(s.best, pc.id)
		for other := range s.conns { // another connection to the same endpoint takes its place
			if other.id == pc.id {
				s.best[pc.id] = other
				break
			}
		}
	}
	s.mu.Unlock()
	pc.mu.Lock()
	pc.closed = true
	pc.mu.Unlock()
	if had {
		s.emit(Event{Kind: nodesvc.ConnClosed, Peer: pc.id})
	}
}

func (pc *peerConn) streamStart() {
	pc.mu.Lock()
	pc.active++
	pc.mu.Unlock()
}

func (pc *peerConn) streamEnd(now time.Time) {
	pc.mu.Lock()
	pc.active--
	pc.last = now
	pc.mu.Unlock()
}

// streamLoop accepts the streams the remote opens and serves each on its own goroutine.
func (s *Stack) streamLoop(ctx context.Context, pc *peerConn) {
	defer s.forget(pc)
	for {
		st, err := pc.c.AcceptStream(ctx)
		if err != nil {
			return
		}
		pc.streamStart()
		safego.Go(ctx, "peerlink.serve", func() {
			defer pc.streamEnd(s.o.clock())
			cs := &countingStream{stream: st}
			s.resp.serveStream(cs, pc.id)
			s.countBytes(pc, cs.tx, cs.rx)
		})
	}
}

// countingStream counts the bytes of a stream for the peer-bytes counters.
type countingStream struct {
	stream
	tx, rx uint64
}

func (c *countingStream) Read(p []byte) (int, error) {
	n, err := c.stream.Read(p)
	c.rx += uint64(n)
	return n, err
}

func (c *countingStream) Write(p []byte) (int, error) {
	n, err := c.stream.Write(p)
	c.tx += uint64(n)
	return n, err
}

// countBytes attributes a stream's bytes to the connection's current path kind.
func (s *Stack) countBytes(pc *peerConn, tx, rx uint64) {
	pc.mu.Lock()
	k := pc.path
	pc.mu.Unlock()
	if k == nodesvc.PathDirect {
		s.ctr.add(CtrBytesDirectTx, tx)
		s.ctr.add(CtrBytesDirectRx, rx)
		return
	}
	s.ctr.add(CtrBytesRelayTx, tx)
	s.ctr.add(CtrBytesRelayRx, rx)
}

// pathLoop follows the connection's path selection: path events, counters and the path cache.
func (s *Stack) pathLoop(ctx context.Context, pc *peerConn) {
	ch, err := pc.c.WatchPaths(ctx)
	if err != nil {
		return
	}
	s.notePath(pc)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pc.c.Context().Done():
			return
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-tick.C: // a route change without a path event (F10 failover)
		}
		s.notePath(pc)
	}
}

// selectedDirect returns the address of the path go-iroh has selected for application data when
// that path is a validated direct (IP) path: a connection dialled to a direct address, or accepted
// from one, sends there from the start, without the move from the relay that DirectRoute reports.
// When the selected path is relayed, or none is selected, the connection is on the relay: a
// connection whose initial path was direct and that fell back to the relay counts as relayed
// (review of c1cb86cf).
func selectedDirect(paths []iroh.PathInfo) (netip.AddrPort, bool) {
	for _, p := range paths {
		if !p.Selected {
			continue
		}
		if p.Relayed || !p.HasAddr || !p.Validated {
			return netip.AddrPort{}, false
		}
		if ip, ok := p.Addr.(netaddr.IPAddr); ok && ip.Addr.IsValid() {
			return ip.Addr, true
		}
		return netip.AddrPort{}, false
	}
	return netip.AddrPort{}, false
}

// notePath reads the connection's current path and reports a change.
func (s *Stack) notePath(pc *peerConn) {
	kind := nodesvc.PathRelay
	var fam uint8
	var rtt time.Duration
	route, direct := pc.c.DirectRoute()
	if !direct {
		route, direct = selectedDirect(pc.c.Paths())
	}
	if direct {
		kind = nodesvc.PathDirect
		fam = 4
		if route.Addr().Unmap().Is6() {
			fam = 6
		}
		for _, p := range pc.c.Paths() {
			if p.HasAddr && p.HasRTT {
				if ip, ok := p.Addr.(netaddr.IPAddr); ok && ip.Addr == route {
					rtt = p.RTT
				}
			}
		}
	} else {
		for _, p := range pc.c.Paths() {
			if p.HasRTT {
				rtt = p.RTT
			}
		}
	}
	pc.mu.Lock()
	changed := pc.path != kind
	pc.path = kind
	pc.mu.Unlock()
	if !changed {
		return
	}
	if kind == nodesvc.PathDirect {
		s.ctr.inc(CtrPathDirect)
		if s.cache != nil {
			s.cache.note(pc.id, route, rtt, s.o.clock())
		}
	} else {
		s.ctr.inc(CtrPathRelay)
	}
	s.emit(Event{Kind: nodesvc.PathChanged, Peer: pc.id, Path: kind, Family: fam, RTT: rtt})
}

// emit queues an event for the configuration's Events function; a full queue drops it.
func (s *Stack) emit(e Event) {
	s.mu.Lock()
	ch := s.events
	closed := s.closed
	s.mu.Unlock()
	if ch == nil || closed {
		return
	}
	select {
	case ch <- e:
	default:
	}
}

func (s *Stack) eventLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-s.events:
			if cfg := s.config(); cfg != nil && cfg.Events != nil {
				cfg.Events(e)
			}
		}
	}
}

// janitor closes idle connections, mirrors go-iroh's counters and writes the path cache.
func (s *Stack) janitor(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.closeIdle()
		s.mirrorMetrics()
		if s.cache != nil {
			_ = s.cache.flush(s.o.clock())
		}
	}
}

func (s *Stack) closeIdle() {
	cfg := s.config()
	if cfg == nil {
		return
	}
	now := s.o.clock()
	var idle []*peerConn
	s.mu.Lock()
	for pc := range s.conns {
		pc.mu.Lock()
		if pc.active == 0 && pc.outbound == 0 && now.Sub(pc.last) >= cfg.IdleClose {
			idle = append(idle, pc)
		}
		pc.mu.Unlock()
	}
	s.mu.Unlock()
	for _, pc := range idle {
		s.ctr.inc(CtrIdleClosed)
		s.closeConn(pc, CodeIdle, "idle")
	}
}

func (s *Stack) mirrorMetrics() {
	ep := s.endpoint()
	if ep == nil {
		return
	}
	m := ep.Metrics()
	s.ctr.set(CtrKnockRefused, m.KnockRefused)
	s.ctr.set(CtrRelayDropped, m.Socket.RecvRelayRefused)
	s.ctr.set(CtrRelayRetired, m.RelayPathsRetired)
}

// watchHome follows the home relay connection: RelayState events and the relay-home counters.
func (s *Stack) watchHome(ctx context.Context) {
	obs := s.endpoint().HomeRelayStatus()
	wasUp := false
	upOnce := false
	for {
		st, err := obs.Updated(ctx)
		if err != nil {
			return
		}
		up := st != nil && st.IsConnected()
		if up == wasUp {
			continue
		}
		wasUp = up
		if up {
			if upOnce {
				s.ctr.inc(CtrRelayHomeReconn)
			}
			upOnce = true
			s.ctr.inc(CtrRelayHomeUp)
		}
		url := ""
		if st != nil {
			url = s.configuredRelay(st.URL.String())
		}
		s.emit(Event{Kind: nodesvc.RelayState, Relay: url, Up: up})
		s.noteLocator()
	}
}

// watchAddr reports LocatorChanged when the endpoint's own addresses change.
func (s *Stack) watchAddr(ctx context.Context) {
	obs := s.endpoint().WatchAddr()
	for {
		if _, err := obs.Updated(ctx); err != nil {
			return
		}
		s.noteLocator()
	}
}

func (s *Stack) noteLocator() {
	l, ok := s.Local()
	s.mu.Lock()
	changed := ok != s.lastOK || !sameLocator(l, s.lastLoc)
	s.lastLoc, s.lastOK = l, ok
	s.mu.Unlock()
	if changed {
		s.emit(Event{Kind: nodesvc.LocatorChanged, Locator: l})
	}
}

func sameLocator(a, b Locator) bool {
	if a.ID != b.ID || a.Relay != b.Relay || len(a.Direct) != len(b.Direct) {
		return false
	}
	for i := range a.Direct {
		if a.Direct[i] != b.Direct[i] {
			return false
		}
	}
	return true
}

// configuredRelay returns the relay URL as configured (the roster's spelling) for a normalized one.
func (s *Stack) configuredRelay(u string) string {
	n := normRelay(u)
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.relays[n]; ok {
		return r.URL
	}
	return u
}

// Local is this node's locator after the address rules (4.1.5): the home relay while it is
// connected, and at most four advertised direct addresses, IPv6 first: the addresses bound
// locally (items 1 and 2; private ones only with peer.lan), then what go-iroh learned. The QAD
// reflexive IPv4 address is advertised only when the net report says the mapping does not vary
// by destination.
func (s *Stack) Local() (Locator, bool) {
	ep := s.endpoint()
	if ep == nil {
		return Locator{}, false
	}
	l := Locator{Profile: 1, ID: endpointOf(ep.ID())}
	if st := ep.HomeRelayStatus().Current(); st != nil && st.IsConnected() {
		l.Relay = s.configuredRelay(st.URL.String())
	}
	host := hostAddrs
	if s.o.hostAddrs != nil {
		host = s.o.hostAddrs
	}
	cands := append(boundAddrs(ep.LocalAddr(), host()), ep.Addr().IPAddrs()...)
	if rep, ok := ep.NetReport(); ok && rep.GlobalV4.IsValid() && rep.MappingVariesByDestV4 != nil && *rep.MappingVariesByDestV4 {
		cands = removeAddr(cands, rep.GlobalV4)
	}
	l.Direct = s.o.rule.advertised(cands)
	return l, l.Relay != "" || len(l.Direct) > 0
}

// hostAddrs lists the host's unicast interface addresses.
func hostAddrs() []netip.Addr {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				out = append(out, ip.Unmap())
			}
		}
	}
	return out
}

// boundAddrs is the direct addresses the socket at local is reachable on: local itself when it is
// bound to one address, otherwise every interface address at its port (IPv4 only for an IPv4
// socket; a dual-stack socket takes both). The address rules are applied by the caller.
func boundAddrs(local netip.AddrPort, host []netip.Addr) []netip.AddrPort {
	if !local.IsValid() || local.Port() == 0 {
		return nil
	}
	if !local.Addr().IsUnspecified() {
		return []netip.AddrPort{local}
	}
	v4Only := local.Addr().Is4()
	var out []netip.AddrPort
	for _, ip := range host {
		ip = ip.Unmap()
		if !ip.IsValid() || (v4Only && !ip.Is4()) {
			continue
		}
		out = append(out, netip.AddrPortFrom(ip, local.Port()))
	}
	return out
}

func removeAddr(list []netip.AddrPort, a netip.AddrPort) []netip.AddrPort {
	out := list[:0:0]
	for _, x := range list {
		if x != a {
			out = append(out, x)
		}
	}
	return out
}

// Connected reports whether a connection to id is open and its current path kind.
func (s *Stack) Connected(id EndpointID) (bool, PathKind) {
	s.mu.Lock()
	pc := s.best[id]
	s.mu.Unlock()
	if pc == nil {
		return false, nodesvc.PathNone
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.closed {
		return false, nodesvc.PathNone
	}
	if pc.path == nodesvc.PathNone {
		return true, nodesvc.PathRelay
	}
	return true, pc.path
}

// Deliver sends one envelope to toAID at the endpoint of to and returns the remote's answer.
func (s *Stack) Deliver(ctx context.Context, to Locator, toAID string, env []byte) ([]byte, bool, error) {
	ep := s.endpoint()
	if ep == nil {
		return nil, false, ErrNotStarted
	}
	if to.Profile != 1 || to.ID == endpointOf(ep.ID()) || len(to.Pin) != 0 {
		return nil, false, ErrLocator
	}
	relayURL := ""
	if to.Relay != "" && s.relayAllowed(to.Relay) {
		relayURL = to.Relay
	}
	var direct []netip.AddrPort
	for _, a := range to.Direct {
		if s.o.rule.allowed(a) {
			direct = append(direct, a)
		}
	}
	s.mu.Lock()
	pc := s.best[to.ID]
	s.mu.Unlock()
	if pc == nil && relayURL == "" && len(direct) == 0 {
		return nil, false, ErrLocator
	}
	// Above peer.relay_max_envelope only an open direct path takes the envelope; a new dial is
	// relay first, so it goes to the hub (4.4.3).
	if cfg := s.config(); cfg != nil && uint64(len(env)) > cfg.RelayMaxEnvelope {
		if open, kind := s.Connected(to.ID); !open || kind != nodesvc.PathDirect {
			return nil, false, ErrRelayTooLarge
		}
	}
	pc, err := s.connFor(ctx, to.ID, relayURL, direct)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		pc.mu.Lock()
		pc.outbound--
		pc.last = s.o.clock()
		pc.mu.Unlock()
	}()
	s.ctr.inc(CtrDeliver)
	octx, cancel := context.WithTimeout(ctx, deliverTimeout(len(env)))
	defer cancel()
	st, err := pc.c.OpenStreamSync(octx)
	if err != nil {
		return nil, false, fmt.Errorf("peerlink: open stream: %w", err)
	}
	pc.streamStart()
	defer pc.streamEnd(s.o.clock())
	cs := &countingStream{stream: st}
	dack, handed, err := deliverStream(octx, cs, toAID, env, s.o.clock())
	s.countBytes(pc, cs.tx, cs.rx)
	if c := answerCounter(err); c != "" {
		s.ctr.inc(c)
	}
	return dack, handed, err
}

// Usable reports whether to offers an address this node may dial: the go-iroh profile, no pin, not
// this node's own endpoint, and a relay of the node's own relay map or the roster, or a direct
// address that passes the address rules (4.1.5, 4.2.4). It asks nothing of the network.
func (s *Stack) Usable(to Locator) bool {
	ep := s.endpoint()
	if ep == nil || to.Profile != 1 || len(to.Pin) != 0 || to.ID == endpointOf(ep.ID()) {
		return false
	}
	if to.Relay != "" && s.relayAllowed(to.Relay) {
		return true
	}
	for _, a := range to.Direct {
		if s.o.rule.allowed(a) {
			return true
		}
	}
	return false
}

// connFor returns an open connection to id with its outbound count raised, dialling when there is
// none: concurrent calls for one endpoint share one dial.
func (s *Stack) connFor(ctx context.Context, id EndpointID, relayURL string, direct []netip.AddrPort) (*peerConn, error) {
	for {
		s.mu.Lock()
		if pc := s.best[id]; pc != nil {
			pc.mu.Lock()
			ok := !pc.closed
			if ok {
				pc.outbound++
			}
			pc.mu.Unlock()
			if ok {
				s.mu.Unlock()
				return pc, nil
			}
		}
		if call := s.dialing[id]; call != nil {
			s.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if call.err != nil {
				return nil, call.err
			}
			continue // the dialled connection is now in best
		}
		call := &dialCall{done: make(chan struct{})}
		s.dialing[id] = call
		s.mu.Unlock()

		pc, err := s.dial(ctx, id, relayURL, direct)
		s.mu.Lock()
		delete(s.dialing, id)
		if pc != nil {
			pc.mu.Lock()
			pc.outbound++
			pc.mu.Unlock()
		}
		s.mu.Unlock()
		call.pc, call.err = pc, err
		close(call.done)
		return pc, err
	}
}

// dial connects relay first (4.4.2): EndpointAddr{id, relay} plus at most one cached direct
// address; the PeerCred's direct addresses when there is no relay or the relay dial has not
// completed within RelayGrace. The handshake must be complete within ConnectBudget.
func (s *Stack) dial(ctx context.Context, id EndpointID, relayURL string, direct []netip.AddrPort) (*peerConn, error) {
	s.ctr.inc(CtrDial)
	ep := s.endpoint()
	rid := key.UncheckedEndpointID(id)
	start := s.o.clock()
	bctx, cancel := context.WithTimeout(ctx, ConnectBudget)
	defer cancel()
	var c *iroh.Conn
	var err error = ErrConnect
	if relayURL != "" {
		ru, perr := netaddr.ParseRelayURL(relayURL)
		if perr == nil {
			addr := netaddr.NewEndpointAddr(rid).WithRelayURL(ru)
			if s.cache != nil {
				if a, ok := s.cache.fresh(id, start); ok && s.o.rule.allowed(a) {
					addr = addr.WithIP(a)
				}
			}
			rctx := bctx
			if len(direct) > 0 {
				var rcancel context.CancelFunc
				rctx, rcancel = context.WithTimeout(bctx, RelayGrace)
				defer rcancel()
			}
			c, err = s.connect(rctx, ep, addr)
		}
	}
	if c == nil && len(direct) > 0 && bctx.Err() == nil {
		addr := netaddr.NewEndpointAddr(rid)
		for _, a := range direct {
			addr = addr.WithIP(a)
		}
		c, err = s.connect(bctx, ep, addr)
	}
	if c == nil {
		s.ctr.inc(CtrDialFail)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrConnect, oneLine(err))
	}
	pc := s.register(c)
	if pc == nil {
		return nil, fmt.Errorf("%w: connection limit", ErrConnect)
	}
	return pc, nil
}

// connect dials addr and waits for the full handshake (handshake_first, F6).
func (s *Stack) connect(ctx context.Context, ep *iroh.Endpoint, addr netaddr.EndpointAddr) (*iroh.Conn, error) {
	c, err := ep.Connect(ctx, addr, ALPN)
	if err != nil {
		return nil, err
	}
	select {
	case <-c.HandshakeComplete():
		return c, nil
	case <-ctx.Done():
		_ = c.CloseWithError(CodeIdle, "idle")
		return nil, ctx.Err()
	}
}

func oneLine(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// Admission re-checks the open connections against AdmittedConn and closes those no longer
// admitted that carry no delivery of this node (4.1.4).
func (s *Stack) Admission() {
	var refused []*peerConn
	s.mu.Lock()
	all := make([]*peerConn, 0, len(s.conns))
	for pc := range s.conns {
		all = append(all, pc)
	}
	s.mu.Unlock()
	for _, pc := range all {
		pc.mu.Lock()
		out := pc.outbound > 0
		pc.mu.Unlock()
		if out {
			continue
		}
		cfg := s.config()
		if cfg == nil || cfg.AdmittedConn == nil || !cfg.AdmittedConn(pc.id) {
			refused = append(refused, pc)
		}
	}
	for _, pc := range refused {
		s.ctr.inc(CtrConnRefused)
		s.closeConn(pc, CodeRefused, "refused")
	}
}

// Stats returns the connection counts, the byte counters and every node-level counter.
func (s *Stack) Stats() Stats {
	s.mirrorMetrics()
	s.mu.Lock()
	st := Stats{Conns: len(s.conns)}
	for pc := range s.conns {
		pc.mu.Lock()
		st.Streams += pc.active
		pc.mu.Unlock()
	}
	s.mu.Unlock()
	st.Counters = s.ctr.snapshot()
	st.DirectTx, st.DirectRx = st.Counters[CtrBytesDirectTx], st.Counters[CtrBytesDirectRx]
	st.RelayTx, st.RelayRx = st.Counters[CtrBytesRelayTx], st.Counters[CtrBytesRelayRx]
	return st
}

// Close shuts the endpoint down and writes the path cache.
func (s *Stack) Close() error {
	s.mu.Lock()
	if s.closed || s.ep == nil {
		s.closed = true
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ep, cancel := s.ep, s.cancel
	s.mu.Unlock()
	cancel()
	sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer scancel()
	err := ep.Shutdown(sctx)
	if s.cache != nil {
		_ = s.cache.flush(s.o.clock())
	}
	if errors.Is(err, iroh.ErrEndpointClosed) || errors.Is(err, context.DeadlineExceeded) {
		err = nil
	}
	return err
}

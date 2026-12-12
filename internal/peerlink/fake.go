package peerlink

// fake.go: an in-memory nodesvc.PeerStack for the tests of the daemon, the node and module/p2p
// (8.1 "fake.go Stack in daemon tests"). Stacks attached to one FakeNet reach each other by endpoint
// ID; a delivery runs the real protocol code (wire.go) over an in-memory stream, so the responder's
// order of checks, limits and answers are the product's. Connections, relays and paths are
// simulated: a FakeNet decides per pair whether a delivery fails to connect and which path kind it
// reports.

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// FakeNet connects fake stacks.
type FakeNet struct {
	mu     sync.Mutex
	stacks map[EndpointID]*FakeStack
	down   map[EndpointID]bool     // endpoints that cannot be reached
	paths  map[EndpointID]PathKind // path kind reported for connections to an endpoint
}

// NewFakeNet returns an empty network.
func NewFakeNet() *FakeNet {
	return &FakeNet{stacks: map[EndpointID]*FakeStack{}, down: map[EndpointID]bool{}, paths: map[EndpointID]PathKind{}}
}

// SetDown makes id unreachable (a dial to it fails without handing a byte) or reachable again.
func (n *FakeNet) SetDown(id EndpointID, down bool) {
	n.mu.Lock()
	n.down[id] = down
	n.mu.Unlock()
}

// SetPath sets the path kind connections to id report (default relay).
func (n *FakeNet) SetPath(id EndpointID, k PathKind) {
	n.mu.Lock()
	n.paths[id] = k
	n.mu.Unlock()
}

// FakeStack is one node's stack on a FakeNet.
type FakeStack struct {
	net  *FakeNet
	ctr  counters
	lim  *limits
	resp *responder

	mu       sync.Mutex
	cfg      *Config
	id       EndpointID
	relay    string
	conns    map[EndpointID]bool
	started  bool
	closed   bool
	ctx      context.Context
	localOK  bool
	delivers []FakeDelivery
}

// FakeDelivery records one Deliver call.
type FakeDelivery struct {
	To    Locator
	ToAID string
	Size  int
}

// NewStack returns a fake stack attached to n. Its locator names relay (may be "").
func (n *FakeNet) NewStack(relay string) *FakeStack {
	s := &FakeStack{net: n, lim: newLimits(), relay: relay, conns: map[EndpointID]bool{}, localOK: true}
	s.ctr.init()
	s.resp = &responder{lim: s.lim, ctr: &s.ctr, now: time.Now, cfg: func() *Config {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cfg
	}}
	return s
}

var _ nodesvc.PeerStack = (*FakeStack)(nil)

// Start records cfg and attaches the stack under its key's endpoint ID.
func (s *FakeStack) Start(ctx context.Context, cfg Config) error {
	if len(cfg.Key) != ed25519.PrivateKeySize {
		return errors.New("peerlink: the node peer key is not an Ed25519 private key")
	}
	s.mu.Lock()
	c := cfg
	s.cfg = &c
	copy(s.id[:], cfg.Key.Public().(ed25519.PublicKey))
	s.started = true
	s.ctx = ctx
	s.resp.ctx = ctx
	s.mu.Unlock()
	s.net.mu.Lock()
	s.net.stacks[s.id] = s
	s.net.mu.Unlock()
	return nil
}

// ID is the stack's endpoint ID (after Start).
func (s *FakeStack) ID() EndpointID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// SetLocalOK makes Local report ok or not.
func (s *FakeStack) SetLocalOK(ok bool) {
	s.mu.Lock()
	s.localOK = ok
	s.mu.Unlock()
}

// SetRelay changes the relay of the stack's locator.
func (s *FakeStack) SetRelay(relay string) {
	s.mu.Lock()
	s.relay = relay
	s.mu.Unlock()
}

// Local returns the stack's locator.
func (s *FakeStack) Local() (Locator, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || !s.localOK {
		return Locator{}, false
	}
	return Locator{Profile: 1, ID: s.id, Relay: s.relay}, s.relay != ""
}

// Deliver runs the protocol against the stack of to.ID: the remote's AdmittedConn, then the
// responder on an in-memory stream.
func (s *FakeStack) Deliver(ctx context.Context, to Locator, toAID string, env []byte) ([]byte, bool, error) {
	s.mu.Lock()
	if !s.started || s.closed {
		s.mu.Unlock()
		return nil, false, ErrNotStarted
	}
	self := s.id
	s.delivers = append(s.delivers, FakeDelivery{To: to, ToAID: toAID, Size: len(env)})
	s.mu.Unlock()
	if to.Profile != 1 || to.ID == self {
		return nil, false, ErrLocator
	}
	s.net.mu.Lock()
	r := s.net.stacks[to.ID]
	down := s.net.down[to.ID]
	s.net.mu.Unlock()
	if max := s.relayMax(); uint64(len(env)) > max {
		s.net.mu.Lock()
		kind := s.net.paths[to.ID]
		s.net.mu.Unlock()
		if kind != nodesvc.PathDirect {
			return nil, false, ErrRelayTooLarge
		}
	}
	if r == nil || down || r.isClosed() {
		s.ctr.inc(CtrDialFail)
		return nil, false, ErrConnect
	}
	rcfg := r.config()
	if rcfg == nil || rcfg.AdmittedConn == nil || !rcfg.AdmittedConn(self) {
		s.ctr.inc(CtrDialFail)
		r.ctr.inc(CtrConnRefused)
		return nil, false, ErrConnect
	}
	s.mu.Lock()
	s.conns[to.ID] = true
	s.mu.Unlock()
	r.mu.Lock()
	r.conns[self] = true
	r.mu.Unlock()
	s.ctr.inc(CtrDeliver)
	a, b := newMemStreamPair()
	done := make(chan struct{})
	safego.Go(r.ctxOr(ctx), "peerlink.fake-serve", func() {
		defer close(done)
		r.resp.serveStream(b, self, &connSlots{})
	})
	dack, handed, err := deliverStream(ctx, a, toAID, env, time.Now())
	if c := answerCounter(err); c != "" {
		s.ctr.inc(c)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	return dack, handed, err
}

// relayMax is the configured peer.relay_max_envelope, or its default.
func (s *FakeStack) relayMax() uint64 {
	if c := s.config(); c != nil && c.RelayMaxEnvelope > 0 {
		return c.RelayMaxEnvelope
	}
	return DefaultRelayMaxEnvelope
}

// Usable is Stack.Usable for the fake: the profile, no pin, not itself, and a relay or a direct
// address.
func (s *FakeStack) Usable(to Locator) bool {
	s.mu.Lock()
	self := s.id
	s.mu.Unlock()
	return to.Profile == 1 && len(to.Pin) == 0 && to.ID != self && (to.Relay != "" || len(to.Direct) > 0)
}

func (s *FakeStack) ctxOr(ctx context.Context) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx != nil {
		return s.ctx
	}
	return ctx
}

func (s *FakeStack) config() *Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *FakeStack) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Delivered returns the Deliver calls so far.
func (s *FakeStack) Delivered() []FakeDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]FakeDelivery(nil), s.delivers...)
}

// Connected reports a connection opened by an earlier delivery, with the network's path kind.
func (s *FakeStack) Connected(id EndpointID) (bool, PathKind) {
	s.mu.Lock()
	open := s.conns[id]
	s.mu.Unlock()
	if !open {
		return false, nodesvc.PathNone
	}
	s.net.mu.Lock()
	k := s.net.paths[id]
	s.net.mu.Unlock()
	if k == nodesvc.PathNone {
		k = nodesvc.PathRelay
	}
	return true, k
}

// SetRelays records nothing: the fake has no relay map.
func (s *FakeStack) SetRelays([]Relay, string) {}

// Admission closes the fake connections whose remote is no longer admitted.
func (s *FakeStack) Admission() {
	cfg := s.config()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.conns {
		if cfg == nil || cfg.AdmittedConn == nil || !cfg.AdmittedConn(id) {
			delete(s.conns, id)
		}
	}
}

// Stats returns the fake's counters.
func (s *FakeStack) Stats() Stats {
	s.mu.Lock()
	n := len(s.conns)
	s.mu.Unlock()
	return Stats{Conns: n, Counters: s.ctr.snapshot()}
}

// Close detaches the stack.
func (s *FakeStack) Close() error {
	s.mu.Lock()
	s.closed = true
	id := s.id
	s.mu.Unlock()
	s.net.mu.Lock()
	if s.net.stacks[id] == s {
		delete(s.net.stacks, id)
	}
	s.net.mu.Unlock()
	return nil
}

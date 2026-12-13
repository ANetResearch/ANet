package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// stubPeerStack is a running peer stack with a fixed locator.
type stubPeerStack struct{ started chan struct{} }

func (s *stubPeerStack) Start(context.Context, nodesvc.PeerConfig) error {
	close(s.started)
	return nil
}
func (s *stubPeerStack) Local() (nodesvc.Locator, bool) {
	return nodesvc.Locator{Profile: 1, Relay: "https://relay.test/",
		Direct: []netip.AddrPort{netip.MustParseAddrPort("[2001:4860::8]:7000"), netip.MustParseAddrPort("8.8.8.8:7000")}}, true
}
func (s *stubPeerStack) Deliver(context.Context, nodesvc.Locator, string, []byte) ([]byte, bool, error) {
	return nil, false, nodesvc.ErrTemporary
}
func (s *stubPeerStack) Connected(nodesvc.EndpointID) (bool, nodesvc.PathKind) { return false, 0 }
func (s *stubPeerStack) SetRelays([]nodesvc.Relay, string)                     {}
func (s *stubPeerStack) Admission()                                            {}
func (s *stubPeerStack) Stats() nodesvc.PeerStats                              { return nodesvc.PeerStats{Conns: 2} }
func (s *stubPeerStack) Close() error                                          { return nil }

type stubTokens struct{}

func (stubTokens) Counters() map[string]uint64 {
	return map[string]uint64{"peer-token-issued": 4, "peer-token-redeemed": 1, "peer-token-refused": 0}
}

// The token client starts once the endpoint runs, with the node directory and the peer key, and its
// counters are in the node's peer status (anet node peer, anet doctor node.peer).
func TestPeerStatusShowsTokenCounters(t *testing.T) {
	l := testHome(t, "default")
	st := &stubPeerStack{started: make(chan struct{})}
	var dir string
	var key ed25519.PrivateKey
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: st,
		PeerStarted: func(_ context.Context, d string, k ed25519.PrivateKey, _ nodesvc.HubPool, _ bool) nodesvc.PeerTokens {
			dir, key = d, k
			return stubTokens{}
		}})
	<-st.started
	p := tn.Status().Peer
	if p.State != "running" || p.Conns != 2 || p.Relay != "https://relay.test/" ||
		strings.Join(p.Direct, " ") != "[2001:4860::8]:7000 8.8.8.8:7000" {
		t.Fatalf("peer status %+v", p)
	}
	if p.Tokens["peer-token-issued"] != 4 || p.Tokens["peer-token-redeemed"] != 1 {
		t.Fatalf("token counters %v", p.Tokens)
	}
	if dir != l.Dir() || len(key) != ed25519.PrivateKeySize {
		t.Fatalf("token client started with dir %q and a key of %d bytes", dir, len(key))
	}
}

// rotStack is a peer stack that records its start key and closing.
type rotStack struct {
	stubPeerStack
	key    ed25519.PrivateKey
	closed atomic.Bool
}

func (s *rotStack) Start(ctx context.Context, cfg nodesvc.PeerConfig) error {
	s.key = cfg.Key
	return s.stubPeerStack.Start(ctx, cfg)
}
func (s *rotStack) Close() error { s.closed.Store(true); return nil }

// rotTokens records the two phases of a rotation: the key prepared, then the finish with what
// peer.key held at that moment.
type rotTokens struct {
	stubTokens
	path     string
	prepared chan ed25519.PrivateKey
	rotated  chan ed25519.PrivateKey // finish(true): the key the client switched to
	rolled   chan ed25519.PrivateKey // finish(false)
	onDisk   chan []byte             // peer.key when finish was called
}

func newRotTokens(path string) rotTokens {
	return rotTokens{path: path, prepared: make(chan ed25519.PrivateKey, 1), rotated: make(chan ed25519.PrivateKey, 1),
		rolled: make(chan ed25519.PrivateKey, 1), onDisk: make(chan []byte, 1)}
}

func (r rotTokens) PrepareRotate(k ed25519.PrivateKey) func(bool) {
	r.prepared <- k
	return func(written bool) {
		b, _ := os.ReadFile(r.path)
		r.onDisk <- b
		if written {
			r.rotated <- k
		} else {
			r.rolled <- k
		}
	}
}

// anet node rotate-peer-key: a new peer.key, the old stack closed and a new one started with the
// new key, the token client told before peer.key changes, and the endpoint ID in the status.
func TestNodeRotatePeerKey(t *testing.T) {
	l := testHome(t, "default")
	first := &rotStack{stubPeerStack: stubPeerStack{started: make(chan struct{})}}
	var stacks []*rotStack
	tok := newRotTokens(l.PeerKeyPath())
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: first,
		NewPeer: func() nodesvc.PeerStack {
			s := &rotStack{stubPeerStack: stubPeerStack{started: make(chan struct{})}}
			stacks = append(stacks, s)
			return s
		},
		PeerStarted: func(context.Context, string, ed25519.PrivateKey, nodesvc.HubPool, bool) nodesvc.PeerTokens {
			return tok
		},
	})
	<-first.started
	before, _ := os.ReadFile(l.PeerKeyPath())
	oldID := tn.Status().Peer.Endpoint
	id, err := tn.rotatePeerKey()
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(l.PeerKeyPath())
	if bytes.Equal(before, after) {
		t.Fatal("peer.key unchanged")
	}
	k, _, err := decodePeerKey(after)
	if err != nil || !bytes.Equal(k.Public().(ed25519.PublicKey), id[:]) {
		t.Fatalf("peer.key does not hold the new key: %v", err)
	}
	if !first.closed.Load() || len(stacks) != 1 || !bytes.Equal(stacks[0].key, k) {
		t.Fatalf("restart: old closed %v, new stacks %d", first.closed.Load(), len(stacks))
	}
	select {
	case rk := <-tok.rotated:
		if !rk.Equal(k) {
			t.Fatal("the token client got another key")
		}
		if disk := <-tok.onDisk; !bytes.Equal(disk, after) {
			t.Fatal("the token client switched before peer.key held the new key")
		}
	default:
		t.Fatal("the token client was not told")
	}
	p := tn.Status().Peer
	if p.State != "running" || p.Endpoint == oldID || p.Endpoint != endpointText(id) {
		t.Fatalf("status after the rotation: %+v (was %s)", p, oldID)
	}
}

// A failed peer.key write rolls the token client back: it was prepared with the new key but never
// switched to it, so the endpoint still in use is not withdrawn (review R-1); the stack keeps
// running with the old key.
func TestNodeRotatePeerKeyWriteFailureRollsBack(t *testing.T) {
	l := testHome(t, "default")
	first := &rotStack{stubPeerStack: stubPeerStack{started: make(chan struct{})}}
	tok := newRotTokens(l.PeerKeyPath())
	restarted := false
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: first,
		NewPeer: func() nodesvc.PeerStack { restarted = true; return &rotStack{} },
		PeerStarted: func(context.Context, string, ed25519.PrivateKey, nodesvc.HubPool, bool) nodesvc.PeerTokens {
			return tok
		},
	})
	<-first.started
	before, _ := os.ReadFile(l.PeerKeyPath())
	oldID := tn.Status().Peer.Endpoint
	defer func(w func(string, []byte) error) { writePeerKey = w }(writePeerKey)
	writePeerKey = func(string, []byte) error { return errors.New("disk full") }
	if _, err := tn.rotatePeerKey(); !errors.Is(err, errRotateKeyWrite) {
		t.Fatalf("rotate with a failing write: %v", err)
	}
	prepared := <-tok.prepared
	select {
	case k := <-tok.rolled:
		if !k.Equal(prepared) {
			t.Fatal("rolled back another key")
		}
	default:
		t.Fatal("the token client was not rolled back")
	}
	select {
	case <-tok.rotated:
		t.Fatal("the token client switched to a key peer.key does not hold")
	default:
	}
	if after, _ := os.ReadFile(l.PeerKeyPath()); !bytes.Equal(before, after) {
		t.Fatal("peer.key changed")
	}
	if first.closed.Load() || restarted || tn.Status().Peer.Endpoint != oldID {
		t.Fatalf("the stack was restarted: closed %v, new stack %v", first.closed.Load(), restarted)
	}
}

// Without NewPeer, or with peer-to-peer off, the rotation is refused and nothing changes.
func TestNodeRotatePeerKeyRefused(t *testing.T) {
	l := testHome(t, "default")
	st := &stubPeerStack{started: make(chan struct{})}
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: st})
	<-st.started
	before, _ := os.ReadFile(l.PeerKeyPath())
	if _, err := tn.rotatePeerKey(); !errors.Is(err, ErrNoPeerRestart) {
		t.Fatalf("without NewPeer: %v", err)
	}
	if after, _ := os.ReadFile(l.PeerKeyPath()); !bytes.Equal(before, after) {
		t.Fatal("peer.key changed by a refused rotation")
	}
}

// With peer.enabled false the token client starts in withdraw-only mode (review L-2).
func TestPeerDisabledStartsWithdrawOnly(t *testing.T) {
	l := testHome(t, "default")
	if err := os.MkdirAll(l.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.ConfigPath(), []byte(`{"peer":{"enabled":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := make(chan bool, 1)
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: &stubPeerStack{started: make(chan struct{})},
		PeerStarted: func(_ context.Context, _ string, _ ed25519.PrivateKey, _ nodesvc.HubPool, enabled bool) nodesvc.PeerTokens {
			got <- enabled
			return stubTokens{}
		}})
	select {
	case enabled := <-got:
		if enabled {
			t.Fatal("the token client was started as enabled with peer.enabled false")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no withdraw-only token client with peer.enabled false")
	}
	if s := tn.Status().Peer.State; s != "off" {
		t.Fatalf("peer state %q", s)
	}
}

// locStack is a running stack whose locator a test changes.
type locStack struct {
	stubPeerStack
	mu  sync.Mutex
	loc nodesvc.Locator
}

func (s *locStack) Local() (nodesvc.Locator, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loc, true
}

// watcher is an attached identity that records PeerCredChanged.
type watcher struct {
	changed chan bool
}

func (w *watcher) AID() string                        { return "bafyreiwatcher" }
func (w *watcher) PeerAdmitted() []nodesvc.EndpointID { return nil }
func (w *watcher) PeerReceive(context.Context, nodesvc.EndpointID, []byte) ([]byte, error) {
	return nil, nil
}
func (w *watcher) PeerCredChanged(rotated bool) { w.changed <- rotated }

// The locator watch tells the attached identities once for the first locator and then when the
// relay or the direct addresses change.
func TestLocatorWatchNotifies(t *testing.T) {
	old := locatorEvery
	locatorEvery = 20 * time.Millisecond
	defer func() { locatorEvery = old }()
	l := testHome(t, "default")
	st := &locStack{stubPeerStack: stubPeerStack{started: make(chan struct{})}, loc: nodesvc.Locator{Profile: 1, Relay: "https://a.test/"}}
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: st})
	<-st.started
	w := &watcher{changed: make(chan bool, 8)}
	tn.adm.attach("watch", w, context.Background())
	next := func(what string) bool {
		t.Helper()
		select {
		case r := <-w.changed:
			return r
		case <-time.After(5 * time.Second):
			t.Fatalf("no notice for %s", what)
		}
		return false
	}
	// The first locator may have been seen before the watcher attached; a change is always seen.
	st.mu.Lock()
	st.loc.Relay = "https://b.test/"
	st.mu.Unlock()
	if rotated := next("a relay change"); rotated {
		t.Fatal("a relay change reported as a rotation")
	}
	for len(w.changed) > 0 {
		<-w.changed
	}
	time.Sleep(100 * time.Millisecond)
	if len(w.changed) != 0 {
		t.Fatal("notified without a change")
	}
}

// relayPool is a hub pool whose relays a test changes.
type relayPool struct {
	nodesvc.UnavailableHubPool
	mu     sync.Mutex
	relays []nodesvc.Relay
}

func (p *relayPool) Relays() []nodesvc.Relay {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]nodesvc.Relay(nil), p.relays...)
}

// relayStack records the relay maps it is given.
type relayStack struct {
	stubPeerStack
	set chan string
}

func (s *relayStack) SetRelays(rs []nodesvc.Relay, home string) { s.set <- home }

// The peer stack follows the pool's relays: a change the pool did not announce (an identity
// attached, a standby chosen) reaches it at the locator watch's next tick, once; an unchanged list
// is not given again.
func TestPeerStackFollowsThePoolsRelays(t *testing.T) {
	old := locatorEvery
	locatorEvery = 20 * time.Millisecond
	defer func() { locatorEvery = old }()
	l := testHome(t, "default")
	pool := &relayPool{relays: []nodesvc.Relay{{URL: "https://a.test/", Home: true}}}
	st := &relayStack{stubPeerStack: stubPeerStack{started: make(chan struct{})}, set: make(chan string, 8)}
	startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: st, Hubs: pool})
	<-st.started
	time.Sleep(100 * time.Millisecond)
	if len(st.set) != 0 {
		t.Fatalf("relays given again unchanged (%d times)", len(st.set))
	}
	pool.mu.Lock()
	pool.relays = []nodesvc.Relay{{URL: "https://b.test/", Home: true}, {URL: "https://a.test/"}}
	pool.mu.Unlock()
	select {
	case home := <-st.set:
		if home != "https://b.test/" {
			t.Fatalf("home relay %q", home)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the new relays never reached the peer stack")
	}
	time.Sleep(100 * time.Millisecond)
	if len(st.set) != 0 {
		t.Fatalf("the same relays given %d more times", len(st.set))
	}
}

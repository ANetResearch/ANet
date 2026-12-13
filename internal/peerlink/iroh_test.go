package peerlink

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/go-iroh/relayserver"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANetCore/peerwire"
)

// Test AIDs (valid CIDs from the Appendix A conventions).
const (
	aidA = "bafyreihnnooeomsi5widaw5oc2xiisivmuipzalyxxb7mybqwu4uj7ipay"
	aidB = "bafyreicg3paeuo2nt4n575adgnovtr2y7aizti7643fxhk6zbmiaaa7q7y"
	aidC = "bafyreid2jrb5uddzp3kn4drg3xhthqrfuy3wirbvjlhnpdj5rq4jzm4x7y"
)

// testRelay is an in-process go-iroh relay server over plain HTTP.
func testRelay(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(relayserver.New())
	t.Cleanup(ts.Close)
	return ts.URL + "/"
}

// testNode is one stack with an admission table and an inbound recorder.
type testNode struct {
	t     *testing.T
	s     *Stack
	key   ed25519.PrivateKey
	id    EndpointID
	mu    sync.Mutex
	conn  map[EndpointID]bool
	pairs map[pairKey]bool
	hosts map[string]bool
	got   atomic.Int64
	// answer is what Inbound returns; nil answers ack with an 80-byte dack of 0xd0.
	answer func(from EndpointID, to string, env []byte) ([]byte, error)
	spool  string
}

func newTestNode(t *testing.T, relayURL string, opts ...Option) *testNode {
	t.Helper()
	return newTestNodeCfg(t, relayURL, nil, opts...)
}

// newTestNodeCfg is newTestNode with mod applied to the configuration before Start.
func newTestNodeCfg(t *testing.T, relayURL string, mod func(*nodesvc.PeerConfig), opts ...Option) *testNode {
	t.Helper()
	_, k, _ := ed25519.GenerateKey(rand.Reader)
	n := &testNode{t: t, key: k, conn: map[EndpointID]bool{}, pairs: map[pairKey]bool{}, hosts: map[string]bool{},
		spool: t.TempDir()}
	copy(n.id[:], k.Public().(ed25519.PublicKey))
	n.s = New(append([]Option{withLoopback()}, opts...)...)
	var relays []nodesvc.Relay
	if relayURL != "" {
		relays = []nodesvc.Relay{{URL: relayURL, Home: true}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := nodesvc.PeerConfig{
		Key: k, Relays: relays, HomeRelay: relayURL,
		AdmittedConn: func(from EndpointID) bool {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.conn[from]
		},
		AdmittedPair: func(from EndpointID, to string) bool {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.hosts[to] && n.pairs[pairKey{from, to}]
		},
		Inbound: func(ctx context.Context, from EndpointID, to string, env []byte) ([]byte, error) {
			n.got.Add(1)
			if n.answer != nil {
				return n.answer(from, to, env)
			}
			return bytes.Repeat([]byte{0xd0}, 80), nil
		},
		SpoolDir: func(string) string { return n.spool },
	}
	if mod != nil {
		mod(&cfg)
	}
	err := n.s.Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.s.Close() })
	return n
}

// admit makes `to` hosted here and admits from for it (and for connections).
func (n *testNode) admit(from EndpointID, to string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.conn[from] = true
	n.hosts[to] = true
	n.pairs[pairKey{from, to}] = true
}

func (n *testNode) host(to string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hosts[to] = true
}

// waitLocal waits until the stack's locator names the relay.
func (n *testNode) waitLocal(relayURL string) Locator {
	n.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if l, ok := n.s.Local(); ok && (relayURL == "" || l.Relay == relayURL) {
			return l
		}
		time.Sleep(20 * time.Millisecond)
	}
	n.t.Fatalf("no locator with relay %q", relayURL)
	return Locator{}
}

func TestIrohDeliverOverRelay(t *testing.T) {
	relayURL := testRelay(t)
	a := newTestNode(t, relayURL)
	b := newTestNode(t, relayURL)
	b.admit(a.id, aidB)
	lb := b.waitLocal(relayURL)
	a.waitLocal(relayURL)
	loc := Locator{Profile: 1, ID: lb.ID, Relay: lb.Relay}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	env := bytes.Repeat([]byte{7}, 1234)
	dack, handed, err := a.s.Deliver(ctx, loc, aidB, env)
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if !handed || !bytes.Equal(dack, bytes.Repeat([]byte{0xd0}, 80)) {
		t.Fatalf("handed %v dack %x", handed, dack)
	}
	if open, _ := a.s.Connected(b.id); !open {
		t.Fatal("no connection after a delivery")
	}
	// A second delivery reuses the connection.
	if _, _, err := a.s.Deliver(ctx, loc, aidB, env); err != nil {
		t.Fatal(err)
	}
	if got := a.s.Stats().Counters[CtrDial]; got != 1 {
		t.Fatalf("%d dials for two deliveries", got)
	}
	if b.got.Load() != 2 {
		t.Fatalf("%d deliveries arrived", b.got.Load())
	}
}

// A connection dialled to a direct address sends there from its first packet, without the move
// from the relay that DirectRoute reports: both sides count it as direct, its bytes as direct
// bytes, and an envelope above peer.relay_max_envelope goes over it.
func TestIrohDirectDialIsDirect(t *testing.T) {
	a := newTestNode(t, "")
	b := newTestNode(t, "")
	b.admit(a.id, aidB)
	lb := b.waitLocal("")
	if len(lb.Direct) == 0 {
		t.Fatal("no direct address on loopback")
	}
	loc := Locator{Profile: 1, ID: lb.ID, Direct: lb.Direct}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("first")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "both sides on a direct path", func() bool {
		_, ka := a.s.Connected(b.id)
		_, kb := b.s.Connected(a.id)
		return ka == nodesvc.PathDirect && kb == nodesvc.PathDirect
	})
	big := bytes.Repeat([]byte{7}, DefaultRelayMaxEnvelope+1)
	if _, _, err := a.s.Deliver(ctx, loc, aidB, big); err != nil {
		t.Fatalf("an envelope above the relayed limit on a direct connection: %v", err)
	}
	if st := a.s.Stats(); st.DirectTx < uint64(len(big)) || st.RelayTx != 0 {
		t.Fatalf("bytes counted direct %d relay %d", st.DirectTx, st.RelayTx)
	}
}

// unknown_to is answered alike for an identity that is not hosted and for one that does not admit
// the sender, and the body is never handed to the pipeline (SR-3).
func TestIrohUnknownToIdentical(t *testing.T) {
	relayURL := testRelay(t)
	a := newTestNode(t, relayURL)
	b := newTestNode(t, relayURL)
	b.admit(a.id, aidB) // a is admitted for aidB only
	b.host(aidC)        // aidC is hosted and does not admit a
	lb := b.waitLocal(relayURL)
	loc := Locator{Profile: 1, ID: lb.ID, Relay: lb.Relay}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, to := range []string{aidC, aidA} { // hosted without admission; not hosted
		_, handed, err := a.s.Deliver(ctx, loc, to, []byte("x"))
		code, ok := AnswerCode(err)
		if !ok || code != peerwire.CodeUnknownTo || !handed {
			t.Fatalf("to %s: code %d ok %v handed %v err %v", to, code, ok, handed, err)
		}
		var ae *AnswerError
		if errors.As(err, &ae) && ae.Reason != "" {
			t.Fatalf("unknown_to carries a reason %q", ae.Reason)
		}
	}
	if b.got.Load() != 0 {
		t.Fatal("a refused envelope reached the pipeline")
	}
}

// A connection from an endpoint no identity admits is closed after the handshake (4.1.4 point 3),
// and relay datagrams from it are dropped before QUIC (F3).
func TestIrohStrangerRefused(t *testing.T) {
	relayURL := testRelay(t)
	a := newTestNode(t, relayURL)
	b := newTestNode(t, relayURL)
	b.host(aidB) // nobody admitted
	lb := b.waitLocal(relayURL)
	loc := Locator{Profile: 1, ID: lb.ID, Relay: lb.Relay}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, handed, err := a.s.Deliver(ctx, loc, aidB, []byte("x"))
	if err == nil {
		t.Fatal("a stranger delivered")
	}
	if handed {
		t.Fatalf("handed true for a refused stranger: %v", err)
	}
	if b.got.Load() != 0 {
		t.Fatal("a stranger's envelope reached the pipeline")
	}
	st := b.s.Stats().Counters
	if st[CtrRelayDropped] == 0 && st[CtrConnRefused] == 0 {
		t.Fatalf("no refusal counted: %v", st)
	}
}

// On a direct path the relay's admission check (F3) does not apply: a stranger that knows the
// endpoint ID completes the TLS handshake, and the connection is closed by the admission hook
// before any stream (4.1.4, RT-SSRC-1).
func TestIrohStrangerRefusedDirect(t *testing.T) {
	a := newTestNode(t, "")
	b := newTestNode(t, "")
	b.host(aidB) // nobody admitted
	lb := b.waitLocal("")
	if len(lb.Direct) == 0 {
		t.Fatal("no direct address on loopback")
	}
	loc := Locator{Profile: 1, ID: lb.ID, Direct: lb.Direct}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// The dialer's TLS handshake completes before the responder's hook closes the connection, so
	// the dialer may already have written the header: handed is then true (bytes may have left),
	// which the outbox treats as an attempt without a dack. Nothing reaches the pipeline.
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("x")); err == nil {
		t.Fatal("a stranger delivered over a direct path")
	}
	if b.got.Load() != 0 {
		t.Fatal("a stranger's envelope reached the pipeline")
	}
	if b.s.Stats().Counters[CtrConnRefused] == 0 {
		t.Fatalf("the connection was not refused after the handshake: %v", b.s.Stats().Counters)
	}
}

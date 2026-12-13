package peerlink

// limits_test.go: security review H-1 and L-1. One admitted endpoint holds at most
// MaxConnsPerEndpoint connections and StreamsPerEndpoint streams over all of them, and the
// contacts of one identity cannot hold every node-wide slot or byte.

import (
	"context"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/peerwire"
	"github.com/tmc/go-iroh/key"
	"github.com/tmc/go-iroh/netaddr"
)

// openHalfHeader opens a stream on the bench from `from` that sends half a frame length and
// waits; close ends it.
func (b *wireBench) openHalfHeader(from EndpointID) (stop func()) {
	a, s := newMemStreamPair()
	done := make(chan struct{})
	go func() { defer close(done); b.r.serveStream(s, from) }()
	_, _ = a.Write([]byte{0x00})
	return func() {
		_ = a.CloseWrite()
		a.CancelRead(0)
		<-done
	}
}

// The endpoint's slots are shared by all its connections and taken before the header; another
// endpoint, of another identity, is still served.
func TestResponderEndpointSlots(t *testing.T) {
	b := newWireBench(t)
	attacker := EndpointID{7}
	var closers []func()
	for range StreamsPerEndpoint {
		closers = append(closers, b.openHalfHeader(attacker))
	}
	waitFor(t, 5*time.Second, "the endpoint's slots", func() bool {
		b.lim.mu.Lock()
		defer b.lim.mu.Unlock()
		return b.lim.epSlots[attacker] == StreamsPerEndpoint
	})
	_, _, err := b.deliver(attacker, aidB, []byte("x"))
	if code, ok := AnswerCode(err); !ok || code != peerwire.CodeBusy {
		t.Fatalf("a 17th stream of one endpoint: %v", err)
	}
	if _, _, err := b.deliver(EndpointID{8}, aidC, []byte("x")); err != nil {
		t.Fatalf("another endpoint was not served: %v", err)
	}
	b.lim.mu.Lock()
	node := b.lim.nodeSlots
	b.lim.mu.Unlock()
	if node != 0 {
		t.Fatalf("%d node slots held by streams before their header", node)
	}
	for _, c := range closers {
		c()
	}
	b.lim.mu.Lock()
	left := len(b.lim.epSlots)
	b.lim.mu.Unlock()
	if left != 0 {
		t.Fatalf("endpoint slots left: %d", left)
	}
}

// The node's slots and bytes are charged after admission, inside the identity's share: the
// contacts of one identity at its limits leave room for another identity's contacts.
func TestLimitsIdentityShare(t *testing.T) {
	l := newLimits()
	now := time.Unix(1767225600, 0)
	var rel []func()
	for i := range StreamsPerIdentity {
		r, ok := l.admitted(EndpointID{byte(i)}, aidB, 1, now)
		if !ok {
			t.Fatalf("slot %d refused", i)
		}
		rel = append(rel, r)
	}
	if _, ok := l.admitted(EndpointID{200}, aidB, 1, now); ok {
		t.Fatal("past the identity's slots")
	}
	if _, ok := l.admitted(EndpointID{201}, aidC, 1, now); !ok {
		t.Fatal("another identity was refused while one identity holds its share")
	}
	for _, r := range rel {
		r()
	}
	// Bytes: the identity's share is below the node's budget.
	big := uint64(BytesPerEndpoint)
	r1, ok1 := l.admitted(EndpointID{1}, aidB, big, now)
	r2, ok2 := l.admitted(EndpointID{2}, aidB, big, now)
	if !ok1 || !ok2 {
		t.Fatal("two endpoints within the identity's bytes refused")
	}
	if _, ok := l.admitted(EndpointID{3}, aidB, 1, now); ok {
		t.Fatal("past the identity's bytes")
	}
	if _, ok := l.admitted(EndpointID{4}, aidC, big, now); !ok {
		t.Fatal("another identity refused while one identity holds its bytes")
	}
	r1()
	r2()
}

// One admitted endpoint that opens connection after connection keeps at most
// MaxConnsPerEndpoint: an idle older one is closed, and with every one carrying a stream the new
// one is refused (peer-conn-limit).
func TestIrohConnectionsPerEndpointBounded(t *testing.T) {
	a := newTestNode(t, "")
	b := newTestNode(t, "")
	b.admit(a.id, aidB)
	lb := b.waitLocal("")
	if len(lb.Direct) == 0 {
		t.Fatal("no direct address on loopback")
	}
	addr := netaddr.NewEndpointAddr(key.UncheckedEndpointID(lb.ID)).WithIP(lb.Direct[0])
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conns := func() int {
		b.s.mu.Lock()
		defer b.s.mu.Unlock()
		n := 0
		for pc := range b.s.conns {
			if pc.id == a.id {
				n++
			}
		}
		return n
	}
	// Idle connections: each new one past the bound closes the oldest.
	for range 4 {
		c, err := a.s.connect(ctx, a.s.endpoint(), addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseWithError(0, "")
	}
	waitFor(t, 5*time.Second, "four accepted connections", func() bool { return b.s.Stats().Counters[CtrAccept] >= 4 })
	if n := conns(); n > MaxConnsPerEndpoint {
		t.Fatalf("%d connections of one endpoint", n)
	}
	// Busy connections: two that each carry a stream with half a header; a third is refused.
	busy := 0
	for range 3 {
		c, err := a.s.connect(ctx, a.s.endpoint(), addr)
		if err != nil {
			continue
		}
		defer c.CloseWithError(0, "")
		st, err := c.OpenStreamSync(ctx)
		if err != nil {
			continue
		}
		_, _ = st.Write([]byte{0x00})
		busy++
		time.Sleep(100 * time.Millisecond)
	}
	waitFor(t, 5*time.Second, "peer-conn-limit", func() bool { return b.s.Stats().Counters[CtrConnLimit] > 0 })
	if n := conns(); n > MaxConnsPerEndpoint {
		t.Fatalf("%d connections of one endpoint", n)
	}
	if b.got.Load() != 0 {
		t.Fatal("the pipeline was reached")
	}
}

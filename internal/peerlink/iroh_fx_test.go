package peerlink

// iroh_fx_test.go: the go-iroh fork patches ANet configures (4.1.1, 4.1.3), observed through the
// stack: F6 (no 0-RTT, no session resumption), F7 (SNI knock bound to the key share, PQ-only key
// exchange), F10 (relay path retired after a stable direct path) and IdleClose.

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// waitFor polls cond for up to d.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// conn returns the stack's best connection to id, nil for none.
func (s *Stack) testConn(id EndpointID) *peerConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.best[id]
}

// F6: a connection that follows an earlier one to the same endpoint is a full handshake; neither
// carries 0-RTT data. F7: the key exchange is the post-quantum hybrid group only.
func TestIrohF6NoZeroRTTAndPQOnly(t *testing.T) {
	relayURL := testRelay(t)
	a := newTestNode(t, relayURL)
	b := newTestNode(t, relayURL)
	b.admit(a.id, aidB)
	lb := b.waitLocal(relayURL)
	a.waitLocal(relayURL)
	loc := Locator{Profile: 1, ID: lb.ID, Relay: lb.Relay}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("one")); err != nil {
		t.Fatal(err)
	}
	first := a.s.testConn(b.id)
	if first == nil {
		t.Fatal("no connection")
	}
	if first.c.Used0RTT() {
		t.Fatal("the first connection used 0-RTT")
	}
	if g := first.c.KeyExchangeGroup(); g != tls.X25519MLKEM768.String() {
		t.Fatalf("key exchange group %q, want the PQ hybrid only (F7)", g)
	}
	// Close it and deliver again: the new connection must not resume with early data (F6).
	a.s.closeConn(first, CodeIdle, "test")
	waitFor(t, 5*time.Second, "the closed connection to be forgotten", func() bool { return a.s.testConn(b.id) != first })
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("two")); err != nil {
		t.Fatal(err)
	}
	second := a.s.testConn(b.id)
	if second == nil || second == first {
		t.Fatal("no new connection")
	}
	if second.c.Used0RTT() {
		t.Fatal("a second connection used 0-RTT (F6)")
	}
	if b.got.Load() != 2 {
		t.Fatalf("pipeline got %d", b.got.Load())
	}
}

// F7: a QUIC Initial without the knock (a stock QUIC client that knows the endpoint's address) is
// refused before the server flight, and counted peer-knock-refused.
func TestIrohF7KnocklessInitialRefused(t *testing.T) {
	b := newTestNode(t, "")
	lb := b.waitLocal("")
	if len(lb.Direct) == 0 {
		t.Fatal("no direct address on loopback")
	}
	addr := lb.Direct[0]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	tr := &quic.Transport{Conn: udp}
	defer tr.Close()
	ra := net.UDPAddrFromAddrPort(addr)
	c, err := tr.Dial(ctx, ra, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{ALPN}, ServerName: "anet"},
		&quic.Config{HandshakeIdleTimeout: 2 * time.Second})
	if err == nil {
		_ = c.CloseWithError(0, "")
		t.Fatal("a knock-less client completed a handshake")
	}
	waitFor(t, 5*time.Second, "peer-knock-refused", func() bool { return b.s.Stats().Counters[CtrKnockRefused] > 0 })
	if b.got.Load() != 0 {
		t.Fatal("the pipeline was reached")
	}
}

// F10: once a direct path has been selected for RetireRelay, the relay path of the connection is
// abandoned (peer-relay-retired); deliveries continue on the direct path.
func TestIrohF10RelayPathRetired(t *testing.T) {
	relayURL := testRelay(t)
	short := func(c *nodesvc.PeerConfig) { c.RetireRelay = time.Second }
	a := newTestNodeCfg(t, relayURL, short)
	b := newTestNodeCfg(t, relayURL, short)
	b.admit(a.id, aidB)
	lb := b.waitLocal(relayURL)
	a.waitLocal(relayURL)
	if len(lb.Direct) == 0 {
		t.Fatal("no direct address on loopback")
	}
	loc := Locator{Profile: 1, ID: lb.ID, Relay: lb.Relay, Direct: lb.Direct}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("x")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, "a direct path", func() bool {
		_, kind := a.s.Connected(b.id)
		return kind == nodesvc.PathDirect
	})
	waitFor(t, 15*time.Second, "the relay path to be retired", func() bool {
		pc := a.s.testConn(b.id)
		return pc != nil && pc.c.RelayPathRetired()
	})
	waitFor(t, 5*time.Second, "peer-relay-retired", func() bool {
		return a.s.Stats().Counters[CtrRelayRetired]+b.s.Stats().Counters[CtrRelayRetired] > 0
	})
	if _, _, err := a.s.Deliver(ctx, loc, aidB, bytes.Repeat([]byte{1}, 4096)); err != nil {
		t.Fatalf("delivery after the relay path was retired: %v", err)
	}
}

// IdleClose: a connection with no stream for IdleClose is closed (peer-idle-closed); the next
// delivery dials again.
func TestIrohIdleClose(t *testing.T) {
	relayURL := testRelay(t)
	idle := func(c *nodesvc.PeerConfig) { c.IdleClose = 1500 * time.Millisecond }
	a := newTestNodeCfg(t, relayURL, idle)
	b := newTestNodeCfg(t, relayURL, idle)
	b.admit(a.id, aidB)
	lb := b.waitLocal(relayURL)
	a.waitLocal(relayURL)
	loc := Locator{Profile: 1, ID: lb.ID, Relay: lb.Relay}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("x")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the idle connection to close", func() bool {
		open, _ := a.s.Connected(b.id)
		return !open
	})
	if a.s.Stats().Counters[CtrIdleClosed]+b.s.Stats().Counters[CtrIdleClosed] == 0 {
		t.Fatal("peer-idle-closed not counted")
	}
	if _, _, err := a.s.Deliver(ctx, loc, aidB, []byte("y")); err != nil {
		t.Fatalf("delivery after the idle close: %v", err)
	}
	if got := a.s.Stats().Counters[CtrDial]; got != 2 {
		t.Fatalf("%d dials, want 2 (one after the idle close)", got)
	}
}

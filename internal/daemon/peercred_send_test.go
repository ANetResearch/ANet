package daemon

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/seal"
)

// setGate puts peer into gate state st on d.
func setGate(t *testing.T, d *Daemon, peer string, st int, now uint64) {
	t.Helper()
	if _, err := d.peerDB().Exec(`INSERT INTO gate(peer, state, since, dacked) VALUES(?, ?, ?, 0)
	   ON CONFLICT(peer) DO UPDATE SET state = excluded.state`, peer, st, now); err != nil {
		t.Fatal(err)
	}
}

// 4.2.3, SR-18, N-14: after a rotation of the peer key, anet.peercred/1 goes at once to every peer in
// gate state yes that holds an unexpired PeerCred from this identity; the holder then uses the new
// endpoint. A peer in another gate state gets nothing; a second pass finds nobody left.
func TestPeerCredMsgOnRotation(t *testing.T) {
	_, req, prov := registeredPair(t)
	ctx := context.Background()
	st := withStack(prov, endpointOf(1), relayTest)
	allowPeers(t, prov, req.AID(), aidOther)
	allowPeers(t, req, prov.AID())
	now := prov.nowMS()
	setGate(t, prov, req.AID(), gateYes, now)
	g, _ := issueNow(t, prov, req.AID(), decContactPeer(now), now)
	receiveGrant(t, req, prov, g, now)
	tp := transportPart{req}
	if loc, ok := tp.PeerCred(prov.AID()); !ok || loc.ID != endpointOf(1) {
		t.Fatalf("before the rotation: %v %v", loc.ID, ok)
	}
	// A listed peer in gate state unknown that also holds a PeerCred: not a target.
	setGate(t, prov, aidOther, gateUnknown, now)
	pc := &seal.PeerCred{V: 1, ID: idBytes(endpointOf(1)), Relay: relayTest, Exp: now + peerCredLifeMS}
	b, _ := pc.Marshal()
	if _, err := prov.peerDB().Exec(`INSERT INTO issued(peer, cred, at) VALUES(?, ?, ?)`, aidOther, b, now); err != nil {
		t.Fatal(err)
	}
	if got := prov.peerCredTargets(now); len(got) != 0 {
		t.Fatalf("targets before any change: %v", got)
	}

	st.loc.ID = endpointOf(2) // the rotation
	if got := prov.peerCredTargets(prov.nowMS()); len(got) != 1 || got[0] != req.AID() {
		t.Fatalf("targets after the rotation: %v", got)
	}
	prov.broadcastPeerCred(ctx, true)
	if n := counter(prov, cntPeerCredMsgSent); n != 1 {
		t.Fatalf("anet.peercred/1 sent %d times (failed %d)", n, counter(prov, cntPeerCredMsgFailed))
	}
	if err := req.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if loc, ok := tp.PeerCred(prov.AID()); !ok || loc.ID != endpointOf(2) {
		t.Fatalf("after anet.peercred/1 the holder has %v %v, want the new endpoint", loc.ID, ok)
	}
	if got := prov.peerCredTargets(prov.nowMS()); len(got) != 0 {
		t.Fatalf("targets after the send: %v", got)
	}
	// A change of the relay only (the same endpoint) makes the holder a target again.
	st.loc.Relay = "https://relay2.test/"
	if got := prov.peerCredTargets(prov.nowMS()); len(got) != 1 {
		t.Fatalf("targets after a relay change: %v", got)
	}
}

// Changes of the relay or the direct addresses send at most once per window; a rotation sends at
// once; a change inside the window is coalesced into one send at its end.
func TestPeerCredChangeCoalesced(t *testing.T) {
	_, _, prov := registeredPair(t)
	withStack(prov, endpointOf(1), relayTest)
	old := peerCredChangeEvery
	peerCredChangeEvery = time.Hour
	defer func() { peerCredChangeEvery = old }()
	s := &prov.peer.send
	prov.peerCredChanged(false)
	s.mu.Lock()
	first, waiting := s.last, s.waiting
	s.mu.Unlock()
	if first.IsZero() || waiting {
		t.Fatalf("the first change did not send at once: %v %v", first, waiting)
	}
	prov.peerCredChanged(false)
	prov.peerCredChanged(false)
	s.mu.Lock()
	again, waiting := s.last, s.waiting
	s.mu.Unlock()
	if !again.Equal(first) || !waiting {
		t.Fatalf("a change inside the window was not coalesced: %v %v", again, waiting)
	}
	prov.peerCredChanged(true)
	s.mu.Lock()
	rot := s.last
	s.mu.Unlock()
	if !rot.After(first) {
		t.Fatal("a rotation waited for the window")
	}
}

// Review R-2: without a rotation anet.peercred/1 goes only to a holder that could no longer reach
// the node with its PeerCred (another relay, or no relay and other direct addresses), at most once
// per peerCredHolderEvery to each holder; a change of the direct addresses alone, with a relay,
// sends nothing; a rotation sends regardless of the holder limit.
func TestPeerCredChangeSendsOnlyForReachability(t *testing.T) {
	_, req, prov := registeredPair(t)
	ctx := context.Background()
	st := withStack(prov, endpointOf(1), relayTest, "8.8.8.8:4000")
	allowPeers(t, prov, req.AID())
	allowPeers(t, req, prov.AID())
	now := prov.nowMS()
	setGate(t, prov, req.AID(), gateYes, now)
	g, _ := issueNow(t, prov, req.AID(), decContactPeer(now), now)
	receiveGrant(t, req, prov, g, now)
	tp := transportPart{req}
	sent := func() uint64 { return counter(prov, cntPeerCredMsgSent) }

	st.loc.Direct = []netip.AddrPort{netip.MustParseAddrPort("9.9.9.9:4000")} // direct only, with a relay
	if got := prov.peerCredTargets(prov.nowMS()); len(got) != 0 {
		t.Fatalf("a change of the direct addresses alone makes targets: %v", got)
	}
	st.loc.Relay = "https://relay2.test/"
	prov.broadcastPeerCred(ctx, false)
	if sent() != 1 {
		t.Fatalf("a relay change sent %d", sent())
	}
	if err := req.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if loc, ok := tp.PeerCred(prov.AID()); !ok || loc.Relay != "https://relay2.test/" {
		t.Fatalf("the holder has %q %v", loc.Relay, ok)
	}
	st.loc.Relay = "https://relay3.test/" // within the holder's limit: nothing
	if got := prov.peerCredTargets(prov.nowMS()); len(got) != 1 {
		t.Fatalf("targets after another relay change: %v", got)
	}
	prov.broadcastPeerCred(ctx, false)
	if sent() != 1 {
		t.Fatal("a holder got a second change send within peerCredHolderEvery")
	}
	s := &prov.peer.send
	s.mu.Lock()
	s.sentTo[req.AID()] = time.Now().Add(-peerCredHolderEvery)
	s.mu.Unlock()
	prov.broadcastPeerCred(ctx, false)
	if sent() != 2 {
		t.Fatal("no send once the holder's limit passed")
	}
	st.loc.ID = endpointOf(2) // a rotation: at once, whatever the limit
	prov.broadcastPeerCred(ctx, true)
	if sent() != 3 {
		t.Fatal("a rotation was held back by the holder limit")
	}
	if err := req.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Without a relay the direct addresses are the only path: their change counts.
	direct := func(a string) [][]byte {
		b, err := seal.EncodeDirect(netip.MustParseAddrPort(a))
		if err != nil {
			t.Fatal(err)
		}
		return [][]byte{b}
	}
	old := &seal.PeerCred{ID: idBytes(endpointOf(2)), Direct: direct("9.9.9.9:4000")}
	fresh := &seal.PeerCred{ID: idBytes(endpointOf(2)), Direct: direct("9.9.9.9:4001")}
	if credReaches(old, fresh) {
		t.Fatal("without a relay, other direct addresses still count as reaching")
	}
	old.Relay, fresh.Relay = relayTest, relayTest
	if !credReaches(old, fresh) {
		t.Fatal("with the same relay, other direct addresses count as not reaching")
	}
}

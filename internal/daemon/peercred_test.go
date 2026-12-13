package daemon

// peercred_test.go: credential v2 in the daemon (connectivity v2 4.2.3, 4.2.4, 4.4.1): the
// learned-capability gate with the rev 3 rules, key 7 only in rule-5 contact grants, the newest
// PeerCred rule, the admitted endpoints, Reachable's own-PeerCred condition and anet.peercred/1.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// stubStack is a running peer stack whose Local is fixed.
type stubStack struct {
	loc nodesvc.Locator
	ok  bool
}

func (s *stubStack) Start(context.Context, nodesvc.PeerConfig) error { return nil }
func (s *stubStack) Local() (nodesvc.Locator, bool)                  { return s.loc, s.ok }
func (s *stubStack) Deliver(context.Context, nodesvc.Locator, string, []byte) ([]byte, bool, error) {
	return nil, false, nodesvc.ErrTemporary
}
func (s *stubStack) Connected(nodesvc.EndpointID) (bool, nodesvc.PathKind) { return false, 0 }
func (s *stubStack) SetRelays([]nodesvc.Relay, string)                     {}
func (s *stubStack) Admission()                                            {}
func (s *stubStack) Stats() nodesvc.PeerStats                              { return nodesvc.PeerStats{} }
func (s *stubStack) Close() error                                          { return nil }

// stubHost is the node as one identity sees it.
type stubHost struct {
	stack    nodesvc.PeerStack
	attached nodesvc.PeerIdentity
	changes  atomic.Int64
}

func (h *stubHost) Name() string                                { return "default" }
func (h *stubHost) Hubs() nodesvc.HubPool                       { return nil }
func (h *stubHost) Peer() nodesvc.PeerStack                     { return h.stack }
func (h *stubHost) AttachPeer(p nodesvc.PeerIdentity)           { h.attached = p }
func (h *stubHost) DetachPeer()                                 { h.attached = nil }
func (h *stubHost) PeerAdmissionChanged()                       { h.changes.Add(1) }
func (h *stubHost) Summary(context.Context) nodesvc.NodeSummary { return nodesvc.NodeSummary{} }

// endpointOf is a valid endpoint ID (an Ed25519 public key) numbered b.
func endpointOf(b byte) nodesvc.EndpointID {
	var id nodesvc.EndpointID
	copy(id[:], ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, ed25519.SeedSize)).Public().(ed25519.PublicKey))
	return id
}

func idBytes(id nodesvc.EndpointID) []byte { return bytes.Clone(id[:]) }

// aidOther is an AID no test daemon has.
const aidOther = "bafyreid2jrb5uddzp3kn4drg3xhthqrfuy3wirbvjlhnpdj5rq4jzm4x7y"

// withStack gives d a running peer stack whose locator is endpoint id at relay.
func withStack(d *Daemon, id nodesvc.EndpointID, relay string, direct ...string) *stubStack {
	st := &stubStack{ok: true, loc: nodesvc.Locator{Profile: 1, ID: id, Relay: relay}}
	for _, a := range direct {
		st.loc.Direct = append(st.loc.Direct, netip.MustParseAddrPort(a))
	}
	d.host = &stubHost{stack: st}
	return st
}

// grantTo plans the grant of dec from d to `to` at now and returns the grant as the recipient
// reads it and the plan.
func grantTo(t *testing.T, d *Daemon, to string, dec GrantDecision, now uint64) (*seal.Grant, *grantPlan) {
	t.Helper()
	p, err := d.planGrant(to, dec, now)
	if err != nil || p == nil {
		t.Fatalf("plan: %v %v", p, err)
	}
	if err := d.ix.Update(func(tx *interactions.Tx) error { return d.commitGrantTx(tx, p, now) }); err != nil {
		t.Fatal(err)
	}
	in := &seal.SealedInner{From: d.AID(), IX: dec.IX, Grant: p.Grant, TS: now}
	g, _, err := seal.CheckGrant(in, keySetOf(t, d), now)
	if err != nil {
		t.Fatalf("the recipient does not take the grant: %v", err)
	}
	return g, p
}

// confirm records that a version carrying plan p went to `to` and was confirmed by its dack.
func confirm(d *Daemon, to string, ack byte, p *grantPlan, now uint64, more ...*grantPlan) {
	vers := []interactions.OutboxVer{}
	for i, q := range append([]*grantPlan{p}, more...) {
		key := bytes.Repeat([]byte{ack + byte(i)}, 32)
		if q != nil {
			d.noteSentV2(key, to, q.v2, now)
		}
		vers = append(vers, interactions.OutboxVer{AckKey: key})
	}
	d.noteConfirmedV2(to, vers, seal.OutcomeProcessed, now)
}

const relayTest = "https://relay.test/"

// (rev 3) N-7: the probe is repeated until a message carrying it is dacked; then grants omit the
// keys until the verdict, which only a grant in a message later than the dack plus 5 minutes
// gives; no returns to unknown after 7 days; any grant with key 7 or 8 means yes for good.
func TestGateProbeVerdictReprobe(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := req.AID()
	t0 := prov.nowMS()
	g1, p1 := grantTo(t, prov, to, decStrangerPeer(t0), t0)
	if g1.Mbox == nil || len(*g1.Mbox) != 0 || g1.Peer != nil {
		t.Fatalf("unknown: the probe is key 8 (empty for a stranger grant), got %v %v", g1.Mbox, g1.Peer)
	}
	g2, p2 := grantTo(t, prov, to, decStrangerPeer(t0+1000), t0+1000)
	if g2.Mbox == nil {
		t.Fatal("the probe is repeated until dacked")
	}
	// A row whose versions did not all carry the probe confirms nothing.
	confirm(prov, to, 1, p1, t0+2000, nil)
	if g, _ := grantTo(t, prov, to, decStrangerPeer(t0+3000), t0+3000); g.Mbox == nil {
		t.Fatal("a row with a version without the probe counted as confirming it")
	}
	dacked := t0 + 4000
	confirm(prov, to, 3, p2, dacked)
	if g, _ := grantTo(t, prov, to, decStrangerPeer(dacked+1), dacked+1); g.Mbox != nil {
		t.Fatal("grants after the confirmed probe still carry key 8")
	}
	// A grant without the keys in a message sent before the dack plus 5 minutes is not judged.
	prov.noteGrantV2(to, false, dacked+gateSkewMS, dacked+1)
	if g := prov.gateOf(prov.peerDB(), to, dacked+2); g.state != gateUnknown {
		t.Fatalf("judged a message older than the dack plus 5 minutes: %d", g.state)
	}
	prov.noteGrantV2(to, false, dacked+gateSkewMS+1, dacked+2)
	if g := prov.gateOf(prov.peerDB(), to, dacked+3); g.state != gateNo {
		t.Fatalf("no verdict: %d", g.state)
	}
	if g, _ := grantTo(t, prov, to, decStrangerPeer(dacked+4), dacked+4); g.Mbox != nil {
		t.Fatal("grants in no carry key 8")
	}
	// 7 days later: a new probe cycle.
	later := dacked + 3 + gateReprobeMS
	if g, _ := grantTo(t, prov, to, decStrangerPeer(later), later); g.Mbox == nil {
		t.Fatal("no new probe 7 days after no")
	}
	// Any grant with key 8 moves the peer to yes, which never reverts.
	prov.noteGrantV2(to, true, later, later)
	prov.noteGrantV2(to, false, later+gateReprobeMS, later+1)
	if g := prov.gateOf(prov.peerDB(), to, later+2*gateReprobeMS); g.state != gateYes {
		t.Fatalf("yes reverted: %d", g.state)
	}
	if g, _ := grantTo(t, prov, to, decStrangerPeer(later+2), later+2); g.Mbox == nil {
		t.Fatal("grants to a yes peer carry key 8")
	}
}

// Both probes lost (no dack ever arrives): the probe keeps going out, so the pair recovers.
func TestGateBothProbesLost(t *testing.T) {
	_, req, prov := registeredPair(t)
	t0 := prov.nowMS()
	for i := range uint64(5) {
		if g, _ := grantTo(t, prov, req.AID(), decStrangerPeer(t0+i*3600_000), t0+i*3600_000); g.Mbox == nil {
			t.Fatalf("probe %d omitted without a dack", i)
		}
	}
}

// The probe is never placed in a one-shot envelope; in yes the reply capability of an
// anet.card.get/1 carries key 8 (empty: it is of class stranger) and never key 7.
func TestGateNoProbeInOneShotEnvelope(t *testing.T) {
	_, req, prov := registeredPair(t)
	withStack(prov, endpointOf(1), relayTest)
	now := prov.nowMS()
	card := grantFor(capMsg{Kind: capMsgCardGet, IX: "card-0123456789abcdef0123456789abcdef"}, capRel{}, now)
	if g, _ := grantTo(t, prov, req.AID(), card, now); g.Mbox != nil || g.Peer != nil {
		t.Fatal("a one-shot envelope's grant carries the probe")
	}
	prov.noteGrantV2(req.AID(), true, now, now)
	card2 := grantFor(capMsg{Kind: capMsgCardGet, IX: "card-1123456789abcdef0123456789abcdef"}, capRel{}, now+1)
	if g, _ := grantTo(t, prov, req.AID(), card2, now+1); g.Mbox == nil || len(*g.Mbox) != 0 || g.Peer != nil {
		t.Fatalf("yes: one-shot reply grant %v %v", g.Mbox, g.Peer)
	}
}

// Key 7 only in a rule-5 contact peer grant, only while the stack runs with a locator; exp is the
// message time + 7 days; the PeerCred is given again unchanged until less than 2 days are left or
// the relay changes.
func TestKey7OnlyInRule5ContactGrants(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := req.AID()
	now := prov.nowMS()
	if g, _ := grantTo(t, prov, to, decContactPeer(now), now); g.Peer != nil {
		t.Fatal("key 7 without a peer stack")
	}
	st := withStack(prov, endpointOf(1), relayTest, "8.8.8.8:4000")
	g, _ := grantTo(t, prov, to, decContactPeer(now), now)
	if g.Peer == nil || !bytes.Equal(g.Peer.ID, st.loc.ID[:]) || g.Peer.Relay != relayTest || g.Peer.Exp != now+peerCredLifeMS ||
		len(g.Peer.Direct) != 1 {
		t.Fatalf("contact peer grant: %+v", g.Peer)
	}
	if g, _ := grantTo(t, prov, to, decStrangerPeer(now), now); g.Peer != nil {
		t.Fatal("key 7 in a stranger grant")
	}
	contactOneShot := grantFor(capMsg{IX: "ix-3"}, capRel{Role: capRoleRequester}, now)
	if g, _ := grantTo(t, prov, to, contactOneShot, now); g.Peer != nil {
		t.Fatal("key 7 in a one-shot capability")
	}
	day := uint64(24 * 3600 * 1000)
	if g2, _ := grantTo(t, prov, to, decContactPeer(now+4*day), now+4*day); g2.Peer.Exp != g.Peer.Exp {
		t.Fatal("PeerCred not given again unchanged with 3 days left")
	}
	if g3, _ := grantTo(t, prov, to, decContactPeer(now+5*day+1), now+5*day+1); g3.Peer.Exp == g.Peer.Exp {
		t.Fatal("no fresh PeerCred with less than 2 days left")
	}
	st.loc.Relay = "https://relay2.test/"
	if g4, _ := grantTo(t, prov, to, decContactPeer(now+5*day+2), now+5*day+2); g4.Peer.Relay != st.loc.Relay {
		t.Fatal("no fresh PeerCred after a relay change")
	}
	st.ok = false
	if g5, _ := grantTo(t, prov, to, decContactPeer(now+5*day+3), now+5*day+3); g5.Peer != nil {
		t.Fatal("key 7 while Local is not ok")
	}
	// In no, neither key.
	st.ok = true
	_, p := grantTo(t, prov, to, decContactPeer(now+6*day), now+6*day)
	confirm(prov, to, 9, p, now+6*day)
	prov.noteGrantV2(to, false, now+6*day+gateSkewMS+1, now+6*day+1)
	if g6, _ := grantTo(t, prov, to, decContactPeer(now+6*day+2), now+6*day+2); g6.Peer != nil || g6.Mbox != nil {
		t.Fatal("keys in a grant to a peer in no")
	}
}

// receiveGrant runs what the recipient does with a grant from `from` in a message of time ts:
// step 8, the step-10 write, and the commit's credential v2 notes.
func receiveGrant(t *testing.T, d, from *Daemon, grant []byte, ts uint64) {
	t.Helper()
	in := &seal.SealedInner{From: from.AID(), Grant: grant, TS: ts}
	h, v2 := d.grantToKeep(in, keySetOf(t, from), false, d.nowMS())
	if h == nil {
		t.Fatal("grant not kept")
	}
	if err := d.ix.Update(func(tx *interactions.Tx) error { _, err := tx.PutHeldGrant(*h); return err }); err != nil {
		t.Fatal(err)
	}
	d.noteGrantRx(&rxMsg{from: from.AID(), ts: ts, grant: h, grantV2: v2})
}

// 4.2.4 and (rev 3) N-8: the newest PeerCred by message time replaces every earlier one; an older
// one never comes back; the PeerCred is usable only with a valid contact peer capability and the
// AID on the allow or trust list; the admitted set follows.
func TestNewestPeerCredAndAdmission(t *testing.T) {
	_, req, prov := registeredPair(t)
	host := &stubHost{}
	req.host = host
	now := prov.nowMS()
	withStack(prov, endpointOf(1), relayTest)
	gOld, _ := issueNow(t, prov, req.AID(), decContactPeer(now), now)
	receiveGrant(t, req, prov, gOld, now)
	tp := transportPart{req}
	if _, ok := tp.PeerCred(prov.AID()); ok {
		t.Fatal("a PeerCred from an AID on no list is usable")
	}
	if _, err := req.editPeerFile(ListAllow, prov.AID(), true); err != nil {
		t.Fatal(err)
	}
	loc, ok := tp.PeerCred(prov.AID())
	if !ok || loc.ID != endpointOf(1) || loc.Relay != relayTest {
		t.Fatalf("PeerCred %v %v", loc, ok)
	}
	if got := req.peerAdmitted(req.nowMS()); len(got) != 1 || got[0] != endpointOf(1) {
		t.Fatalf("admitted %v", got)
	}
	// A rotation: the new endpoint in a later message replaces the old.
	withStack(prov, endpointOf(2), relayTest)
	_, err := prov.peerDB().Exec(`DELETE FROM issued`)
	if err != nil {
		t.Fatal(err)
	}
	gNew, _ := issueNow(t, prov, req.AID(), decContactPeer(now+10), now+10)
	receiveGrant(t, req, prov, gNew, now+10)
	if loc, _ := tp.PeerCred(prov.AID()); loc.ID != endpointOf(2) {
		t.Fatal("the newer PeerCred did not replace the older")
	}
	// An envelope sealed before the rotation and delivered after it does not restore the old one.
	receiveGrant(t, req, prov, gOld, now)
	if loc, _ := tp.PeerCred(prov.AID()); loc.ID != endpointOf(2) {
		t.Fatal("an older PeerCred came back")
	}
	if got := req.peerAdmitted(req.nowMS()); len(got) != 1 || got[0] != endpointOf(2) {
		t.Fatalf("admitted after the rotation %v", got)
	}
	// Deny: no PeerCred, nothing admitted.
	if _, err := req.editPeerFile(ListDeny, prov.AID(), true); err != nil {
		t.Fatal(err)
	}
	if _, ok := tp.PeerCred(prov.AID()); ok || len(req.peerAdmitted(req.nowMS())) != 0 {
		t.Fatal("a denied AID's PeerCred is usable")
	}
	// The receive also moved the gate to yes.
	if g := req.gateOf(req.peerDB(), prov.AID(), now); g.state != gateYes {
		t.Fatalf("gate after a grant with key 7: %d", g.state)
	}
}

// Ties of message time are broken by exp.
func TestNewestPeerCredTieByExp(t *testing.T) {
	_, req, _ := registeredPair(t)
	a := &seal.PeerCred{V: 1, ID: idBytes(endpointOf(1)), Relay: relayTest, Exp: 2000}
	b := &seal.PeerCred{V: 1, ID: idBytes(endpointOf(2)), Relay: relayTest, Exp: 1000}
	if !req.notePeerCredHeld(aidOther, a, 500, []byte{1}) {
		t.Fatal("first")
	}
	if req.notePeerCredHeld(aidOther, b, 500, []byte{1}) {
		t.Fatal("same ts, earlier exp replaced")
	}
	c := &seal.PeerCred{V: 1, ID: idBytes(endpointOf(3)), Relay: relayTest, Exp: 3000}
	if !req.notePeerCredHeld(aidOther, c, 500, []byte{1}) {
		t.Fatal("same ts, later exp not taken")
	}
	if req.notePeerCredHeld(aidOther, a, 499, []byte{1}) {
		t.Fatal("older ts taken")
	}
}

// 4.4.1, SR-13: Reachable needs a PeerCred of this identity's current endpoint, unexpired, in a
// message the peer confirmed by dack.
func TestPeerConfirmed(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := req.AID()
	now := prov.nowMS()
	withStack(prov, endpointOf(1), relayTest)
	_, p := grantTo(t, prov, to, decContactPeer(now), now)
	tp := transportPart{prov}
	if tp.PeerConfirmed(to, endpointOf(1)) {
		t.Fatal("confirmed before a dack")
	}
	confirm(prov, to, 20, p, now)
	if !tp.PeerConfirmed(to, endpointOf(1)) {
		t.Fatal("not confirmed after the dack")
	}
	if tp.PeerConfirmed(to, endpointOf(2)) {
		t.Fatal("confirmed for another endpoint (after a rotation)")
	}
	if prov.peerConfirmed(to, endpointOf(1), now+peerCredLifeMS+1) {
		t.Fatal("confirmed after the PeerCred expired")
	}
}

// anet.peercred/1: from a sender on the allow or trust list, an empty body, no interaction, a
// contact peer grant with key 7; anything else is refused, an unlisted or denied sender before the
// shape is looked at (security review M-3).
func TestAuthorizePeerCredMsg(t *testing.T) {
	_, req, prov := registeredPair(t)
	from := prov.AID()
	allowPeers(t, req, from)
	h := &interactions.HeldCap{}
	pc := &seal.PeerCred{V: 1, ID: idBytes(endpointOf(1)), Relay: relayTest, Exp: 1}
	cases := []struct {
		m    rxMsg
		drop string
	}{
		{rxMsg{from: from, typ: seal.TypePeerCred, grant: h, grantV2: &rxGrantV2{v2: true, peer: pc}}, ""},
		{rxMsg{from: from, typ: seal.TypePeerCred, body: []byte{0xa0}, grant: h, grantV2: &rxGrantV2{v2: true, peer: pc}}, dropPeerCredBody},
		{rxMsg{from: from, typ: seal.TypePeerCred, ix: "ix-1", grant: h, grantV2: &rxGrantV2{v2: true, peer: pc}}, dropPeerCredBody},
		{rxMsg{from: from, typ: seal.TypePeerCred, grant: h, grantV2: &rxGrantV2{v2: true}}, dropPeerCredNoGrant},
		{rxMsg{from: from, typ: seal.TypePeerCred}, dropPeerCredNoGrant},
		// A stranger: refused as an unknown sender, whatever the shape.
		{rxMsg{from: aidOther, typ: seal.TypePeerCred, grant: h, grantV2: &rxGrantV2{v2: true, peer: pc}}, dropNotAllowed},
		{rxMsg{from: aidOther, typ: seal.TypePeerCred, body: []byte{0xa0}}, dropNotAllowed},
	}
	check := func() {
		t.Helper()
		for i, c := range cases {
			r := req.authorize(&c.m, req.nowMS())
			switch {
			case c.drop == "" && r != nil:
				t.Errorf("%d: refused %+v", i, r)
			case c.drop != "" && (r == nil || r.reason != c.drop):
				t.Errorf("%d: %+v, want %s", i, r, c.drop)
			}
		}
	}
	check()
	if rule := ruleFor(dropNotAllowed); rule != tokEmpty {
		t.Fatalf("an unlisted sender's anet.peercred/1 gets token rule %v", rule)
	}
	// On the deny list (and still on the allow list): denied.
	if _, err := req.editPeerFile(ListDeny, from, true); err != nil {
		t.Fatal(err)
	}
	m := rxMsg{from: from, typ: seal.TypePeerCred, grant: h, grantV2: &rxGrantV2{v2: true, peer: pc}}
	if r := req.authorize(&m, req.nowMS()); r == nil || r.reason != dropDenied {
		t.Fatalf("a denied sender: %+v", r)
	}
}

// The identity attaches to the node's peer admission and reports changes of the lists.
func TestAttachAndAdmissionChanged(t *testing.T) {
	_, req, prov := registeredPair(t)
	host := &stubHost{}
	req.host = host
	req.attachPeer(req.ctx)
	if host.attached == nil || host.attached.AID() != req.AID() {
		t.Fatal("not attached")
	}
	if _, err := req.editPeerFile(ListAllow, prov.AID(), true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the admission change", func() bool { return host.changes.Load() > 0 })
	req.detachPeer()
	if host.attached != nil {
		t.Fatal("not detached")
	}
}

// Security review M-1: a refusal dack confirms neither the probe nor the PeerCred; the next grant
// still probes, and Reachable's condition stays false. Through the outbox: a delegation whose
// versions carried the probe and key 7, confirmed with a refusal.
func TestRefusalDackConfirmsNothing(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := prov.AID()
	withStack(req, endpointOf(1), relayTest)
	allowPeers(t, req, to)
	ix, err := req.Delegate(context.Background(), to, "refused", nil)
	if err != nil {
		t.Fatal(err)
	}
	row := outboxRows(t, req, ix)[0]
	db := req.peerDB()
	var sent int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sent WHERE peer = ? AND probe = 1 AND cred IS NOT NULL`, to).Scan(&sent)
	if sent == 0 {
		t.Fatal("the delegation's version carried no probe and no PeerCred")
	}
	if err := req.confirmOutbox(row.ID, seal.OutcomeRefused, seal.Note{Reason: "provider_policy"}, cntDAckConfirmedHub); err != nil {
		t.Fatal(err)
	}
	now := req.nowMS()
	if req.peerConfirmed(to, endpointOf(1), now) {
		t.Fatal("a refusal dack confirmed the PeerCred")
	}
	if g := req.gateOf(db, to, now); !g.probing() || g.dacked != 0 {
		t.Fatalf("a refusal dack confirmed the probe: %+v", g)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM sent WHERE peer = ?`, to).Scan(&sent)
	if sent != 0 {
		t.Fatalf("%d records of the refused versions kept", sent)
	}
	// An accepting dack of the next message confirms both.
	ix2, err := req.Delegate(context.Background(), to, "taken", nil)
	if err != nil {
		t.Fatal(err)
	}
	row2 := outboxRows(t, req, ix2)[0]
	if err := req.confirmOutbox(row2.ID, seal.OutcomeProcessed, seal.Note{}, cntDAckConfirmedHub); err != nil {
		t.Fatal(err)
	}
	if !req.peerConfirmed(to, endpointOf(1), req.nowMS()) {
		t.Fatal("an accepting dack did not confirm the PeerCred")
	}
	if g := req.gateOf(db, to, req.nowMS()); g.dacked == 0 {
		t.Fatalf("an accepting dack did not confirm the probe: %+v", g)
	}
}

// The hub pool's view of the identity reaches credential v2 through the attachment
// (setPoolView, D2): a contact peer grant then lists the identity's standby hub in key 8, and
// after the detach none.
func TestPoolViewGivesKey8(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := req.AID()
	now := prov.nowMS()
	prov.setPoolView(fakeIdentityHubs{hubs: []nodesvc.IdentityHub{
		{Role: "home", AID: prov.hubAID()}, {Role: "standby", AID: aidOther}}})
	g, _ := grantTo(t, prov, to, decContactPeer(now), now)
	if g.Mbox == nil || len(*g.Mbox) != 1 || (*g.Mbox)[0] != aidOther {
		t.Fatalf("key 8 with the pool attached: %v", g.Mbox)
	}
	prov.setPoolView(nil)
	g, _ = grantTo(t, prov, to, decContactPeer(now+1), now+1)
	if g.Mbox == nil || len(*g.Mbox) != 0 {
		t.Fatalf("key 8 after the detach: %v", g.Mbox)
	}
}

// A delegation confirmed by the peer's answer (ENG-C2) confirms the probe and the PeerCred it carried,
// as a processed dack would: a requester whose delegations are answered before their dack arrives
// still becomes Reachable (4.4.1, SR-13). An answer to another task confirms nothing of this one.
func TestImplicitConfirmationConfirmsThePeerCred(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := prov.AID()
	withStack(req, endpointOf(1), relayTest)
	allowPeers(t, req, to)
	ix, err := req.Delegate(context.Background(), to, "answered", nil)
	if err != nil {
		t.Fatal(err)
	}
	db := req.peerDB()
	var sent int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sent WHERE peer = ? AND probe = 1 AND cred IS NOT NULL`, to).Scan(&sent)
	if sent == 0 {
		t.Fatal("the delegation's version carried no probe and no PeerCred")
	}
	implicit := func(from string) implicitSet {
		t.Helper()
		var c implicitSet
		if err := req.ix.Update(func(tx *interactions.Tx) error {
			var err error
			c, err = req.confirmImplicitTx(tx, ix, from)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		req.implicitConfirmed(ix, c)
		return c
	}
	if c := implicit(aidOther); c.n != 0 || req.peerConfirmed(to, endpointOf(1), req.nowMS()) {
		t.Fatalf("a message from someone else confirmed %d delegation(s) or the PeerCred", c.n)
	}
	if c := implicit(to); c.n != 1 {
		t.Fatalf("the peer's answer confirmed %d delegation(s), want 1", c.n)
	}
	now := req.nowMS()
	if !(transportPart{req}).PeerConfirmed(to, endpointOf(1)) {
		t.Fatal("the answered delegation did not confirm the PeerCred")
	}
	if g := req.gateOf(db, to, now); g.dacked == 0 {
		t.Fatalf("the answered delegation did not confirm the probe: %+v", g)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM sent WHERE peer = ?`, to).Scan(&sent)
	if sent != 0 {
		t.Fatalf("%d records of the confirmed versions kept", sent)
	}
}

// Security review M-2: a PeerCred's exp is counted from the message time. A version sealed again
// 3 days after its ts carries exp = ts + 7 days; one sealed again 8 days after its ts carries no
// key 7 (it would be expired) and the recipient takes the grant; a PeerCred issued in a newer
// message is not reused in an older one beyond that message's ts + 14 days.
func TestPeerCredExpFromMessageTime(t *testing.T) {
	_, req, prov := registeredPair(t)
	to := req.AID()
	withStack(prov, endpointOf(1), relayTest)
	ts := prov.nowMS()
	day := uint64(24 * 3600 * 1000)
	plan := func(msgTS, at uint64) *grantPlan {
		t.Helper()
		dec := decContactPeer(at)
		dec.MsgTS = msgTS
		p, err := prov.planGrant(to, dec, at)
		if err != nil || p == nil {
			t.Fatalf("plan: %v %v", p, err)
		}
		in := &seal.SealedInner{From: prov.AID(), Grant: p.Grant, TS: msgTS}
		if _, _, err := seal.CheckGrant(in, keySetOf(t, prov), at); err != nil {
			t.Fatalf("the recipient refuses the grant of a message of ts %d sealed at %d: %v", msgTS, at, err)
		}
		return p
	}
	if p := plan(ts, ts+3*day); p.v2.peer == nil || p.v2.peer.Exp != ts+peerCredLifeMS {
		t.Fatalf("sealed again at ts + 3 d: %+v, want exp ts + 7 d", p.v2.peer)
	}
	_, _ = prov.peerDB().Exec(`DELETE FROM issued WHERE peer = ?`, to)
	if p := plan(ts, ts+8*day); p.v2.peer != nil || p.v2.mbox == nil {
		t.Fatalf("sealed again at ts + 8 d: key 7 %+v, key 8 %v", p.v2.peer, p.v2.mbox)
	}
	// A fresh message at T issues exp T + 7 d; an old row of ts T - 8 d sealed again at T does not
	// reuse it (T + 7 d > ts + 14 d) and gets no key 7.
	now := ts + 20*day
	if p := plan(now, now); p.v2.peer == nil || p.v2.peer.Exp != now+peerCredLifeMS {
		t.Fatalf("fresh: %+v", p.v2.peer)
	}
	if p := plan(now-8*day, now+1000); p.v2.peer != nil {
		t.Fatalf("an old row reused the newer PeerCred: exp %d for ts %d", p.v2.peer.Exp, now-8*day)
	}
}

// Security review L-4: an envelope over the peer link whose sender's held PeerCred names another
// endpoint (or none) is counted; the pipeline is not changed by it.
func TestLinkSourceMismatchCounted(t *testing.T) {
	_, req, prov := registeredPair(t)
	req.host = &stubHost{}
	now := prov.nowMS()
	withStack(prov, endpointOf(1), relayTest)
	g, _ := issueNow(t, prov, req.AID(), decContactPeer(now), now)
	receiveGrant(t, req, prov, g, now)
	allowPeers(t, req, prov.AID())
	if _, ok := (transportPart{req}).PeerCred(prov.AID()); !ok {
		t.Fatal("no usable PeerCred held")
	}
	via := func(ep nodesvc.EndpointID) context.Context {
		return context.WithValue(context.Background(), linkSourceKey{}, ep)
	}
	req.checkLinkSource(context.Background(), prov.AID(), now) // the hub path: nothing to compare
	req.checkLinkSource(via(endpointOf(1)), prov.AID(), now)
	if n := counter(req, cntPeerLinkSenderMismatch); n != 0 {
		t.Fatalf("%d mismatches for the sender's own endpoint", n)
	}
	req.checkLinkSource(via(endpointOf(2)), prov.AID(), now)
	req.checkLinkSource(via(endpointOf(1)), aidOther, now) // no PeerCred held from this sender
	if n := counter(req, cntPeerLinkSenderMismatch); n != 2 {
		t.Fatalf("%d mismatches, want 2", n)
	}
}

// Security review L-5: spool files a crashed process left are removed when the identity attaches.
func TestStaleSpoolRemovedAtAttach(t *testing.T) {
	_, req, _ := registeredPair(t)
	dir := filepath.Join(req.layout.Root, filepath.FromSlash(nodesvc.PeerSpoolDir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, nodesvc.PeerSpoolPrefix+"123")
	other := filepath.Join(dir, "keep")
	_ = os.WriteFile(stale, []byte("x"), 0o600)
	_ = os.WriteFile(other, []byte("x"), 0o600)
	req.host = &stubHost{}
	req.attachPeer(req.ctx)
	defer req.detachPeer()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a stale spool file was kept")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("a file that is not a spool file was removed")
	}
}

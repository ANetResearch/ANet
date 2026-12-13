package daemon

import (
	"testing"

	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// RT-SSRC-1: a stranger (not on any list of the provider) sends a delegation that carries a
// contact-class peer grant with a PeerCred (Grant key 7). The provider keeps the grant (step 10),
// but never uses the stranger's PeerCred: PeerCred reports none, and the endpoint is not admitted.
func TestPeerCredRefusesStrangerGrant(t *testing.T) {
	_, sender, recv := registeredPair(t)
	removeAllowed(t, recv, sender.AID())
	setPolicy(t, recv, PolicyOpen)
	withStack(sender, endpointOf(7), relayTest)
	now := sender.nowMS()
	dec := GrantDecision{Rule: 5, Issue: true, Scope: interactions.CapScopePeer, Class: seal.CapClassContact,
		CapExp: now + capLifeContactMS}
	g, _ := issueNow(t, sender, recv.AID(), dec, now)
	s := senderOf(sender)
	res := receive(t, recv, craftGrant(t, s, recv, seal.TypeDelegate, "ix-rt1", delegateBody(t, sender.self, "ix-rt1", "hi", ""), g, false))
	if heldFrom(t, recv, sender.AID(), "peer", "") == nil {
		t.Fatalf("grant not kept (accepted=%v)", res.class == rxAccepted)
	}
	if loc, ok := (transportPart{recv}).PeerCred(sender.AID()); ok {
		t.Fatalf("a stranger's PeerCred is usable: %+v", loc)
	}
	for _, id := range recv.peerAdmitted(recv.nowMS()) {
		if id == endpointOf(7) {
			t.Fatal("a stranger's endpoint is admitted")
		}
	}
}

// The same grant from a peer on the allow list gives a usable PeerCred and an admitted endpoint.
func TestPeerCredAllowedPeerKept(t *testing.T) {
	_, sender, recv := registeredPair(t)
	setPolicy(t, recv, PolicyOpen)
	withStack(sender, endpointOf(8), relayTest)
	if _, err := recv.editPeerFile(ListAllow, sender.AID(), true); err != nil {
		t.Fatal(err)
	}
	now := sender.nowMS()
	dec := GrantDecision{Rule: 5, Issue: true, Scope: interactions.CapScopePeer, Class: seal.CapClassContact,
		CapExp: now + capLifeContactMS}
	g, _ := issueNow(t, sender, recv.AID(), dec, now)
	s := senderOf(sender)
	receive(t, recv, craftGrant(t, s, recv, seal.TypeDelegate, "ix-p2", delegateBody(t, sender.self, "ix-p2", "hi", ""), g, false))
	loc, ok := (transportPart{recv}).PeerCred(sender.AID())
	if !ok || loc.ID != endpointOf(8) || loc.Relay != relayTest {
		t.Fatalf("allowed peer's PeerCred: %+v %v", loc, ok)
	}
	if got := recv.peerAdmitted(recv.nowMS()); len(got) != 1 || got[0] != endpointOf(8) {
		t.Fatalf("admitted %v", got)
	}
}

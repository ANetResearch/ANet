//go:build !no_p2p

package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/peerlink"
	"github.com/ANetResearch/ANet/module"
)

const aidA = "bafyreihnnooeomsi5widaw5oc2xiisivmuipzalyxxb7mybqwu4uj7ipay"

// fakeHost is the identity side: what it holds from aidA and whether aidA confirmed this node.
type fakeHost struct {
	stack     nodesvc.PeerStack
	cred      nodesvc.Locator
	hasCred   bool
	confirmed nodesvc.EndpointID
	badDAck   int
	refused   int
}

func (h *fakeHost) PeerStack() nodesvc.PeerStack { return h.stack }
func (h *fakeHost) PeerCred(aid string) (nodesvc.Locator, bool) {
	return h.cred, h.hasCred && aid == aidA
}
func (h *fakeHost) PeerConfirmed(aid string, ep nodesvc.EndpointID) bool {
	return aid == aidA && ep == h.confirmed
}
func (h *fakeHost) NoteBadDAck()         { h.badDAck++ }
func (h *fakeHost) NotePeerAddrRefused() { h.refused++ }

func key(t *testing.T) ed25519.PrivateKey {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// pair starts two fake stacks; the remote admits the local one for aidA and answers with dack.
func pair(t *testing.T, dack []byte, answer error) (*peerlink.FakeNet, *peerlink.FakeStack, *peerlink.FakeStack) {
	t.Helper()
	n := peerlink.NewFakeNet()
	local, remote := n.NewStack("https://relay-a.test/"), n.NewStack("https://relay-b.test/")
	ctx := context.Background()
	if err := local.Start(ctx, nodesvc.PeerConfig{Key: key(t)}); err != nil {
		t.Fatal(err)
	}
	admitted := func(id nodesvc.EndpointID) bool { return id == local.ID() }
	err := remote.Start(ctx, nodesvc.PeerConfig{Key: key(t), AdmittedConn: admitted,
		AdmittedPair: func(id nodesvc.EndpointID, to string) bool { return admitted(id) && to == aidA },
		Inbound:      func(context.Context, nodesvc.EndpointID, string, []byte) ([]byte, error) { return dack, answer }})
	if err != nil {
		t.Fatal(err)
	}
	return n, local, remote
}

func credOf(s *peerlink.FakeStack) nodesvc.Locator {
	loc, _ := s.Local()
	loc.Exp = 1
	return loc
}

// 4.4.1: Reachable needs a running stack with a locator, a usable PeerCred from the AID, and the
// AID's confirmation of a PeerCred of the node's current endpoint.
func TestReachableConditions(t *testing.T) {
	_, local, remote := pair(t, nil, nil)
	h := &fakeHost{}
	tr := NewTransport(h)
	ctx := context.Background()
	if tr.Reachable(ctx, aidA) {
		t.Fatal("reachable without a stack")
	}
	h.stack = local
	if tr.Reachable(ctx, aidA) {
		t.Fatal("reachable without a PeerCred")
	}
	h.cred, h.hasCred = credOf(remote), true
	if tr.Reachable(ctx, aidA) {
		t.Fatal("reachable before the AID confirmed a PeerCred of this endpoint")
	}
	h.confirmed = local.ID()
	if !tr.Reachable(ctx, aidA) {
		t.Fatal("not reachable with every condition")
	}
	local.SetLocalOK(false)
	if tr.Reachable(ctx, aidA) {
		t.Fatal("reachable while Local is not ok")
	}
	local.SetLocalOK(true)
	// A PeerCred with no dialable address is unusable and counted once.
	h.cred = nodesvc.Locator{Profile: 1, ID: remote.ID()}
	tr.Reachable(ctx, aidA)
	tr.Reachable(ctx, aidA)
	if tr.Reachable(ctx, aidA) || h.refused != 1 {
		t.Fatalf("unusable PeerCred: refused counted %d", h.refused)
	}
	if tr.Reachable(ctx, "bafyreicg3paeuo2nt4n575adgnovtr2y7aizti7643fxhk6zbmiaaa7q7y") {
		t.Fatal("reachable for an AID the identity holds nothing from")
	}
}

// 4.4.4: an ack's dack comes back as it came; nack, busy and unknown_to are ErrPeerRefused; an
// envelope too large for a relayed path is ErrPeerTooLarge and not handed.
func TestSendResults(t *testing.T) {
	dack := bytes.Repeat([]byte{0xd0}, module.DAckLen)
	_, local, remote := pair(t, dack, nil)
	h := &fakeHost{stack: local, cred: credOf(remote), hasCred: true, confirmed: local.ID()}
	tr := NewTransport(h)
	ctx := context.Background()
	got, handed, err := tr.Send(ctx, aidA, []byte("envelope"))
	if err != nil || !handed || !bytes.Equal(got, dack) {
		t.Fatalf("ack: %x %v %v", got, handed, err)
	}
	// nack
	_, local2, remote2 := pair(t, nil, nodesvc.ErrTemporary)
	h2 := &fakeHost{stack: local2, cred: credOf(remote2), hasCred: true}
	if _, handed, err := NewTransport(h2).Send(ctx, aidA, []byte("x")); !handed || !errors.Is(err, module.ErrPeerRefused) {
		t.Fatalf("nack: %v %v", handed, err)
	}
	// unknown_to: another AID on the same node
	if _, _, err := NewTransport(h).Send(ctx, aidA, []byte("x")); err != nil {
		t.Fatal(err)
	}
	h3 := &fakeHost{stack: local, cred: credOf(remote), hasCred: true}
	tr3 := NewTransport(&aliasHost{h3, "bafyreid2jrb5uddzp3kn4drg3xhthqrfuy3wirbvjlhnpdj5rq4jzm4x7y"})
	if _, _, err := tr3.Send(ctx, "bafyreid2jrb5uddzp3kn4drg3xhthqrfuy3wirbvjlhnpdj5rq4jzm4x7y", []byte("x")); !errors.Is(err, module.ErrPeerRefused) {
		t.Fatalf("unknown_to: %v", err)
	}
	// Too large for a relayed path.
	big := make([]byte, peerlink.DefaultRelayMaxEnvelope+1)
	if _, handed, err := tr.Send(ctx, aidA, big); handed || !errors.Is(err, module.ErrPeerTooLarge) {
		t.Fatalf("large over relay: %v %v", handed, err)
	}
	// No PeerCred: nothing sent.
	h.hasCred = false
	if _, handed, err := tr.Send(ctx, aidA, []byte("x")); handed || err == nil {
		t.Fatal("sent without a PeerCred")
	}
}

// aliasHost holds the PeerCred under another AID.
type aliasHost struct {
	*fakeHost
	aid string
}

func (h *aliasHost) PeerCred(aid string) (nodesvc.Locator, bool) { return h.cred, aid == h.aid }

// SSR-P1: the network card carries nothing of the peer link.
func TestCardHasNoP2PInterface(t *testing.T) {
	m := &Module{}
	if m.CardInterfaces(module.CardContext{}) != nil || m.CardExtensions(module.CardContext{}) != nil {
		t.Fatal("the card carries a peer interface")
	}
}

// modules.p2p takes no settings in 0.4.0.
func TestModulesP2PTakesNoSettings(t *testing.T) {
	m, err := module.Build(map[string][]byte{"p2p": []byte(`{}`)})
	if err != nil || len(m) == 0 {
		t.Fatalf("empty block: %v %v", m, err)
	}
	if _, err := module.Build(map[string][]byte{"p2p": []byte(`{"listen":":4001"}`)}); err == nil {
		t.Fatal("a setting under modules.p2p was taken")
	}
}

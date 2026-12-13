package node

import (
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// stubPeerStack is a running peer stack with a fixed locator.
type stubPeerStack struct{ started chan struct{} }

func (s *stubPeerStack) Start(context.Context, nodesvc.PeerConfig) error {
	close(s.started)
	return nil
}
func (s *stubPeerStack) Local() (nodesvc.Locator, bool) {
	return nodesvc.Locator{Profile: 1, Relay: "https://relay.test/"}, true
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
		PeerStarted: func(_ context.Context, d string, k ed25519.PrivateKey, _ nodesvc.HubPool) nodesvc.PeerTokens {
			dir, key = d, k
			return stubTokens{}
		}})
	<-st.started
	p := tn.Status().Peer
	if p.State != "running" || p.Conns != 2 || p.Relay != "https://relay.test/" {
		t.Fatalf("peer status %+v", p)
	}
	if p.Tokens["peer-token-issued"] != 4 || p.Tokens["peer-token-redeemed"] != 1 {
		t.Fatalf("token counters %v", p.Tokens)
	}
	if dir != l.Dir() || len(key) != ed25519.PrivateKeySize {
		t.Fatalf("token client started with dir %q and a key of %d bytes", dir, len(key))
	}
}

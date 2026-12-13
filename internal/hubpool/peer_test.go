package hubpool

import (
	"bytes"
	"context"
	"testing"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
)

// The peer stack's view of the pool: the relay allowlist is every relay of the roster; the token
// hubs are the roster hubs holding a mailbox of an attached identity (home, and a standby once
// registered), in roster order with that identity as signer; a token key is given only when
// fedroster's Confirmed holds; a detached identity signs for no hub.
func TestPeerTokenHubsAndRosterRelays(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north", "hub3.test": "cn-east"},
		"hub1.test", "hub2.test", "hub3.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	opts := f.options()
	opts.Seeds = []string{"https://hub1.test", "https://hub2.test"}
	p := startPool(t, opts, true)
	if p.TokenHubs() != nil {
		t.Fatal("token hubs before a roster")
	}
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	rl := p.RosterRelays()
	if len(rl) != 3 || rl[0] != "https://hub1.test:8443/" || rl[1] != "https://hub2.test:8443/" || rl[2] != "https://hub3.test:8443/" {
		t.Fatalf("roster relays %v", rl)
	}
	if hs := p.TokenHubs(); len(hs) != 0 {
		t.Fatalf("token hubs %+v with no identity attached", hs)
	}
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	attach(t, p, id)
	eventually(t, "the standby registration at hub2", func() bool {
		var n int
		f.hubs["hub2.test"].Locked(func(h *hubpooltest.Hub) { n = h.StandbyPosts })
		return n == 1 && len(p.TokenHubs()) == 2
	})
	hs := p.TokenHubs()
	if hs[0].AID != f.hubs["hub1.test"].HubAID() || hs[0].API != "https://hub1.test" || hs[0].Relay != "https://hub1.test:8443/" ||
		hs[1].AID != f.hubs["hub2.test"].HubAID() {
		t.Fatalf("token hubs %+v, want hub1 then hub2", hs)
	}
	for _, h := range hs {
		if len(h.Signers) != 1 || h.Signers[0].AID() != id.AID() {
			t.Fatalf("signers of %s: %d", h.API, len(h.Signers))
		}
	}
	// hub2's key is confirmed once a second roster hub served its record.
	hub2 := f.hubs["hub2.test"].HubAID()
	eventually(t, "hub2's token key confirmed", func() bool {
		_ = p.Refresh(context.Background())
		_, ok := p.Confirmed(hub2, f.kid())
		return ok
	})
	want, _ := p.Confirmed(hub2, f.kid())
	if got, ok := p.TokenKey(hub2, f.kid()); !ok || len(got) == 0 || !bytes.Equal(got, want) {
		t.Fatalf("TokenKey = %x %v, Confirmed = %x", got, ok, want)
	}
	if _, ok := p.TokenKey(hub2, f.kid()+3); ok {
		t.Fatal("a token key for a week the log never saw")
	}
	p.Detach("default")
	if hs := p.TokenHubs(); len(hs) != 0 {
		t.Fatalf("token hubs %+v after the identity detached", hs)
	}
}

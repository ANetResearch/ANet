package daemon

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/ANetResearch/ANetCore/identity/identitytest"
	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

func testAIDs(t *testing.T, n int) []string {
	t.Helper()
	var out []string
	for i := 0; i < n; i++ {
		c, err := identitytest.Hub()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c.AID())
	}
	return out
}

// 3.3.4 step 1: outside a pool the configured hub; in one, the pool's choice; a first contact
// waits while the home is down.
func TestSendHubChoice(t *testing.T) {
	d := &Daemon{}
	d.cfg = Config{HubURL: "https://home.test/"}
	if h, err := d.sendHub(seal.AccessKindCap); err != nil || h != "https://home.test" {
		t.Fatalf("no pool: %q %v", h, err)
	}
	d.poolHubs = fakeIdentityHubs{send: &nodesvc.SendHub{URL: "https://standby.test", Role: "standby"}, homeDown: true}
	if h, err := d.sendHub(seal.AccessKindCap); err != nil || h != "https://standby.test" {
		t.Fatalf("home down, kind 1: %q %v", h, err)
	}
	if _, err := d.sendHub(seal.AccessKindSession); !errors.Is(err, errFirstContactWaits) {
		t.Fatalf("home down, first contact: %v", err)
	}
	d.poolHubs = fakeIdentityHubs{}
	if h, err := d.sendHub(seal.AccessKindCap); err != nil || h != "https://home.test" {
		t.Fatalf("pool without a hub: %q %v", h, err)
	}
}

// 3.3.4 step 3: X-ANet-Home moves to the first standby after home_unreachable, then the second,
// then the home again; an accepted envelope brings it back; a home this node sees down starts at
// the first standby; without key 8 it stays the home.
func TestHomeHintRoundRobin(t *testing.T) {
	a := testAIDs(t, 4)
	to, home, s1, s2 := a[0], a[1], a[2], a[3]
	d := &Daemon{}
	mbox := []string{s1, s2}
	var seen []string
	for i := 0; i < 4; i++ {
		seen = append(seen, d.homeHint(to, home, mbox))
		d.noteSendOutcome(to, mbox, false, "home_unreachable")
	}
	if want := []string{home, s1, s2, home}; !equalStrings(seen, want) {
		t.Fatalf("round robin %v, want %v", seen, want)
	}
	d.noteSendOutcome(to, mbox, false, "home_unreachable")
	d.noteSendOutcome(to, mbox, true, "")
	if h := d.homeHint(to, home, mbox); h != home {
		t.Fatalf("after an accepted envelope %s, want the home", h)
	}
	d.noteSendOutcome(to, mbox, false, "rate_limited")
	if h := d.homeHint(to, home, mbox); h != home {
		t.Fatal("another refusal moved the round robin")
	}
	d.poolHubs = fakeIdentityHubs{down: map[string]bool{home: true}}
	if h := d.homeHint(to, home, mbox); h != s1 {
		t.Fatalf("home seen down: %s, want the first standby", h)
	}
	if h := d.homeHint(to, home, nil); h != home {
		t.Fatal("without key 8 the hint left the home")
	}
}

// Key 8 is kept for contact peer capabilities with valid entries, by cap_id, and survives a
// restart; another issuer's capability or an expired one gives none; entries that name the home
// or repeat are not kept.
func TestHeldMboxKept(t *testing.T) {
	a := testAIDs(t, 4)
	issuer, home, s1, s2 := a[0], a[1], a[2], a[3]
	d := &Daemon{layout: Layout{Root: t.TempDir()}}
	far := uint64(1) << 62
	h := interactions.HeldCap{Issuer: issuer, Scope: interactions.CapScopePeer, Class: seal.CapClassContact,
		CapID: bytes.Repeat([]byte{1}, 16), Home: home, CapExp: far, Mbox: []string{s1, s2}}
	d.noteHeldMbox(h)
	if m := d.mboxOf(&h, issuer); !equalStrings(m, []string{s1, s2}) {
		t.Fatalf("mbox %v", m)
	}
	d2 := &Daemon{layout: d.layout}
	if m := d2.mboxOf(&h, issuer); len(m) != 2 {
		t.Fatal("key 8 did not survive a restart")
	}
	if m := d2.mboxOf(&h, home); m != nil {
		t.Fatal("key 8 of another issuer's capability")
	}
	for _, bad := range [][]string{{home}, {s1, s1}, {"not-an-aid"}, {s1, s2, issuer}} {
		b := h
		b.CapID, b.Mbox = bytes.Repeat([]byte{2}, 16), bad
		d2.noteHeldMbox(b)
		if m := d2.mboxOf(&b, issuer); m != nil {
			t.Errorf("kept %v", bad)
		}
	}
	oneShot := h
	oneShot.Scope, oneShot.CapID = interactions.CapScopeIX, bytes.Repeat([]byte{3}, 16)
	d2.noteHeldMbox(oneShot)
	if d2.mboxOf(&oneShot, issuer) != nil {
		t.Fatal("key 8 kept from a one-shot capability")
	}
	// A later grant of the same capability without entries forgets them.
	h.Mbox = nil
	d2.noteHeldMbox(h)
	if d2.mboxOf(&h, issuer) != nil {
		t.Fatal("key 8 kept after a grant without entries")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// End to end on fake hubs: while the pool says the home hub is down, a message under a held
// capability goes to the standby hub the pool names, the version records that hub (its status is
// asked there), and the pool hears how the exchange went.
func TestMessageGoesThroughTheStandbyHub(t *testing.T) {
	srv := newFakeHub(t)
	standby := newFakeHub(t)
	ctx := context.Background()
	req := newTestDaemon(t, srv.URL, false)
	prov := newTestDaemon(t, srv.URL, true)
	if err := req.RegisterWithHub(ctx, srv.URL, "Alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", []string{"haiku"}); err != nil {
		t.Fatal(err)
	}
	id, err := req.Delegate(ctx, prov.AID(), "write a haiku", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := prov.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := prov.SendMessage(ctx, id, "a first line", nil); err != nil {
		t.Fatal(err)
	}
	if err := req.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var reports []string
	req.setPoolView(fakeIdentityHubs{send: &nodesvc.SendHub{URL: standby.URL, Role: "standby"}, homeDown: true, reports: &reports})
	_ = req.SendMessage(ctx, id, "thank you", nil)
	waitPool(t, "a send at the standby hub", func() bool {
		for _, r := range hubRequests(t, standby.URL) {
			if r.method == "POST" && r.path == hubapi.RelaySendPath && r.header.Get(hubapi.HeaderAccess) != "" {
				// X-ANet-Home stays the recipient's home (Grant key 3): no key 8 was given.
				if h := r.header.Get(hubapi.HeaderHome); h != fakeHubAt(t, srv.URL).self.AID() {
					t.Errorf("X-ANet-Home %q, want the recipient's home hub", h)
				}
				return true
			}
		}
		return false
	})
	if len(reports) == 0 {
		t.Fatal("the pool heard nothing of the exchange")
	}
}

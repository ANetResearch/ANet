package hubpool

import (
	"bytes"
	"context"
	"testing"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// anet hub standby: CheckStandby refuses what cannot be a standby; ApplyStandbys registers a new
// standby at once and drains, then leaves, the one it replaces: rows the pipeline accepts now are
// acknowledged, rows it still defers are deleted by the hub with the mailbox (pending) and
// released.
func TestApplyStandbysRegistersDrainsAndLeaves(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north", "hub3.test": "cn-south"},
		"hub1.test", "hub2.test", "hub3.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, fastQueues(f.options()), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	id.setStandbys(false, "https://hub2.test")
	f.hubs["hub1.test"].Register(id.c.KEL())
	acceptLater := true
	id.decide = func(it nodesvc.MailItem) nodesvc.MailDecision {
		id.mu.Lock()
		later := acceptLater
		id.mu.Unlock()
		if bytes.Equal(it.Env, []byte("always-defer")) || bytes.Equal(it.Env, []byte("accept-later")) && later {
			return nodesvc.MailDecision{Verdict: nodesvc.MailDefer}
		}
		return nodesvc.MailDecision{Verdict: nodesvc.MailAck}
	}
	v := attach(t, p, id)
	ctl := v.(nodesvc.StandbyControl)
	hub2, hub3 := f.hubs["hub2.test"], f.hubs["hub3.test"]
	eventually(t, "the standby at hub2", func() bool { return hub2.Ch.Subscribed(id.AID()) })
	if s := ctl.Standbys(); len(s) != 1 || s[0].URL != "https://hub2.test" || !s[0].Registered {
		t.Fatalf("Standbys %+v", s)
	}
	for url, ok := range map[string]bool{"https://hub1.test": false, "https://elsewhere.test": false, "not a url": false, "https://hub3.test": true} {
		if err := ctl.CheckStandby(url); (err == nil) != ok {
			t.Errorf("CheckStandby(%s): %v", url, err)
		}
	}
	hub2.Enqueue(id.AID(), []byte("always-defer"), nil, nil)
	hub2.Enqueue(id.AID(), []byte("accept-later"), nil, nil)
	eventually(t, "both rows deferred", func() bool {
		id.mu.Lock()
		defer id.mu.Unlock()
		return len(id.held) == 2
	})
	id.mu.Lock()
	acceptLater = false
	id.mu.Unlock()

	id.setStandbys(false, "https://hub3.test")
	changes := ctl.ApplyStandbys(context.Background())
	var left, registered *nodesvc.StandbyChange
	for i := range changes {
		switch changes[i].Action {
		case "left":
			left = &changes[i]
		case "registered":
			registered = &changes[i]
		}
	}
	if left == nil || left.URL != "https://hub2.test" || left.Error != "" || left.Pending != 1 {
		t.Fatalf("left %+v (all %+v)", left, changes)
	}
	if registered == nil || registered.URL != "https://hub3.test" || registered.Error != "" {
		t.Fatalf("registered %+v (all %+v)", registered, changes)
	}
	if hub2.IsStandby(id.AID()) || !hub3.IsStandby(id.AID()) {
		t.Fatal("the hubs' standby rows")
	}
	id.mu.Lock()
	heldLeft := len(id.held)
	id.mu.Unlock()
	if heldLeft != 0 {
		t.Fatalf("%d rows still held after the leave", heldLeft)
	}
	eventually(t, "the standby at hub3", func() bool { return hub3.Ch.Subscribed(id.AID()) })
	if hub2.Ch.Subscribed(id.AID()) {
		t.Fatal("still subscribed at the hub it left")
	}

	// A drain that fails leaves nothing.
	hub3.SetDown(true)
	id.setStandbys(false)
	changes = ctl.ApplyStandbys(context.Background())
	if len(changes) != 1 || changes[0].Action != "left" || changes[0].Error == "" {
		t.Fatalf("a leave of a hub that is down: %+v", changes)
	}
	hub3.Locked(func(h *hubpooltest.Hub) {
		if h.StandbyLeaves != 0 {
			t.Fatal("left without a drain")
		}
	})
}

package hubpool

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

func readFileIn(dir, name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, name)) }

// Review R-4: a leave that fails keeps the hub subscribed, is recorded in leaving.json and is
// retried until it succeeds; then the subscription ends and the file goes.
func TestFailedLeaveIsRetriedAndStaysSubscribed(t *testing.T) {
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
	v := attach(t, p, id)
	ctl := v.(nodesvc.StandbyControl)
	hub2 := f.hubs["hub2.test"]
	eventually(t, "the standby at hub2", func() bool { return hub2.Ch.Subscribed(id.AID()) })
	// The leave is refused (the hub answers 503 to the drain).
	hub2.Locked(func(h *hubpooltest.Hub) { h.Down = true })
	id.setStandbys(false, "https://hub3.test")
	changes := ctl.ApplyStandbys(context.Background())
	var left *nodesvc.StandbyChange
	for i := range changes {
		if changes[i].Action == "left" {
			left = &changes[i]
		}
	}
	if left == nil || left.Error == "" {
		t.Fatalf("changes %+v: the leave should have failed", changes)
	}
	p.mu.Lock()
	m := p.members["default"]
	p.mu.Unlock()
	if keys := m.registeredStandbyKeys(); len(keys) != 2 {
		t.Fatalf("subscribed standbys %v: the hub a leave is owed to was dropped", keys)
	}
	if _, err := readFileIn(id.dir, leavingFile); err != nil {
		t.Fatalf("leaving.json: %v", err)
	}
	// The hub comes back: the leave is retried, succeeds, and the subscription ends.
	hub2.Locked(func(h *hubpooltest.Hub) { h.Down = false })
	eventually(t, "the leave retried", func() bool {
		var n int
		hub2.Locked(func(h *hubpooltest.Hub) { n = h.StandbyLeaves })
		return n >= 1
	})
	eventually(t, "unsubscribed at hub2", func() bool { return !hub2.Ch.Subscribed(id.AID()) })
	eventually(t, "leaving.json removed", func() bool {
		_, err := readFileIn(id.dir, leavingFile)
		return err != nil
	})
}

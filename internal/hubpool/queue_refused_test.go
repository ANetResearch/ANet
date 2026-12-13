package hubpool

import (
	"bytes"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// Review R-3: a revocation the standby refuses does not hold back what is queued behind it.
func TestRefusedRevocationDoesNotBlockTheQueue(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	o := fastQueues(f.options())
	o.Timing.QueueSteps = []time.Duration{20 * time.Millisecond, time.Hour}
	p := startPool(t, o, true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	v := attach(t, p, id)
	sb := f.hubs["hub2.test"]
	eventually(t, "the standby", func() bool { return sb.Ch.Subscribed(id.AID()) })
	sb.Locked(func(h *hubpooltest.Hub) { h.RevokeStatus = 403 })
	capID := bytes.Repeat([]byte{5}, 16)
	if err := v.Publish(nodesvc.Publication{Kind: nodesvc.PublishRevocations, CapIDs: [][]byte{capID}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the refusal", func() bool { return p.cnt.get(cntQueueRevokeRefused) >= 1 })
	if err := v.Publish(nodesvc.Publication{Kind: nodesvc.PublishKeys, Body: []byte(`{"k":1}`)}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the key set behind the refused revocation", func() bool {
		var n int
		sb.Locked(func(h *hubpooltest.Hub) { n = h.KeyPosts })
		return n >= 1
	})
	if !v.RevocationPending(sb.HubAID(), capID) {
		t.Fatal("the refused revocation is no longer pending")
	}
}

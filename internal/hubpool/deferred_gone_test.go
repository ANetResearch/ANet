package hubpool

import (
	"testing"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// Review R-2: a deferred row that the hub no longer offers (gone, SR-23) is forgotten after two
// redo rounds that miss it: it is released and holds the cursor no longer. On the push channel
// a hub that holds no row after the redo's after sends nothing, so the verdict comes at the next
// redo.
func TestGoneDeferredRowIsForgotten(t *testing.T) {
	for _, push := range []bool{true, false} {
		name := "push"
		if !push {
			name = "longpoll"
		}
		t.Run(name, func(t *testing.T) {
			h := newTestHub(t)
			id := newFakeID(t, "default", h.url, h.HubAID())
			h.Register(id.c.KEL())
			id.decide = func(nodesvc.MailItem) nodesvc.MailDecision { return nodesvc.MailDecision{Verdict: nodesvc.MailDefer} }
			p := startPool(t, Options{}, push)
			attach(t, p, id)
			if push {
				eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
			}
			rid := h.Enqueue(id.AID(), []byte("env-1"), nil, nil)
			eventually(t, "the row deferred", func() bool {
				id.mu.Lock()
				defer id.mu.Unlock()
				return id.held[rid]
			})
			eventually(t, "offered again by a redo", func() bool { return len(id.mailIDs()) >= 2 })
			h.Ack(id.AID(), []hubpooltest.AckItem{{ID: rid}}) // the row is gone at the hub
			eventually(t, "the gone row released", func() bool {
				id.mu.Lock()
				defer id.mu.Unlock()
				return !id.held[rid] && len(id.released) > 0 && id.released[len(id.released)-1] == rid
			})
			if p.cnt.get(cntDeferredGone) != 1 {
				t.Fatalf("%s = %d", cntDeferredGone, p.cnt.get(cntDeferredGone))
			}
		})
	}
}

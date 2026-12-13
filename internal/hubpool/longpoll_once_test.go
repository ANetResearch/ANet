package hubpool

import (
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
)

// Review R-1: sub_limit after a refused sub (whose fallback long poll already runs) starts no
// second long poll: two loops for one AID would end each other's wait in turn.
func TestSubLimitAfterFallbackKeepsOneLongPoll(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	h.Ch.Locked(func(c *hubChannels) { c.SubErr[id.AID()] = "bad_authority" })
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "the fallback", func() bool { return p.cnt.get(cntPushSubFallback) == 1 })
	errs := h.Ch.Count(func(c *hubChannels) int { return c.SubErrs })
	h.Ch.Locked(func(c *hubChannels) { c.SubErr[id.AID()] = "sub_limit" })
	eventually(t, "a sub_limit answer", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.SubErrs }) > errs })
	time.Sleep(100 * time.Millisecond)
	var before int
	h.Locked(func(h *hubpooltest.Hub) { before = h.WaitPolls })
	time.Sleep(time.Second)
	var n int
	h.Locked(func(h *hubpooltest.Hub) { n = h.WaitPolls - before })
	// One loop waits 300 ms per poll: about 3 in a second. Two loops end each other's wait.
	if n > 8 {
		t.Fatalf("%d long polls in a second: more than one loop polls for the identity", n)
	}
	h.Enqueue(id.AID(), []byte("env-1"), nil, nil)
	eventually(t, "delivered by long poll", func() bool { return len(id.mailIDs()) == 1 })
}

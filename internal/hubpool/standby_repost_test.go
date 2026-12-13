package hubpool

import (
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
)

// Review S-1: a re-post after a key event is sent only when the key history differs from the one
// of the last accepted registration, and notices clear the re-post's back-off at most once a
// minute.
func TestRepostOnlyForANewTip(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, fastQueues(f.options()), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	attach(t, p, id)
	sb := f.hubs["hub2.test"]
	eventually(t, "the standby", func() bool { return sb.Ch.Subscribed(id.AID()) })
	posts := func() int {
		var n int
		sb.Locked(func(h *hubpooltest.Hub) { n = h.StandbyPosts })
		return n
	}
	p.mu.Lock()
	m := p.members["default"]
	p.mu.Unlock()
	before := posts()
	// A key event that leaves the key history as the standby holds it: no post.
	m.repostAfterKeyEvent()
	eventually(t, "the re-post settled", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, st := range m.sbState {
			if st.repost {
				return false
			}
		}
		return true
	})
	if posts() != before {
		t.Fatal("a re-post with the key history the standby holds was sent")
	}
	// The standby refuses re-posts of a new tip: notices clear the back-off once a minute only.
	sb.Locked(func(h *hubpooltest.Hub) { h.StandbyStatus = 503 })
	id.mu.Lock()
	id.material.KEL = append(append([]byte(nil), id.material.KEL...), ' ')
	id.mu.Unlock()
	m.repostAfterKeyEvent()
	eventually(t, "the first refused re-post", func() bool { return posts() > before })
	after := posts()
	for i := 0; i < 20; i++ {
		m.noticeHanded()
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	// The queue steps (20-80 ms) still retry; what must not happen is one post per notice.
	if n := posts() - after; n > 12 {
		t.Fatalf("%d posts after 20 notices: notices drive registrations", n)
	}
}

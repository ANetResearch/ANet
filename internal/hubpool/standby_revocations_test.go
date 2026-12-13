package hubpool

import (
	"bytes"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
)

// revokedAt counts how often hub h took capID.
func revokedAt(h *hubpooltest.Hub, capID []byte) int {
	n := 0
	h.Locked(func(h *hubpooltest.Hub) {
		for _, s := range h.RevokedIDs {
			if s == hubapi.B64(capID) {
				n++
			}
		}
	})
	return n
}

// Review N-1: a standby registered after a revocation receives it. The live revocations are
// queued for a standby after its first accepted registration, before its subscription starts (so
// the step-0 refusal covers its first row), and again after a registration that follows a gap:
// the standby lost the row (unknown_aid), or the row's expiry had passed.
func TestStandbyRegisteredAfterARevocationReceivesIt(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, fastQueues(f.options()), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	capID := bytes.Repeat([]byte{7}, 16)
	id.live = [][]byte{capID} // revoked before the standby existed
	attach(t, p, id)
	sb := f.hubs["hub2.test"]
	eventually(t, "the revocation at the new standby", func() bool { return revokedAt(sb, capID) == 1 })
	eventually(t, "the standby subscribed", func() bool { return sb.Ch.Subscribed(id.AID()) })

	// A gap: the standby deleted the row; the registration after it sends the revocation again.
	sb.DropStandby(id.AID())
	eventually(t, "the revocation after the re-registration", func() bool { return revokedAt(sb, capID) == 2 })
	eventually(t, "subscribed again", func() bool { return sb.Ch.Subscribed(id.AID()) })

	// A gap: the row's expiry had passed before the re-post.
	p.mu.Lock()
	m := p.members["default"]
	p.mu.Unlock()
	key := mustKey(t, "https://hub2.test")
	m.mu.Lock()
	st := m.sbState[key]
	st.rowExp = time.Now().Add(-time.Minute)
	m.mu.Unlock()
	if err := m.registerStandby(standbyHub{key: key, aid: sb.HubAID()}, st, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the revocation after an expired row", func() bool { return revokedAt(sb, capID) == 3 })
	// A re-post within the row's life sends none.
	if err := m.registerStandby(standbyHub{key: key, aid: sb.HubAID()}, st, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := revokedAt(sb, capID); n != 3 {
		t.Fatalf("a re-post without a gap sent the revocations again (%d)", n)
	}
	if n := p.cnt.get(cntStandbyLiveRevoke); n != 3 {
		t.Fatalf("%s = %d, want 3", cntStandbyLiveRevoke, n)
	}
}

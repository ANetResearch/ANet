package hubpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/identity/identitytest"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// fastQueues shortens the queue retries.
func fastQueues(o Options) Options {
	if o.Timing.BackoffSteps == nil {
		o.Timing = fastTiming()
	}
	o.Timing.QueueSteps = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	return o
}

// Review M-1: a standby that refuses a revocation with a 4xx does not end the step-0 refusal: the
// revocation stays pending, is recorded for anet doctor and retried; it clears only when the hub
// accepts it.
func TestRefusedRevocationStaysPending(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, fastQueues(f.options()), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	v := attach(t, p, id)
	sb := f.hubs["hub2.test"]
	eventually(t, "the standby", func() bool { return sb.Ch.Subscribed(id.AID()) })
	for _, status := range []int{400, 403, 409} {
		sb.Locked(func(h *hubpooltest.Hub) { h.RevokeStatus = status })
		capID := []byte(fmt.Sprintf("cap-%d-0123456789", status))[:16]
		if err := v.Publish(nodesvc.Publication{Kind: nodesvc.PublishRevocations, CapIDs: [][]byte{capID}}); err != nil {
			t.Fatal(err)
		}
		n := p.cnt.get(cntQueueRevokeRefused)
		eventually(t, "a refusal", func() bool { return p.cnt.get(cntQueueRevokeRefused) >= n+2 })
		if !v.RevocationPending(sb.HubAID(), capID) {
			t.Fatalf("a %d refusal ended the pending revocation", status)
		}
	}
	refused, err := QueueRefusals(id.dir)
	if err != nil || refused[sb.HubAID()] == "" {
		t.Fatalf("QueueRefusals %v %v", refused, err)
	}
	sb.Locked(func(h *hubpooltest.Hub) { h.RevokeStatus = 0 })
	eventually(t, "confirmed", func() bool {
		var n int
		sb.Locked(func(h *hubpooltest.Hub) { n = len(h.RevokedIDs) })
		return n == 3
	})
	eventually(t, "nothing pending", func() bool {
		r, _ := QueueRefusals(id.dir)
		return len(r) == 0
	})
}

// Review M-2: queues persisted for a standby survive a start without a usable roster (first
// start, raised key epoch, expired roster) and still answer revocationPending.
func TestQueuesSurviveAStartWithoutRoster(t *testing.T) {
	hubSelf, _ := identitytest.Hub()
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	capID := bytes.Repeat([]byte{9}, 16)
	b, _ := json.Marshal(queueFile{V: 1, Hub: hubSelf.AID(), Items: []queueItem{{Kind: uint8(nodesvc.PublishRevocations), CapIDs: [][]byte{capID}, Added: 1}}})
	path := filepath.Join(id.dir, hubSelf.AID()+".json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	p := startPool(t, fastQueues(Options{}), true)
	v := attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	time.Sleep(300 * time.Millisecond) // several member steps
	if _, err := os.Stat(path); err != nil {
		t.Fatal("the queue file was removed without a usable roster")
	}
	if !v.RevocationPending(hubSelf.AID(), capID) {
		t.Fatal("the revocation is no longer pending")
	}
}

// Review L-7: revocations beyond 1,000 ids go into a further item, every id stays pending until
// sent, and a full queue is an error for the caller.
func TestRevocationQueueOverflow(t *testing.T) {
	q := &queue{}
	var ids [][]byte
	for i := 0; i < 1500; i++ {
		ids = append(ids, []byte(fmt.Sprintf("%016d", i)))
	}
	if err := q.add(nodesvc.Publication{Kind: nodesvc.PublishRevocations, CapIDs: ids}, 1); err != nil {
		t.Fatal(err)
	}
	if len(q.items) != 2 || len(q.items[0].CapIDs) != hubapi.MailboxRevokeMaxIDs || len(q.items[1].CapIDs) != 500 {
		t.Fatalf("items %d", len(q.items))
	}
	if !q.holdsRevocation(ids[1499]) {
		t.Fatal("the 1,500th id is not pending")
	}
	q.done(q.items[0])
	if len(q.items) != 1 || q.holdsRevocation(ids[0]) || !q.holdsRevocation(ids[1499]) {
		t.Fatal("done removed the wrong ids")
	}
	for i := 0; len(q.items) < maxQueueItems; i++ {
		q.items = append(q.items, queueItem{Kind: uint8(nodesvc.PublishKEL)})
	}
	if err := q.add(nodesvc.Publication{Kind: nodesvc.PublishKeys, Body: []byte("{}")}, 2); err != errQueueFull {
		t.Fatalf("a full queue answered %v", err)
	}
}

// Review L-1: a standby that refuses the registration receives no subscription for the identity;
// once it accepts one, the identity is subscribed there.
func TestStandbySubscribedOnlyAfterRegistration(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	sb := f.hubs["hub2.test"]
	sb.Locked(func(h *hubpooltest.Hub) { h.StandbyStatus = 507 })
	p := startPool(t, fastQueues(f.options()), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	attach(t, p, id)
	eventually(t, "refused registrations", func() bool {
		var n int
		sb.Locked(func(h *hubpooltest.Hub) { n = h.StandbyPosts })
		return n >= 2
	})
	for _, r := range sb.Requests() {
		if r.Path == "/v4/push" || r.Path == hubapi.RelayPollPath {
			t.Fatalf("%s at a standby that refused the registration", r.Path)
		}
	}
	sb.Locked(func(h *hubpooltest.Hub) { h.StandbyStatus = 0 })
	eventually(t, "the subscription after the registration", func() bool { return sb.Ch.Subscribed(id.AID()) })
}

// Review M-3: concurrent refreshes never store an older roster than one already accepted.
func TestConcurrentRefreshesNeverRollBack(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	p := startPool(t, f.options(), true)
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	maxSeen := uint64(1)
	var wg sync.WaitGroup
	for seq := uint64(2); seq <= 12; seq++ {
		mu.Lock()
		f.sign(seq)
		f.serve("hub1.test", nil, "")
		mu.Unlock()
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = p.Refresh(context.Background())
				s := p.Status().Roster.Seq
				mu.Lock()
				if s < maxSeen {
					t.Errorf("seq went back from %d to %d", maxSeen, s)
				}
				maxSeen = max(maxSeen, s)
				mu.Unlock()
			}()
		}
		wg.Wait()
	}
}

// Review L-2, L-3: an unreadable hubs.json is left as it is and no roster is fetched (the key
// state is not reset to the compiled keys); a raised key epoch also drops the token-key
// sightings of the discarded roster.
func TestBrokenHubsJSONFailsClosed(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	f.serve("hub1.test", []string{"hub2.test"}, "")
	f.serve("hub2.test", []string{"hub2.test"}, "")
	p := startPool(t, f.options(), true)
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	dir := p.cfg.Dir
	_ = p.Close(context.Background())
	// A raised epoch: no sightings survive.
	rs3, _ := loadRosterState(New(Options{FedKeys: f.options().FedKeys, Epoch: 2}), dir)
	for _, e := range rs3.log.Entries() {
		if len(e.Via) != 0 {
			t.Fatalf("a sighting of the discarded epoch survived: %+v", e)
		}
	}
	// A broken file.
	bdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(bdir, hubsFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := f.options()
	opts.Timing = fastTiming()
	p2 := New(opts)
	if err := p2.Start(context.Background(), nodesvc.HubPoolConfig{Dir: bdir, Push: true}); err != nil {
		t.Fatal(err)
	}
	defer p2.Close(context.Background())
	// The first pool's last requests (record fetches after its refresh) settle first.
	count := func() int { return len(f.hubs["hub1.test"].Requests()) + len(f.hubs["hub2.test"].Requests()) }
	before := count()
	for {
		time.Sleep(150 * time.Millisecond)
		if n := count(); n != before {
			before = n
			continue
		}
		break
	}
	if err := p2.Refresh(context.Background()); err == nil {
		t.Fatal("a refresh ran with an unreadable hubs.json")
	}
	time.Sleep(100 * time.Millisecond)
	if after := count(); after != before {
		t.Fatal("hubs were asked with an unreadable hubs.json")
	}
	_ = p2.Close(context.Background())
	if b, _ := os.ReadFile(filepath.Join(bdir, hubsFile)); string(b) != "{not json" {
		t.Fatal("the unreadable hubs.json was overwritten")
	}
}

// Review M-5: a hub that sends beyond its window (1,000 undecided items) is closed; an inline
// envelope above the hub's inline_max is a bad frame; answers above their route's limit are not
// read.
func TestHubWindowAndAnswerLimits(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	release := make(chan struct{})
	id.decide = func(nodesvc.MailItem) nodesvc.MailDecision {
		<-release
		return nodesvc.MailDecision{Verdict: nodesvc.MailAck}
	}
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	for i := 0; i < pushWindowItems+50; i++ {
		h.Enqueue(id.AID(), []byte{byte(i)}, nil, nil)
	}
	eventually(t, "the window enforced", func() bool { return p.cnt.get(cntPushWindow) >= 1 })
	close(release)

	h2 := newTestHub(t)
	h2.Ch.InlineMax = 8
	id2 := newFakeID(t, "default", h2.url, h2.HubAID())
	h2.Register(id2.c.KEL())
	p2 := startPool(t, Options{}, true)
	attach(t, p2, id2)
	eventually(t, "a subscription", func() bool { return h2.Ch.Subscribed(id2.AID()) })
	frame := `{"t":"mail","aid":"` + id2.AID() + `","items":[{"id":99,"at":1,"size":64,"env":"` + hubapi.B64(bytes.Repeat([]byte("x"), 64)) + `"}],"more":false}`
	var sent time.Time
	eventually(t, "the oversized inline envelope refused", func() bool {
		if p2.cnt.get(cntPushBadFrame) >= 1 {
			return true
		}
		if h2.Ch.Subscribed(id2.AID()) && time.Since(sent) > 500*time.Millisecond {
			sent = time.Now()
			h2.Ch.SendRaw(frame) // again if a reconnect took the first one
		}
		return false
	})
	if len(id2.mailIDs()) != 0 {
		t.Fatal("an envelope above inline_max reached the pipeline")
	}

	if answerLimit("/v4/hubs") != maxHubsAnswer || answerLimit(hubapi.RelayPollPath) != maxPollAnswer || answerLimit(hubapi.RelayAckPath) != maxSmallAnswer {
		t.Fatal("route limits")
	}
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), maxHubsAnswer+10))
	}))
	defer big.Close()
	c := newClients(nil, "anet/test", nil)
	if _, err := c.anonGet(context.Background(), big.URL, "/v4/hubs", nil); err != errAnswerTooLarge {
		t.Fatalf("a 2 MiB+ /v4/hubs answer: %v", err)
	}
}

// Review M-4: Detach closes the identity's watches one by one over the spread and ends its
// subscription only after the last one.
func TestDetachSpreadsWatchesBeforeUnsub(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	opts := Options{Timing: fastTiming()}
	opts.Timing.WatchSpread = 600 * time.Millisecond
	p := startPool(t, opts, true)
	v := attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	rcpt, _ := identitytest.Agent()
	for i := 0; i < 4; i++ {
		rid, handle := bytes.Repeat([]byte{byte(40 + i)}, 16), bytes.Repeat([]byte{byte(50 + i)}, 16)
		h.Enqueue(rcpt.AID(), []byte("env"), rid, handle)
		w, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url,
			Items: []nodesvc.WatchItem{{RID: hubapi.B64(rid), Handle: hubapi.B64(handle)}}})
		if err != nil {
			t.Fatal(err)
		}
		<-w.Status()
	}
	p.Detach("default")
	if _, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url,
		Items: []nodesvc.WatchItem{{RID: hubapi.B64(bytes.Repeat([]byte{1}, 16)), Handle: hubapi.B64(bytes.Repeat([]byte{2}, 16))}}}); err == nil {
		t.Fatal("a watch opened for a leaving identity")
	}
	eventually(t, "the subscription ended", func() bool { return !h.Ch.Subscribed(id.AID()) && h.Ch.Conns() == 0 })
	eventually(t, "every watch close recorded", func() bool {
		n := 0
		for _, e := range h.Ch.EventLog() {
			if e.Kind == "watch-closed" {
				n++
			}
		}
		return n == 4
	})
	var closes []time.Time
	var end time.Time
	for _, e := range h.Ch.EventLog() {
		switch e.Kind {
		case "watch-closed":
			closes = append(closes, e.At)
		case "unsub", "push-closed":
			if end.IsZero() {
				end = e.At
			}
		}
	}
	if len(closes) != 4 || end.IsZero() {
		t.Fatalf("events: %d watch closes, end %v", len(closes), end)
	}
	first, last := closes[0], closes[0]
	for _, c := range closes {
		if c.After(end.Add(50 * time.Millisecond)) {
			// (The fake records a close when its handler returns, a moment after the
			// handshake the pool waits for.)
			t.Fatal("a watch closed after the subscription ended")
		}
		if c.Before(first) {
			first = c
		}
		if c.After(last) {
			last = c
		}
	}
	if last.Sub(first) < 20*time.Millisecond {
		t.Fatalf("the watches closed within %s: not spread", last.Sub(first))
	}
}

// Review L-4: at a hub outside the roster, an identity whose join pin differs from the hub's pin
// is not subscribed and signs nothing there. Review L-6: a pin change under an open connection
// ends it and subscribes again under the new AID.
func TestPinConflictsAndPinChange(t *testing.T) {
	h := newTestHub(t)
	a := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(a.c.KEL())
	other, _ := identitytest.Hub()
	b := newFakeID(t, "beta", h.url, other.AID())
	h.Register(b.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, a)
	eventually(t, "a subscribed", func() bool { return h.Ch.Subscribed(a.AID()) })
	attach(t, p, b)
	time.Sleep(200 * time.Millisecond)
	if h.Ch.Subscribed(b.AID()) {
		t.Fatal("an identity with another join pin was subscribed")
	}
	b.mu.Lock()
	signs := append([]string(nil), b.signs...)
	b.mu.Unlock()
	if len(signs) != 0 {
		t.Fatalf("the identity with another pin signed %v", signs)
	}
	// L-6: the hub's pin changes (as a roster change would): the connection ends and the
	// subscription starts again.
	p.Detach("beta")
	hb := p.hubByKey(mustKey(t, h.url))
	subs := h.Ch.Count(func(c *hubChannels) int { return c.Subs })
	hb.mu.Lock()
	hb.aid = other.AID() // the pin the connection was "made" under
	hb.mu.Unlock()
	hb.refreshPin() // back to the identity's pin: a change
	eventually(t, "a new subscription after the pin change", func() bool {
		return h.Ch.Count(func(c *hubChannels) int { return c.Subs }) > subs
	})
}

func mustKey(t *testing.T, u string) string {
	t.Helper()
	k, err := hubKey(u)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Review L-8: a large row the poll does not return is deferred, never acknowledged.
func TestLargeRowNotReturnedIsDeferred(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	acks := h.Ch.Count(func(c *hubChannels) int { return c.Acks })
	frame := `{"t":"mail","aid":"` + id.AID() + `","items":[{"id":77,"at":1,"size":5000000}],"more":false}`
	var sent time.Time
	eventually(t, "the announced row looked for", func() bool {
		if p.cnt.get(cntPushLargeGone) >= 1 {
			return true
		}
		if h.Ch.Subscribed(id.AID()) && time.Since(sent) > 500*time.Millisecond {
			sent = time.Now()
			h.Ch.SendRaw(frame) // again if a reconnect took the first one
		}
		return false
	})
	eventually(t, "the row deferred", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.Defers }) >= 1 })
	if n := h.Ch.Count(func(c *hubChannels) int { return c.Acks }); n != acks {
		t.Fatal("a row the poll did not return was acknowledged")
	}
}

// A hub that refuses the subscription (here bad_authority, as a hub without its public URL does)
// does not stop delivery: the identity's mail is fetched by long poll until a sub is accepted.
func TestRefusedSubscriptionFallsBackToLongPoll(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	h.Ch.Locked(func(c *hubChannels) { c.SubErr[id.AID()] = "bad_authority" })
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "the fallback", func() bool { return p.cnt.get(cntPushSubFallback) == 1 })
	h.Enqueue(id.AID(), []byte("env-1"), nil, nil)
	eventually(t, "delivered by long poll", func() bool { return len(id.mailIDs()) == 1 && len(h.Pending(id.AID())) == 0 })
	h.Ch.Locked(func(c *hubChannels) { delete(c.SubErr, id.AID()) })
	eventually(t, "subscribed once accepted", func() bool { return h.Ch.Subscribed(id.AID()) })
	h.Enqueue(id.AID(), []byte("env-2"), nil, nil)
	eventually(t, "delivered", func() bool { return len(id.mailIDs()) == 2 })
}

// (rev 5, 3.3.4) A standby answers kel:push with unknown_aid for an AID not registered there,
// also when it took the extension: the queued KEL is done, not refused, and the registration is
// posted again, once the witness has a notice about the new tip, to confirm the extension.
func TestKELPushUnknownAIDIsDoneAndRegistrationReposted(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, fastQueues(f.options()), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	v := attach(t, p, id)
	sb := f.hubs["hub2.test"]
	eventually(t, "the standby", func() bool { return sb.Ch.Subscribed(id.AID()) })
	posts := func() int {
		var n int
		sb.Locked(func(h *hubpooltest.Hub) { n = h.StandbyPosts })
		return n
	}
	before := posts()
	// The key event: the standby holds an older key history than the tip (review S-1 re-posts
	// only then), and until the witness gives a notice about the new tip no registration goes.
	p.mu.Lock()
	m := p.members["default"]
	p.mu.Unlock()
	m.mu.Lock()
	for _, st := range m.sbState {
		st.postedKEL = [32]byte{1}
	}
	m.mu.Unlock()
	id.mu.Lock()
	id.materialErr = errors.New("no notice about the tip yet")
	id.mu.Unlock()
	body, _ := json.Marshal(hubapi.KELPushRequest{AID: id.AID(), KEL: hubapi.B64(id.material.KEL)})
	done, dropped := p.cnt.get(cntQueueDone), p.cnt.get(cntQueueDropped)
	if err := v.Publish(nodesvc.Publication{Kind: nodesvc.PublishKEL, Body: body}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the KEL push done", func() bool { return p.cnt.get(cntQueueDone) > done })
	if p.cnt.get(cntQueueDropped) != dropped {
		t.Fatal("unknown_aid from kel:push was counted as a refusal")
	}
	sb.Locked(func(h *hubpooltest.Hub) {
		if h.KELPushes == 0 {
			t.Fatal("no KEL push reached the standby")
		}
	})
	time.Sleep(150 * time.Millisecond)
	if posts() != before {
		t.Fatal("a registration went without a notice about the new tip")
	}
	id.mu.Lock()
	id.materialErr = nil
	id.mu.Unlock()
	eventually(t, "the registration re-posted", func() bool { return posts() > before && p.cnt.get(cntStandbyRepost) >= 1 })
}

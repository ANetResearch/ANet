package hubpool

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/identity/identitytest"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// A watch answers at once with the row's state, pushes done with the dack when the recipient
// acknowledges, takes got, and is closed 4000 by the hub when everything is final and confirmed.
func TestWatchDoneAndGot(t *testing.T) {
	h := newTestHub(t)
	sender := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(sender.c.KEL())
	rcpt, _ := identitytest.Agent()
	p := startPool(t, Options{}, true)
	v := attach(t, p, sender)
	rid, handle, dack := bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16), bytes.Repeat([]byte{3}, 80)
	id := h.Enqueue(rcpt.AID(), []byte("env"), rid, handle)
	w, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url,
		Items: []nodesvc.WatchItem{{RID: hubapi.B64(rid), Handle: hubapi.B64(handle)}}, Deadline: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	first := <-w.Status()
	if len(first) != 1 || first[0].State != "queued" {
		t.Fatalf("first status %+v", first)
	}
	h.Ack(rcpt.AID(), []hubpooltest.AckItem{{ID: id, Handle: handle, DAck: dack}})
	h.Ch.PokeWatches()
	done := <-w.Status()
	if len(done) != 1 || done[0].State != "done" || done[0].DAck != hubapi.B64(dack) {
		t.Fatalf("done status %+v", done)
	}
	w.Got([]string{done[0].RID})
	for range w.Status() {
	}
	if e := w.End(); e.Code != 4000 || e.Fallback {
		t.Fatalf("end %+v, want 4000 without fallback", e)
	}
	if h.Ch.Count(func(c *hubChannels) int { return c.Gots }) != 1 {
		t.Fatal("got not received")
	}
	// The watch went on the anonymous side: no identity header on its upgrade.
	for _, r := range h.Requests() {
		if r.Path == "/v4/watch" {
			for _, hd := range []string{"X-Anet-Aid", "X-Anet-Sig", "X-Anet-Ts", "X-Anet-Seq"} {
				if r.Header.Get(hd) != "" {
					t.Fatalf("the watch upgrade carried %s", hd)
				}
			}
		}
	}
}

// A watch whose first via_hub ask failed is closed 4503 by the hub without a status: the node
// falls back to /relay/status (rev 5). A refused upgrade is a fallback too.
func TestWatch4503IsFallback(t *testing.T) {
	h := newTestHub(t)
	sender := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(sender.c.KEL())
	p := startPool(t, Options{}, true)
	v := attach(t, p, sender)
	h.Ch.SetWatchFail(4503)
	item := []nodesvc.WatchItem{{RID: hubapi.B64(bytes.Repeat([]byte{1}, 16)), Handle: hubapi.B64(bytes.Repeat([]byte{2}, 16))}}
	w, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url, Items: item})
	if err != nil {
		t.Fatal(err)
	}
	for st := range w.Status() {
		t.Fatalf("a status %+v on a watch that failed its first ask", st)
	}
	if e := w.End(); e.Code != 4503 || !e.Fallback {
		t.Fatalf("end %+v, want 4503 with fallback", e)
	}
	h.Ch.SetWatchFail(0)
	h.Ch.Count(func(c *hubChannels) int { c.RefuseStatus, c.RefuseReason = 503, "overloaded"; return 0 })
	if _, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url, Items: item}); err == nil {
		t.Fatal("a refused watch upgrade opened a watch")
	}
	if p.cnt.get(cntWatchRefused) < 2 {
		t.Fatalf("watch-refused %d", p.cnt.get(cntWatchRefused))
	}
}

// The node closes a watch at its deadline (15 minutes after the hand-over), with 1000 and no
// fallback; the engine then follows its schedule.
func TestWatchDeadline(t *testing.T) {
	h := newTestHub(t)
	sender := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(sender.c.KEL())
	p := startPool(t, Options{}, true)
	v := attach(t, p, sender)
	rid, handle := bytes.Repeat([]byte{5}, 16), bytes.Repeat([]byte{6}, 16)
	rcpt, _ := identitytest.Agent()
	h.Enqueue(rcpt.AID(), []byte("env"), rid, handle)
	w, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url,
		Items: []nodesvc.WatchItem{{RID: hubapi.B64(rid), Handle: hubapi.B64(handle)}}, Deadline: time.Now().Add(200 * time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	for range w.Status() {
	}
	if e := w.End(); e.Fallback || (e.Code != 1000 && e.Code != 0) {
		t.Fatalf("end %+v", e)
	}
}

// Close spreads the watches' closes over the spread and then closes the push connections.
func TestCloseSpreadsWatchCloses(t *testing.T) {
	h := newTestHub(t)
	sender := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(sender.c.KEL())
	opts := Options{Timing: fastTiming()}
	opts.Timing.WatchSpread = 300 * time.Millisecond
	p := startPool(t, opts, true)
	v := attach(t, p, sender)
	rcpt, _ := identitytest.Agent()
	var ws []nodesvc.Watch
	for i := 0; i < 4; i++ {
		rid, handle := bytes.Repeat([]byte{byte(10 + i)}, 16), bytes.Repeat([]byte{byte(20 + i)}, 16)
		h.Enqueue(rcpt.AID(), []byte("env"), rid, handle)
		w, err := v.Watch(context.Background(), nodesvc.WatchRequest{Hub: h.url,
			Items: []nodesvc.WatchItem{{RID: hubapi.B64(rid), Handle: hubapi.B64(handle)}}})
		if err != nil {
			t.Fatal(err)
		}
		<-w.Status()
		ws = append(ws, w)
	}
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(sender.AID()) })
	start := time.Now()
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("close took %s", el)
	}
	for _, w := range ws {
		for range w.Status() {
		}
	}
	eventually(t, "every watch closed", func() bool { return h.Ch.Watches() == 0 })
	_ = strings.TrimSpace
}

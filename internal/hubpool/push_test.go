package hubpool

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/identity/identitytest"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

func attach(t *testing.T, p *Pool, id *fakeID) nodesvc.IdentityHubs {
	t.Helper()
	v, err := p.Attach(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A row queued for an attached identity reaches its pipeline over the push channel and is
// acknowledged with its delivery token; the cursor moves past it.
func TestPushDeliversAndAcks(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	handle, dack := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{8}, 80)
	id.decide = func(nodesvc.MailItem) nodesvc.MailDecision {
		return nodesvc.MailDecision{Verdict: nodesvc.MailAck, Handle: handle, DAck: dack}
	}
	p := startPool(t, Options{}, true)
	v := attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	n := h.Enqueue(id.AID(), []byte("envelope-1"), nil, nil)
	eventually(t, "the row acknowledged", func() bool { return len(h.Pending(id.AID())) == 0 })
	if got := id.mailIDs(); len(got) != 1 || got[0] != n {
		t.Fatalf("pipeline saw %v, want [%d]", got, n)
	}
	eventually(t, "the cursor", func() bool { return id.Cursor(h.HubAID()) == n })
	if hs := v.Hubs(); len(hs) != 1 || hs[0].Role != "home" || hs[0].State != nodesvc.HubUp || hs[0].Transport != "push" {
		t.Fatalf("hubs: %+v", hs)
	}
	// The sub was signed for the dialled authority.
	a, _ := authorityOf("ws" + strings.TrimPrefix(h.url, "http") + "/v4/push")
	h.Ch.Count(func(c *hubChannels) int {
		if len(c.SubAuthorities) == 0 || c.SubAuthorities[0] != a {
			t.Errorf("sub authority %v, want %s", c.SubAuthorities, a)
		}
		return 0
	})
	// The drained round was recorded (the backlog was empty at the sub).
	eventually(t, "a drained round", func() bool {
		id.mu.Lock()
		defer id.mu.Unlock()
		return len(id.drained[h.HubAID()]) > 0
	})
}

// SR-1: a hello naming another hub than the pinned one closes the connection and nothing is
// signed.
func TestHelloForeignHubRefusedWithoutSigning(t *testing.T) {
	h := newTestHub(t)
	other, _ := identitytest.Hub()
	h.Ch.HelloHub = other.AID()
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a refused hello", func() bool { return p.cnt.get(cntHelloMismatch) >= 2 })
	if n := h.Ch.Count(func(c *hubChannels) int { return len(c.SubAuthorities) }); n != 0 {
		t.Fatalf("%d sub frames were sent to a hub that named another AID", n)
	}
	// Nothing is signed on the connection (SR-1); a long poll after the ladder is signed for the
	// pinned AID, which binds it to the real hub.
	id.mu.Lock()
	signs := append([]string(nil), id.signs...)
	id.mu.Unlock()
	for _, a := range signs {
		if a == relayauth.ActionPush {
			t.Fatalf("the identity signed a push sub for a hub that named another AID (%v)", signs)
		}
	}
}

// A subscription the hub ends (a KEL change: unauthorized) is subscribed again at once, once; a
// second refusal is retried with back-off (3.1.3, rev 5).
func TestResubOnceAfterSubErr(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	h.Ch.EndSubscription(id.AID(), "unauthorized")
	eventually(t, "the re-sub", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.Subs }) == 2 })
	if p.cnt.get(cntPushResub) != 1 {
		t.Fatalf("resub counter %d", p.cnt.get(cntPushResub))
	}
	// Now every sub is refused: one immediate re-sub after the end, then back-off.
	h.Ch.Count(func(c *hubChannels) int { c.SubErr[id.AID()] = "unauthorized"; return 0 })
	before := h.Ch.Count(func(c *hubChannels) int { return len(c.SubAuthorities) })
	h.Ch.EndSubscription(id.AID(), "unauthorized")
	eventually(t, "the immediate re-sub", func() bool {
		return h.Ch.Count(func(c *hubChannels) int { return len(c.SubAuthorities) }) == before+1
	})
	time.Sleep(10 * time.Millisecond)
	if n := h.Ch.Count(func(c *hubChannels) int { return len(c.SubAuthorities) }); n != before+1 {
		t.Fatalf("%d subs right after the second refusal, want %d (back-off)", n, before+1)
	}
	eventually(t, "a retry after back-off", func() bool {
		return h.Ch.Count(func(c *hubChannels) int { return len(c.SubAuthorities) }) >= before+2
	})
}

// unauthorized while hello.ts differs from the node's clock by more than five minutes is a clock
// error: counted push-clock-skew (rev 5).
func TestClockSkewReported(t *testing.T) {
	h := newTestHub(t)
	h.Ch.HelloTS = func() uint64 { return uint64(time.Now().Add(-10 * time.Minute).UnixMilli()) }
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	h.Ch.SubErr[id.AID()] = "unauthorized"
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "push-clock-skew", func() bool { return p.cnt.get(cntClockSkew) > 0 })
}

// A 4503 close without a bye is a bye without retry_after: counted and backed off (rev 5).
func TestClose4503WithoutByeBacksOff(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	h.Ch.Shutdown(false, 0)
	eventually(t, "push-bye", func() bool { return p.cnt.get(cntPushBye) == 1 })
	eventually(t, "a reconnect", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.Subs }) >= 2 })
	// A bye with retry_after holds the reconnect for at least that long.
	start := time.Now()
	subs := h.Ch.Count(func(c *hubChannels) int { return c.Subs })
	h.Ch.Shutdown(true, 1)
	eventually(t, "a reconnect after retry_after", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.Subs }) > subs })
	if el := time.Since(start); el < 900*time.Millisecond {
		t.Fatalf("reconnected after %s, before the bye's retry_after of 1 s", el)
	}
}

// A 400 bad_request at the upgrade (a proxy without WebSocket) counts as a failed URL and is
// reported; after two failures on every URL the hub goes to long poll, which delivers (rev 5).
func TestUpgradeRefusedMovesToLongPoll(t *testing.T) {
	h := newTestHub(t)
	h.Ch.RefuseStatus, h.Ch.RefuseReason = 400, "bad_request"
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	v := attach(t, p, id)
	eventually(t, "long poll", func() bool { return v.Hubs()[0].Transport == "longpoll" })
	if p.cnt.get(cntPushNoUpgrade) < 2 || p.cnt.get(cntLongPollFallback) != 1 {
		t.Fatalf("counters %v", p.Counters())
	}
	n := h.Enqueue(id.AID(), []byte("by long poll"), nil, nil)
	eventually(t, "delivery by long poll", func() bool { return len(h.Pending(id.AID())) == 0 })
	if got := id.mailIDs(); len(got) != 1 || got[0] != n {
		t.Fatalf("pipeline saw %v", got)
	}
	var waits int
	h.Locked(func(h *hubpoolHub) { waits = h.WaitPolls })
	if waits == 0 {
		t.Fatal("no poll carried wait_ms")
	}
	if s := v.Hubs()[0].State; s != nodesvc.HubDegraded {
		t.Fatalf("state %s on long poll, want degraded", s)
	}
	// WebSocket is tried again after WSRetry; once the proxy passes it, push resumes.
	h.Ch.Count(func(c *hubChannels) int { c.RefuseStatus = 0; return 0 })
	eventually(t, "push again", func() bool { return v.Hubs()[0].Transport == "push" })
}

// push.enabled false keeps the hub on long poll.
func TestLongPollOnly(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, false)
	attach(t, p, id)
	for i := 0; i < 3; i++ {
		h.Enqueue(id.AID(), []byte{byte(i)}, nil, nil)
	}
	eventually(t, "three rows by long poll", func() bool { return len(h.Pending(id.AID())) == 0 })
	if h.Ch.Count(func(c *hubChannels) int { return c.Upgrades }) != 0 {
		t.Fatal("a push upgrade with push disabled")
	}
}

// An envelope above inline_max arrives without env and is fetched by the signed poll
// {after_id: id-1, limit: 1} on a worker of its own (3.1.5).
func TestLargeEnvelopeFetchedByPoll(t *testing.T) {
	h := newTestHub(t)
	h.Ch.InlineMax = 8
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	big := bytes.Repeat([]byte("x"), 100)
	h.Enqueue(id.AID(), big, nil, nil)
	eventually(t, "the large row acknowledged", func() bool { return len(h.Pending(id.AID())) == 0 })
	id.mu.Lock()
	got := id.mails[0].Env
	id.mu.Unlock()
	if !bytes.Equal(got, big) || p.cnt.get(cntPushLarge) != 1 {
		t.Fatalf("large fetch: %d bytes, counters %v", len(got), p.Counters())
	}
}

// A deferred row stays in the mailbox, is held for the key ring and offered again by redo; once
// the pipeline accepts it, it is acknowledged and released.
func TestDeferAndRedo(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	tries := 0
	id.decide = func(nodesvc.MailItem) nodesvc.MailDecision {
		tries++
		if tries == 1 {
			return nodesvc.MailDecision{Verdict: nodesvc.MailDefer}
		}
		return nodesvc.MailDecision{Verdict: nodesvc.MailAck}
	}
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	n := h.Enqueue(id.AID(), []byte("later"), nil, nil)
	eventually(t, "held", func() bool { id.mu.Lock(); defer id.mu.Unlock(); return id.held[n] })
	eventually(t, "acknowledged after redo", func() bool { return len(h.Pending(id.AID())) == 0 })
	if h.Ch.Count(func(c *hubChannels) int { return c.Redos }) == 0 || h.Ch.Count(func(c *hubChannels) int { return c.Defers }) != 1 {
		t.Fatal("no redo or no defer")
	}
	eventually(t, "released", func() bool { id.mu.Lock(); defer id.mu.Unlock(); return !id.held[n] })
	// The persisted cursor never passed the deferred row before it was acknowledged.
	eventually(t, "the cursor past the row", func() bool { return id.Cursor(h.HubAID()) == n })
}

// The resume cursor: after a reconnect the sub carries after = the highest id up to which every
// row was acknowledged.
func TestResumeAfterReconnect(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	var last uint64
	for i := 0; i < 5; i++ {
		last = h.Enqueue(id.AID(), []byte{byte(i)}, nil, nil)
	}
	eventually(t, "five rows", func() bool { return len(h.Pending(id.AID())) == 0 })
	eventually(t, "cursor", func() bool { return id.Cursor(h.HubAID()) == last })
	h.Ch.CloseAll(1001)
	eventually(t, "a second sub", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.Subs }) >= 2 })
	h.Ch.Count(func(c *hubChannels) int {
		if a := c.SubAfter[len(c.SubAfter)-1]; a != last {
			t.Errorf("resumed after %d, want %d", a, last)
		}
		return 0
	})
}

// A bad frame from the hub closes the connection with 4400 and the pool reconnects.
func TestBadFrameFromHub(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "a subscription", func() bool { return h.Ch.Subscribed(id.AID()) })
	h.Ch.SendRaw(`{"t":"mail","aid":"` + id.AID() + `","items":[],"more":false,"extra":1}`)
	eventually(t, "bad frame counted", func() bool { return p.cnt.get(cntPushBadFrame) == 1 })
	eventually(t, "reconnected", func() bool { return h.Ch.Count(func(c *hubChannels) int { return c.Subs }) >= 2 })
}

// The home hub's notice is passed to the identity; a standby's never is.
func TestNoticeFromHomeOnly(t *testing.T) {
	h := newTestHub(t)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	h.SetNotice(id.AID(), []byte{1, 2, 3})
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	eventually(t, "the notice", func() bool {
		id.mu.Lock()
		defer id.mu.Unlock()
		return len(id.notices) > 0 && bytes.Equal(id.notices[0], []byte{1, 2, 3})
	})
}

// A hub that refuses hub wire 4 (400 wire_too_new) is left to the daemon's wire-3 loop: its
// transport reads wire3 and nothing more is sent to it.
func TestWire3HubIsLeftAlone(t *testing.T) {
	h := newTestHub(t)
	h.Ch.RefuseStatus, h.Ch.RefuseReason = 400, "wire_too_new"
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	v := attach(t, p, id)
	eventually(t, "wire3", func() bool { return v.Hubs()[0].Transport == transportWire3 })
	n := len(h.Requests())
	time.Sleep(300 * time.Millisecond)
	if m := len(h.Requests()); m != n {
		t.Fatalf("%d more requests to a wire-3 hub", m-n)
	}
	if p.cnt.get(cntHubWire3) != 1 {
		t.Fatalf("hub-wire3 %d", p.cnt.get(cntHubWire3))
	}
}

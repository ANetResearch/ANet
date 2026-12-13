package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/hubpool"
	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// ---- the fake hub's push and watch channels (hub wire 4) ----

func (h *fakeHub) hPush(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	ch := h.push
	h.mu.Unlock()
	if ch == nil {
		fakeHubRefuse(w, http.StatusNotFound, "not_found", nil)
		return
	}
	ch.PushHandler().ServeHTTP(w, r)
}

func (h *fakeHub) hWatch(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	ch := h.push
	h.mu.Unlock()
	if ch == nil {
		fakeHubRefuse(w, http.StatusNotFound, "not_found", nil)
		return
	}
	ch.WatchHandler().ServeHTTP(w, r)
}

// notifyPushLocked tells the push channel that aid has a new row; the caller holds h.mu, so
// the channel reads it after the lock is released.
func (h *fakeHub) notifyPushLocked(aid string) {
	if ch := h.push; ch != nil {
		time.AfterFunc(0, func() { ch.Notify(aid) })
	}
}

// fakePushBackend is the fake's mailbox as the push and watch channels read it.
type fakePushBackend struct{ h *fakeHub }

func (b fakePushBackend) HubAID() string { return b.h.self.AID() }

func (b fakePushBackend) KEL(aid string) ([]identity.SignedEvent, bool, bool) {
	b.h.mu.Lock()
	a := b.h.agents[aid]
	b.h.mu.Unlock()
	if a == nil {
		return nil, false, false
	}
	kel, err := identity.UnmarshalKEL(a.kel)
	if err != nil {
		return nil, false, false
	}
	return kel, false, true
}

func (b fakePushBackend) Rows(aid string, after uint64, limit int) ([]hubpooltest.Row, bool) {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	var out []hubpooltest.Row
	for _, m := range b.h.mailbox {
		if m.toAID != aid || m.id < 0 || uint64(m.id) <= after {
			continue
		}
		if len(out) == limit {
			return out, true
		}
		var at uint64
		if t, err := time.Parse(time.RFC3339Nano, m.createdAt); err == nil {
			at = uint64(t.UnixMilli())
		}
		out = append(out, hubpooltest.Row{ID: uint64(m.id), At: at, Env: m.payload})
	}
	return out, false
}

func (b fakePushBackend) Ack(aid string, items []hubpooltest.AckItem) (int, int) {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	byID := map[int64]hubpooltest.AckItem{}
	for _, it := range items {
		if it.ID <= math.MaxInt64 {
			byID[int64(it.ID)] = it
		}
	}
	kept := b.h.mailbox[:0]
	acked, stored := 0, 0
	for _, m := range b.h.mailbox {
		if it, ok := byID[m.id]; ok && m.toAID == aid {
			acked++
			if it.Handle != nil {
				if b.h.relayDacks == nil {
					b.h.relayDacks = map[string]string{}
				}
				b.h.relayDacks[hubapi.B64(it.Handle)] = hubapi.B64(it.DAck)
				stored++
			}
			continue
		}
		kept = append(kept, m)
	}
	b.h.mailbox = kept
	return acked, stored
}

func (b fakePushBackend) Notice(aid string) ([]byte, string) {
	b.h.mu.Lock()
	n, ne := b.h.noticeForLocked(aid)
	b.h.mu.Unlock()
	if n == "" {
		return nil, ne
	}
	raw, err := hubapi.DecodeB64(n, -1)
	if err != nil {
		return nil, ""
	}
	return raw, ""
}

func (b fakePushBackend) Status(items []hubpooltest.StatusItem, _ string) []hubpooltest.StatusItem {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	out := make([]hubpooltest.StatusItem, len(items))
	for i, it := range items {
		out[i] = hubpooltest.StatusItem{RID: it.RID, Handle: it.Handle, State: "unknown"}
		if d, ok := b.h.relayDacks[hubapi.B64(it.Handle)]; ok {
			raw, _ := hubapi.DecodeB64(d, hubapi.DAckLen)
			out[i].State, out[i].DAck = "done", raw
			continue
		}
		for _, m := range b.h.mailbox {
			if string(m.rid) == string(it.RID) {
				out[i].State = "queued"
			}
		}
	}
	return out
}

func (b fakePushBackend) Got([][]byte) {}

func (b fakePushBackend) Floor(aid string, _ uint64, sig string) string {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	if b.h.sigSeen[aid+"|"+sig] {
		return "replayed"
	}
	b.h.sigSeen[aid+"|"+sig] = true
	return ""
}

// enableFakePush gives the fake behind srv the push and watch channels.
func enableFakePush(t testing.TB, srv *httptest.Server) *hubpooltest.Channels {
	t.Helper()
	h := fakeHubAt(t, srv.URL)
	ch := hubpooltest.NewChannels(fakePushBackend{h})
	u, _ := url.Parse(srv.URL)
	ch.AllowAuthority(u.Host)
	h.mu.Lock()
	h.push = ch
	h.mu.Unlock()
	return ch
}

// ---- a node host with a hub pool ----

// poolHost is the node as a test identity sees it: a real hub pool, no peer stack.
type poolHost struct {
	name string
	pool nodesvc.HubPool
}

func (p *poolHost) Name() string                                { return p.name }
func (p *poolHost) Hubs() nodesvc.HubPool                       { return p.pool }
func (p *poolHost) Peer() nodesvc.PeerStack                     { return nil }
func (p *poolHost) AttachPeer(nodesvc.PeerIdentity)             {}
func (p *poolHost) DetachPeer()                                 {}
func (p *poolHost) PeerAdmissionChanged()                       {}
func (p *poolHost) Summary(context.Context) nodesvc.NodeSummary { return nodesvc.NodeSummary{} }

// loopbackDial dials loopback addresses only: a test pool reaches no other host.
func loopbackDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("test dialer: only loopback addresses are dialled")
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// startTestPool starts a hub pool for a test node: no federation key (no roster is fetched),
// loopback only, short intervals.
func startTestPool(t testing.TB) *hubpool.Pool {
	t.Helper()
	tm := hubpool.Timing{BackoffSteps: []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond},
		AckDelay: 20 * time.Millisecond, RedoEvery: 300 * time.Millisecond, DrainEvery: 100 * time.Millisecond,
		LongPollWait: 500 * time.Millisecond, WSRetry: 2 * time.Second, HealthWindow: time.Second}
	p := hubpool.New(hubpool.Options{Seeds: []string{"http://127.0.0.1:1"}, DialContext: loopbackDial, Timing: tm})
	if err := p.Start(context.Background(), nodesvc.HubPoolConfig{Dir: t.TempDir(), Push: true, UserAgent: "anet/test",
		Logf: t.Logf}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Close(ctx)
	})
	return p
}

// buildPoolDaemon is buildTestDaemon for an identity hosted by a node with pool: its relay loop
// is left to run, so that it attaches to the pool.
func buildPoolDaemon(t testing.TB, hubURL string, pool nodesvc.HubPool) *Daemon {
	t.Helper()
	root := t.TempDir()
	writeTestConfig(t, root, map[string]any{"control_addr": "127.0.0.1:0", "hub_url": hubURL})
	self, err := identity.InceptAgent(uint64(time.Now().Add(-24 * time.Hour).UnixMilli()))
	if err != nil {
		t.Fatal(err)
	}
	if err := saveIdentity(NewLayout(root), self); err != nil {
		t.Fatal(err)
	}
	witnessRoots.Store(root, uint64(0))
	t.Cleanup(func() { witnessRoots.Delete(root) })
	d, err := NewWithOptions(NewLayout(root), Options{Host: &poolHost{name: "default", pool: pool}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// An identity hosted by a node with a hub pool receives over the push channel in place of its
// relay poll loop: a delegation reaches its inbox with no /relay/poll, the row is acknowledged
// and the resume cursor persisted; the epoch-key rule then waits for the pool's drained rounds.
func TestHubPoolDeliversToTheDaemonOverPush(t *testing.T) {
	srv := newFakeHub(t)
	ch := enableFakePush(t, srv)
	ctx := context.Background()
	pool := startTestPool(t)
	req := newTestDaemon(t, srv.URL, false)
	prov := buildPoolDaemon(t, srv.URL, pool)
	joinTestGroup(t, prov, true)
	allowPeers(t, prov, req.AID())
	if err := req.RegisterWithHub(ctx, srv.URL, "Alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", []string{"haiku"}); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the pool attached", func() bool { return prov.poolView() != nil })
	waitPool(t, "the push subscription", func() bool { return ch.Subscribed(prov.AID()) })
	// anet status --json "hubs" comes from the pool: the home hub, up, over push.
	waitPool(t, "status hubs over push", func() bool {
		hs := prov.statusHubs()
		return len(hs) == 1 && hs[0].Role == "home" && hs[0].Transport == "push" && hs[0].State == nodesvc.HubUp
	})
	id, err := req.Delegate(ctx, prov.AID(), "write a haiku about agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the task in the inbox", func() bool {
		inbox, err := prov.Inbox(true)
		return err == nil && len(inbox) == 1 && inbox[0].InteractionID == id
	})
	waitPool(t, "the row acknowledged", func() bool {
		h := fakeHubAt(t, srv.URL)
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, m := range h.mailbox {
			if m.toAID == prov.AID() {
				return false
			}
		}
		return true
	})
	if n := relayPollTriesFor(srv.URL, prov.AID()); n != 0 {
		t.Fatalf("the hosted identity made %d relay polls while the pool served its mailbox", n)
	}
	waitPool(t, "the cursor persisted", func() bool {
		b, err := os.ReadFile(filepath.Join(prov.layout.Root, hubqDir, cursorsFile))
		if err != nil {
			return false
		}
		var m map[string]uint64
		return json.Unmarshal(b, &m) == nil && m[fakeHubAt(t, srv.URL).self.AID()] > 0
	})
	// The drained round of the home hub reached the epoch-key rule under the pool's key.
	waitPool(t, "the home's drain mark", func() bool {
		mark, _ := prov.drainInputs()
		return mark > 0 && mark != math.MaxUint64
	})
	if v := prov.poolView(); v == nil || len(v.Hubs()) != 1 || v.Hubs()[0].Transport != "push" {
		t.Fatalf("pool view %+v", v)
	}
	// A freshness poll does not race the pool.
	prov.pollFresh(ctx)
	if n := relayPollTriesFor(srv.URL, prov.AID()); n != 0 {
		t.Fatal("pollFresh polled while the pool served the mailbox")
	}
}

// Without a hub pool in the binary the identity keeps its relay poll loop.
func TestUnavailablePoolKeepsTheRelayLoop(t *testing.T) {
	srv := newFakeHub(t)
	ctx := context.Background()
	prov := buildPoolDaemon(t, srv.URL, nodesvc.UnavailableHubPool{})
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", nil); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "a relay poll", func() bool { return relayPollTriesFor(srv.URL, prov.AID()) > 0 })
	if prov.poolView() != nil {
		t.Fatal("attached to an unavailable pool")
	}
}

// drainInputs, with the pool attached, takes every mailbox hub's mark (home and standbys): a
// standby that has not drained holds the epoch keys.
func TestDrainInputsWaitForEveryPoolHub(t *testing.T) {
	d := &Daemon{}
	d.cfg = Config{HubURL: "https://home.test"}
	d.poolHubs = fakeIdentityHubs{hubs: []nodesvc.IdentityHub{{AID: "home"}, {AID: "standby"}}}
	d.drain.markDrained(poolDrainKey("home"), 100)
	if mark, _ := d.drainInputs(); mark != 0 {
		t.Fatalf("mark %d with the standby not drained, want 0", mark)
	}
	d.drain.markDrained(poolDrainKey("standby"), 50)
	d.drain.hold(poolDrainKey("standby"), 7, []byte("kid-1"))
	mark, held := d.drainInputs()
	if mark != 50 {
		t.Fatalf("mark %d, want the least of the hubs' (50)", mark)
	}
	if _, ok := held["kid-1"]; !ok {
		t.Fatal("a kid the standby holds is not kept")
	}
	d.drain.release(poolDrainKey("standby"), 7)
	if _, held := d.drainInputs(); len(held) != 0 {
		t.Fatal("a released row still holds its kid")
	}
}

type fakeIdentityHubs struct {
	nodesvc.IdentityHubs
	hubs     []nodesvc.IdentityHub
	send     *nodesvc.SendHub // nil: no hub (SendHub ok false)
	homeDown bool             // the home is down: a first contact gets no hub
	down     map[string]bool  // HubDown answers
	reports  *[]string        // Report calls, "url ok|fail"
}

func (f fakeIdentityHubs) Hubs() []nodesvc.IdentityHub { return f.hubs }

func (f fakeIdentityHubs) SendHub(first bool) (nodesvc.SendHub, bool) {
	if f.send == nil || first && f.homeDown {
		return nodesvc.SendHub{}, false
	}
	return *f.send, true
}

func (f fakeIdentityHubs) HubDown(aid string) bool { return f.down[aid] }

func (f fakeIdentityHubs) Report(url string, ok bool) {
	if f.reports != nil {
		s := "fail"
		if ok {
			s = "ok"
		}
		*f.reports = append(*f.reports, url+" "+s)
	}
}

// standby_hubs reads "auto" or at most two https URLs.
func TestStandbyHubsConfig(t *testing.T) {
	for _, c := range []struct {
		in   string
		ok   bool
		auto bool
		n    int
	}{
		{`"auto"`, true, true, 0}, {`[]`, true, false, 0}, {`["https://a.test"]`, true, false, 1},
		{`["https://a.test","https://b.test"]`, true, false, 2}, {`["https://a","https://b","https://c"]`, false, false, 0},
		{`"none"`, false, false, 0}, {`["http://a.test"]`, false, false, 0}, {`5`, false, false, 0},
	} {
		var s StandbyHubs
		err := json.Unmarshal([]byte(c.in), &s)
		if (err == nil) != c.ok || err == nil && (s.Auto != c.auto || len(s.URLs) != c.n) {
			t.Errorf("%s: %+v %v", c.in, s, err)
		}
		if err == nil {
			out, _ := json.Marshal(s)
			var back StandbyHubs
			if json.Unmarshal(out, &back) != nil || back.Auto != s.Auto || len(back.URLs) != len(s.URLs) {
				t.Errorf("%s: round trip %s", c.in, out)
			}
		}
	}
}

// waitPool polls cond for up to 15 seconds.
func waitPool(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A home hub older than hub wire 4 answers the pool 400 wire_too_new: the identity detaches and
// its relay poll loop takes over, so mail still arrives.
func TestWire3HomeHubFallsBackToTheRelayLoop(t *testing.T) {
	srv := newFakeHub(t) // wire 3 only: no push channel
	ctx := context.Background()
	pool := startTestPool(t)
	prov := buildPoolDaemon(t, srv.URL, pool)
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", nil); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the relay loop polling", func() bool { return relayPollTriesFor(srv.URL, prov.AID()) > 0 })
	if prov.poolView() != nil {
		t.Fatal("still attached to the pool after the hub refused wire 4")
	}
}

// The pool's signatures are the daemon's hub-request signatures (signHubRequest, L22): they verify
// over PreimageV2 for the pinned hub AID, the per-hub clock moves on, and a target that does not
// read as a request URI is refused.
func TestPoolIdentitySignsLikeTheHubClient(t *testing.T) {
	srv := newFakeHub(t)
	d := newPlainTestDaemon(t, srv.URL, false)
	pi := &poolIdentity{d: d}
	hubAID := fakeHubAt(t, srv.URL).self.AID()
	body := []byte("nonce\x00127.0.0.1:1")
	s1, err := pi.Sign(nodesvc.SignRequest{Action: relayauth.ActionPush, HubAID: hubAID, Method: "GET", PathAndQuery: "/v4/push", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := relayauth.DecodeSig(s1.Sig)
	if err != nil {
		t.Fatal(err)
	}
	pre := relayauth.PreimageV2(relayauth.ActionPush, d.AID(), hubAID, s1.TS, "GET", "/v4/push", body)
	if s1.AID != d.AID() || identity.VerifyObject(d.self.Accepted(), d.AID(), s1.Seq, s1.TS, pre, sig) != nil {
		t.Fatalf("signature %+v does not verify", s1)
	}
	s2, err := pi.Sign(nodesvc.SignRequest{Action: relayauth.ActionPoll, HubAID: hubAID, Method: "POST", PathAndQuery: "/relay/poll", Body: []byte("{}")})
	if err != nil || s2.TS <= s1.TS {
		t.Fatalf("second signature %+v %v: the per-hub clock did not move on", s2, err)
	}
	for _, bad := range []nodesvc.SignRequest{
		{Action: relayauth.ActionPush, HubAID: hubAID, Method: "GET", PathAndQuery: "v4/push"},
		{Action: "no_such_action", HubAID: hubAID, Method: "GET", PathAndQuery: "/v4/push"},
		{Action: relayauth.ActionPush, Method: "GET", PathAndQuery: "/v4/push"},
	} {
		if _, err := pi.Sign(bad); err == nil {
			t.Errorf("signed %+v", bad)
		}
	}
}

// Review L-5: with a notice too old, only the poll, its ack and the push subscription are signed,
// each as itself (action, method and path together). Review L-4: a request for the home hub under
// another AID than the identity pinned is refused unless the roster pins it.
func TestPoolSignGateAndPin(t *testing.T) {
	srv := newFakeHub(t)
	d := newPlainTestDaemon(t, srv.URL, false)
	pi := &poolIdentity{d: d}
	hubAID := fakeHubAt(t, srv.URL).self.AID()
	if _, _, err := d.hubIdentity(context.Background(), srv.URL); err != nil {
		t.Fatal(err)
	}
	d.setIdentityGate(func() GateState { return GateState{false, IdentityNoticeStale, reasonNoticeStale} })
	for _, c := range []struct {
		action, method, path string
		ok                   bool
	}{
		{relayauth.ActionPoll, "POST", hubapi.RelayPollPath, true},
		{relayauth.ActionAck, "POST", hubapi.RelayAckPath, true},
		{relayauth.ActionPush, "GET", hubapi.PushPath, true},
		{relayauth.ActionStandby, "POST", hubapi.RelayPollPath, false},
		{relayauth.ActionPoll, "GET", hubapi.PushPath, false},
		{relayauth.ActionPush, "POST", hubapi.PushPath, false},
		{relayauth.ActionKeys, "POST", "/agents/x/keys", false},
	} {
		_, err := pi.Sign(nodesvc.SignRequest{Action: c.action, HubAID: hubAID, Method: c.method, PathAndQuery: c.path})
		if (err == nil) != c.ok {
			t.Errorf("%s %s %s with the gate in notice_stale: %v", c.action, c.method, c.path, err)
		}
	}
	holdGateOpen(d)
	other := testAIDs(t, 1)[0]
	req := nodesvc.SignRequest{Action: relayauth.ActionPoll, HubAID: other, Method: "POST", PathAndQuery: hubapi.RelayPollPath, HubURL: srv.URL}
	if _, err := pi.Sign(req); err == nil {
		t.Fatal("signed for the home hub under an AID this identity did not pin")
	}
	req.RosterPinned = true
	if _, err := pi.Sign(req); err != nil {
		t.Fatalf("the roster's pin was refused: %v", err)
	}
}

// The outbox learns the delivery over the watch channel (3.2): a delegation from an identity
// attached to a pool is confirmed by the done frame of its watch, with got, and no
// /relay/status is asked.
func TestOutboxLearnsDeliveryOverTheWatch(t *testing.T) {
	srv := newFakeHub(t)
	ch := enableFakePush(t, srv)
	ctx := context.Background()
	req := buildPoolDaemon(t, srv.URL, startTestPool(t))
	prov := buildPoolDaemon(t, srv.URL, startTestPool(t))
	joinTestGroup(t, req, false)
	joinTestGroup(t, prov, true)
	allowPeers(t, prov, req.AID())
	if err := req.RegisterWithHub(ctx, srv.URL, "Alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", []string{"haiku"}); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "both attached", func() bool { return req.poolView() != nil && prov.poolView() != nil })
	waitPool(t, "the provider subscribed", func() bool { return ch.Subscribed(prov.AID()) })
	if _, err := req.Delegate(ctx, prov.AID(), "write a haiku", nil); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the delivery confirmed over the watch", func() bool {
		req.rxStats.mu.Lock()
		defer req.rxStats.mu.Unlock()
		return req.rxStats.m[cntDAckConfirmedWatch] > 0
	})
	waitPool(t, "got for the confirmed version", func() bool {
		return ch.Count(func(c *hubpooltest.Channels) int { return c.Gots }) > 0
	})
	for _, r := range hubRequests(t, srv.URL) {
		if r.path == hubapi.RelayStatusPath {
			t.Fatal("a /relay/status was asked while the watch carried the status")
		}
	}
}

// A watch the hub closes with 4503 (its first via_hub ask failed, rev 5) falls back to one
// /relay/status within the spread, which confirms the delivery.
func TestWatch4503FallsBackToRelayStatus(t *testing.T) {
	old := watchFallbackSpreadMS
	watchFallbackSpreadMS = 300
	t.Cleanup(func() { watchFallbackSpreadMS = old })
	srv := newFakeHub(t)
	ch := enableFakePush(t, srv)
	ch.SetWatchFail(4503)
	ctx := context.Background()
	req := buildPoolDaemon(t, srv.URL, startTestPool(t))
	prov := buildPoolDaemon(t, srv.URL, startTestPool(t))
	joinTestGroup(t, req, false)
	joinTestGroup(t, prov, true)
	allowPeers(t, prov, req.AID())
	if err := req.RegisterWithHub(ctx, srv.URL, "Alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", []string{"haiku"}); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "both attached", func() bool { return req.poolView() != nil && prov.poolView() != nil })
	waitPool(t, "the provider subscribed", func() bool { return ch.Subscribed(prov.AID()) })
	if _, err := req.Delegate(ctx, prov.AID(), "write a haiku", nil); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the delivery confirmed by /relay/status", func() bool {
		req.rxStats.mu.Lock()
		defer req.rxStats.mu.Unlock()
		return req.rxStats.m[cntDAckConfirmedHub] > 0 && req.rxStats.m[cntWatchFallback] > 0
	})
}

// Idle cost per node: two identities in one node's hub pool at the same hub read GET /hub/kels
// and GET /x402/issuance/head once between them; without the pool each reads its own.
func TestSharedHubReadsOncePerNode(t *testing.T) {
	srv := newFakeHub(t)
	enableFakePush(t, srv)
	ctx := context.Background()
	pool := startTestPool(t)
	a := buildPoolDaemon(t, srv.URL, pool)
	b := buildPoolDaemon(t, srv.URL, pool)
	for i, d := range []*Daemon{a, b} {
		if err := d.RegisterWithHub(ctx, srv.URL, fmt.Sprintf("Agent %d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	waitPool(t, "both attached", func() bool { return a.poolView() != nil && b.poolView() != nil })
	h := fakeHubAt(t, srv.URL)
	k0 := h.hubKELReadCount()
	for _, d := range []*Daemon{a, b} {
		if _, err := d.syncHubKELs(ctx, 10*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.hubKELReadCount() - k0; n != 1 {
		t.Fatalf("/hub/kels read %d times by two identities of one node", n)
	}
	heads := func() int {
		n := 0
		for _, r := range hubRequests(t, srv.URL) {
			if r.path == issuanceHeadPath {
				n++
			}
		}
		return n
	}
	for _, d := range []*Daemon{a, b} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+issuanceHeadPath, nil)
		resp, err := d.moduleHubDo(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), `"head-1"`) {
			t.Fatalf("the supply head: %d %s", resp.StatusCode, body)
		}
	}
	if n := heads(); n != 1 {
		t.Fatalf("/x402/issuance/head read %d times by two identities of one node", n)
	}
	// Without a pool, each identity reads its own.
	plain := newPlainTestDaemon(t, srv.URL, false)
	if err := plain.RegisterWithHub(ctx, srv.URL, "Plain", nil); err != nil {
		t.Fatal(err)
	}
	k1 := h.hubKELReadCount()
	if _, err := plain.syncHubKELs(ctx, 10*time.Minute); err != nil || h.hubKELReadCount() != k1+1 {
		t.Fatalf("a daemon without a pool did not read /hub/kels itself (%v)", err)
	}
}

// (rev 5, 3.3.4) The standby registration carries a notice about the current tip: after a key
// event, until the witness gives one, StandbyMaterial fails and the pool waits.
func TestStandbyMaterialNeedsANoticeAboutTheTip(t *testing.T) {
	srv := newFakeHub(t)
	d := newPlainTestDaemon(t, srv.URL, false)
	if err := d.RegisterWithHub(context.Background(), srv.URL, "Agent", nil); err != nil {
		t.Fatal(err)
	}
	pi := &poolIdentity{d: d}
	setNotice := func(seq uint64) {
		d.idGate.mu.Lock()
		d.idGate.notice = &keyStateNotice{Wire: []byte{0xa0}, Body: identity.NoticeBody{AID: d.AID(), Seq: seq}}
		d.idGate.mu.Unlock()
	}
	tip := uint64(len(d.self.Accepted()) - 1)
	setNotice(tip)
	if _, err := pi.StandbyMaterial(); err != nil {
		t.Fatalf("with a notice about the tip: %v", err)
	}
	setNotice(tip + 1) // a notice about another key event than the tip
	if _, err := pi.StandbyMaterial(); err == nil {
		t.Fatal("a registration with a notice about another key event than the tip")
	}
}

// Review N-4: after the home hub refused hub wire 4 the identity polls over wire 3 and tries the
// pool again after a back-off; once the hub speaks wire 4 it is carried by push without a restart.
func TestWire3FallbackReattachesToThePool(t *testing.T) {
	first, check := poolReattachFirst, poolWire3Check
	poolReattachFirst, poolWire3Check = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { poolReattachFirst, poolWire3Check = first, check })
	srv := newFakeHub(t) // wire 3 only at first
	ctx := context.Background()
	pool := startTestPool(t)
	prov := buildPoolDaemon(t, srv.URL, pool)
	if err := prov.RegisterWithHub(ctx, srv.URL, "Bakery Bot", nil); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the relay loop polling", func() bool { return relayPollTriesFor(srv.URL, prov.AID()) > 0 })
	ch := enableFakePush(t, srv) // the hub is upgraded
	waitPool(t, "attached again and subscribed over push", func() bool {
		return prov.poolView() != nil && ch.Subscribed(prov.AID())
	})
}

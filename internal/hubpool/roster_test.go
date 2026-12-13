package hubpool

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/fedroster"
	"github.com/ANetResearch/ANetCore/identity"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// tokenPubs are canonical ristretto255 elements (HUBREC-1).
var tokenPubs = []string{"MMvGZ0nzN8Fn3zLJSbcUoEIwSNx5P-kTLgeaSTd5Sk4", "-muixuYChYgCywBNByIOQC9dzqfcDV_PFKK3fgtpv0I"}

// federation is a test federation: TLS hubs, a federation key, the roster and the records.
type federation struct {
	*tlsHubs
	key     ed25519.PrivateKey
	pub     ed25519.PublicKey
	names   []string
	regions map[string]string
	roster  []byte
	sig     []byte
	records map[string][2][]byte // name -> record bytes, sig
	seq     uint64
}

func newFederation(t *testing.T, regions map[string]string, names ...string) *federation {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	f := &federation{tlsHubs: newTLSHubs(t, names...), key: key, pub: pub, names: names, regions: regions,
		records: map[string][2][]byte{}}
	f.sign(1)
	for _, n := range names {
		f.record(n, 1, "open", 0)
	}
	return f
}

// sign writes and signs the roster with seq.
func (f *federation) sign(seq uint64) {
	now := uint64(time.Now().UnixMilli())
	var hubs []string
	for _, n := range f.names {
		hubs = append(hubs, fmt.Sprintf(`{"aid":%q,"api":"https://%s","relay":"https://%s:8443/","qad_port":7842,"region":%q,"roles":["mailbox","relay","seed"]}`,
			f.hubs[n].HubAID(), n, n, f.regions[n]))
	}
	f.roster = []byte(fmt.Sprintf(`{"format":"anet-roster/1","seq":%d,"issued":%d,"expires":%d,"hubs":[%s],"next_key":""}`,
		seq, now-1000, now+20*24*3600*1000, strings.Join(hubs, ",")))
	f.sig = fedroster.SignRoster(f.key, f.roster)
	f.seq = seq
}

// record writes and signs the record of hub n.
func (f *federation) record(n string, seq uint64, standby string, pubIdx int) {
	now := uint64(time.Now().UnixMilli())
	kid := now / fedroster.TokenWeekMillis
	b := []byte(fmt.Sprintf(`{"format":"anet-hub-record/1","aid":%q,"seq":%d,"ts":%d,"exp":%d,"wire":[3,4],"api":"https://%s","push":["wss://%s/v4/push"],"relay":{"url":"https://%s:8443/","qad_port":7842,"state":"up"},"mailbox":{"register":"open","standby":%q},"tokens":[{"kid":%d,"pub":%q}]}`,
		f.hubs[n].HubAID(), seq, now, now+2*3600*1000, n, n, n, standby, kid, tokenPubs[pubIdx]))
	f.records[n] = [2][]byte{b, fedroster.SignRecord(f.hubs[n].Self.Snapshot(), b)}
}

// serve sets hub n's /v4/hubs answer to the roster and the records of the hubs listed, with
// extra JSON members added to each entry.
func (f *federation) serve(n string, recordsOf []string, extra string) {
	type entry map[string]any
	var recs []json.RawMessage
	for _, r := range recordsOf {
		kel, _ := identity.MarshalKEL(f.hubs[r].Self.KEL())
		e := fmt.Sprintf(`{"record":%q,"sig":%q,"kel":%q%s}`, hubapi.B64(f.records[r][0]), hubapi.B64(f.records[r][1]), hubapi.B64(kel), extra)
		recs = append(recs, json.RawMessage(e))
	}
	ans, _ := json.Marshal(map[string]any{"roster": hubapi.B64(f.roster), "sig": hubapi.B64(f.sig), "records": recs})
	f.hubs[n].Locked(func(h *hubpooltest.Hub) { h.HubsAnswer = ans })
}

func (f *federation) seeds() []string {
	var out []string
	for _, n := range f.names {
		out = append(out, "https://"+n)
	}
	return out
}

func (f *federation) options() Options {
	return Options{FedKeys: []ed25519.PublicKey{f.pub}, Seeds: f.seeds(), RootCAs: f.roots, DialContext: f.dial}
}

func (f *federation) kid() uint64 { return uint64(time.Now().UnixMilli()) / fedroster.TokenWeekMillis }

// The source rule (3.4.3, rev 4 F-4): a record is attributed to the roster hub this node asked,
// never to anything in the answer. A hub serving its own record confirms nothing, whatever the
// answer claims; another roster hub serving it does.
func TestRecordSourceIsTheAnsweringHub(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	hub1, hub2 := f.hubs["hub1.test"].HubAID(), f.hubs["hub2.test"].HubAID()
	// hub2 serves its own record and claims, in the answer, that hub1 served it; hub1 serves none.
	f.serve("hub2.test", []string{"hub2.test"}, fmt.Sprintf(`,"source":%q,"via":[%q]`, hub1, hub1))
	f.serve("hub1.test", nil, "")
	p := startPool(t, f.options(), true)
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Confirmed(hub2, f.kid()); ok {
		t.Fatal("hub2's own record confirmed its token key")
	}
	rs := p.rosterState()
	rs.mu.Lock()
	entries := rs.log.Entries()
	rs.mu.Unlock()
	if len(entries) != 1 || entries[0].Hub != hub2 || len(entries[0].Via) != 1 || entries[0].Via[0] != hub2 {
		t.Fatalf("token-key log %+v, want hub2's key seen via hub2 only", entries)
	}
	// hub1 now serves hub2's record: the second source.
	f.serve("hub1.test", []string{"hub2.test"}, "")
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Confirmed(hub2, f.kid()); !ok {
		t.Fatal("hub2's key served by hub1 is not confirmed")
	}
	// The record a hub serves of itself is never attributed to another hub, so hub1's own key,
	// served only by hub1, stays unconfirmed.
	f.serve("hub1.test", []string{"hub1.test", "hub2.test"}, "")
	_ = p.Refresh(context.Background())
	if _, ok := p.Confirmed(hub1, f.kid()); ok {
		t.Fatal("hub1's key confirmed by hub1 alone")
	}
}

// A refresh asks two roster hubs; with only one answering, the roster is provisional and the
// refresh repeats until a second hub answers (rev 3, N-13). The held state persists in hubs.json.
func TestRosterRefreshFromTwoHubs(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	f.serve("hub1.test", []string{"hub1.test", "hub2.test"}, "")
	f.hubs["hub2.test"].SetDown(true)
	p := startPool(t, f.options(), true)
	eventually(t, "a provisional roster", func() bool {
		st := p.Status().Roster
		return st != nil && st.Seq == 1 && p.rosterState().provisionalNow()
	})
	f.hubs["hub2.test"].SetDown(false)
	f.serve("hub2.test", []string{"hub1.test", "hub2.test"}, "")
	eventually(t, "a confirmed refresh", func() bool { return !p.rosterState().provisionalNow() })
	// A newer roster is taken; a rollback is not.
	f.sign(2)
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.Status().Roster.Seq != 2 {
		t.Fatalf("seq %d, want 2", p.Status().Roster.Seq)
	}
	f.sign(1)
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	_ = p.Refresh(context.Background())
	if p.Status().Roster.Seq != 2 {
		t.Fatal("a rollback was taken")
	}
	// hubs.json: reloaded, with the key state.
	dir := p.cfg.Dir
	p2 := New(f.options())
	rs, err := loadRosterState(p2, dir)
	if err != nil || rs.held == nil || rs.held.Seq != 2 || rs.ks.Current == nil {
		t.Fatalf("reloaded state %v %+v", err, rs.held)
	}
	// A binary of a higher key epoch discards the held state (rev 4, rule 7).
	p3 := New(Options{FedKeys: []ed25519.PublicKey{f.pub}, Epoch: 2})
	rs3, _ := loadRosterState(p3, dir)
	if rs3.held != nil || rs3.ks.Current != nil {
		t.Fatal("a higher epoch kept the held roster")
	}
}

// A roster signed by a key the node does not hold is refused and reported as a missed key
// transition (rev 4).
func TestRosterUnderForeignKeyRefused(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	p := startPool(t, f.options(), true)
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	other, okey, _ := ed25519.GenerateKey(rand.Reader)
	_ = other
	f.key = okey
	f.sign(2)
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	_ = p.Refresh(context.Background())
	if p.Status().Roster.Seq != 1 || !p.KeyTransitionMissed() {
		t.Fatalf("seq %d, key transition missed %v", p.Status().Roster.Seq, p.KeyTransitionMissed())
	}
}

// A hello whose roster_seq is above the held one triggers a refresh (3.4.5).
func TestHelloRosterSeqTriggersRefresh(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	f.serve("hub1.test", []string{"hub1.test", "hub2.test"}, "")
	f.serve("hub2.test", []string{"hub1.test", "hub2.test"}, "")
	opts := f.options()
	opts.Timing = fastTiming()
	opts.Timing.Roster = time.Hour
	p := startPool(t, opts, true)
	eventually(t, "a roster", func() bool { st := p.Status().Roster; return st != nil && st.Seq == 1 })
	f.sign(2)
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	rs := p.rosterState()
	rs.mu.Lock()
	rs.lastKick = time.Time{}
	rs.mu.Unlock()
	// A connection's hello with roster_seq 2.
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	f.hubs["hub1.test"].Ch.Count(func(c *hubChannels) int { c.RosterSeq = 2; return 0 })
	attach(t, p, id)
	eventually(t, "the refresh to seq 2", func() bool { return p.Status().Roster.Seq == 2 })
}

// The automatic standby is chosen from the roster and the records only (no probe of any
// candidate), preferring another region, and registered; mail arrives through it.
func TestStandbyChosenWithoutProbesAndRegistered(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north", "hub3.test": "cn-east"},
		"hub1.test", "hub2.test", "hub3.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	opts := f.options()
	opts.Seeds = []string{"https://hub1.test", "https://hub2.test"}
	p := startPool(t, opts, true)
	eventually(t, "a roster", func() bool { st := p.Status().Roster; return st != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	v := attach(t, p, id)
	eventually(t, "the standby registration at hub2", func() bool {
		var n int
		f.hubs["hub2.test"].Locked(func(h *hubpooltest.Hub) { n = h.StandbyPosts })
		return n == 1
	})
	eventually(t, "the standby subscription", func() bool { return f.hubs["hub2.test"].Ch.Subscribed(id.AID()) })
	if n := len(f.hubs["hub3.test"].Requests()); n != 0 {
		t.Fatalf("hub3, a candidate not chosen, received %d requests", n)
	}
	hs := v.Hubs()
	if len(hs) != 2 || hs[1].Role != "standby" || hs[1].AID != f.hubs["hub2.test"].HubAID() {
		t.Fatalf("hubs %+v", hs)
	}
	// Mail queued at the standby arrives; the standby's notice is not passed on.
	f.hubs["hub2.test"].Enqueue(id.AID(), []byte("via standby"), nil, nil)
	eventually(t, "mail through the standby", func() bool { return len(f.hubs["hub2.test"].Pending(id.AID())) == 0 })
	// The next re-post is at a random time of the next UTC day.
	m := p.members["default"]
	m.mu.Lock()
	st := m.sbState["https://hub2.test"]
	next := st.nextPost
	m.mu.Unlock()
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	if next.Before(day) || !next.Before(day.Add(24*time.Hour)) {
		t.Fatalf("next re-post %s, not within the next UTC day", next)
	}
	// Relays: the home relay first, then the standby's (SR-20).
	rl := p.Relays()
	if len(rl) != 2 || !rl[0].Home || rl[0].Hub != f.hubs["hub1.test"].HubAID() || rl[1].Hub != f.hubs["hub2.test"].HubAID() {
		t.Fatalf("relays %+v", rl)
	}
}

// chooseStandby: another region preferred; within it the smallest rendezvous hash; a closed
// standby, the home hub and excluded hubs never chosen.
func TestChooseStandby(t *testing.T) {
	f := newFederation(t, map[string]string{"a.test": "cn-east", "b.test": "cn-north", "c.test": "cn-north", "d.test": "cn-east"},
		"a.test", "b.test", "c.test", "d.test")
	r, err := fedroster.ParseRoster(f.roster)
	if err != nil {
		t.Fatal(err)
	}
	hr := newHeldRoster(r)
	recs := map[string]*fedroster.Record{}
	for _, n := range f.names {
		rec, err := fedroster.ParseRecord(f.records[n][0])
		if err != nil {
			t.Fatal(err)
		}
		recs[rec.AID] = rec
	}
	get := func(aid string) *fedroster.Record { return recs[aid] }
	aid := "bafyreihnnooeomsi5widaw5oc2xiisivmuipzalyxxb7mybqwu4uj7ipay"
	got := chooseStandby(hr, get, aid, "https://a.test", nil)
	b, c := f.hubs["b.test"].HubAID(), f.hubs["c.test"].HubAID()
	want := b
	if string(rendezvous(aid, c)) < string(rendezvous(aid, b)) {
		want = c
	}
	if got != want {
		t.Fatalf("chose %s, want %s (another region, smallest hash)", got, want)
	}
	other := c
	if want == c {
		other = b
	}
	if got := chooseStandby(hr, get, aid, "https://a.test", map[string]bool{"https://" + map[string]string{b: "b.test", c: "c.test"}[want]: true}); got != other {
		t.Fatalf("with the first excluded chose %s, want %s", got, other)
	}
	// Both other-region hubs closed: the same region's d.test.
	f.record("b.test", 2, "closed", 0)
	f.record("c.test", 2, "closed", 0)
	for _, n := range []string{"b.test", "c.test"} {
		rec, _ := fedroster.ParseRecord(f.records[n][0])
		recs[rec.AID] = rec
	}
	if got := chooseStandby(hr, get, aid, "https://a.test", nil); got != f.hubs["d.test"].HubAID() {
		t.Fatalf("chose %s, want d.test", got)
	}
	if got := chooseStandby(hr, get, aid, "https://nothere.test", nil); got != "" {
		t.Fatal("a home outside the roster got a standby")
	}
}

// Failover (3.3.4): the home hub fails, its state goes down, sends go through the standby, a
// first contact waits, and HubDown names the home.
func TestFailoverSendHub(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, f.options(), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	v := attach(t, p, id)
	eventually(t, "push at home", func() bool { return v.Hubs()[0].State == nodesvc.HubUp })
	if sh, ok := v.SendHub(false); !ok || sh.Role != "home" {
		t.Fatalf("send hub %+v %v", sh, ok)
	}
	f.hubs["hub1.test"].SetDown(true)
	f.hubs["hub1.test"].Ch.CloseAll(1011)
	eventually(t, "home down", func() bool { return v.Hubs()[0].State == nodesvc.HubDown })
	if !v.HubDown(f.hubs["hub1.test"].HubAID()) {
		t.Fatal("HubDown false for the home")
	}
	sh, ok := v.SendHub(false)
	if !ok || sh.Role != "standby" || sh.AID != f.hubs["hub2.test"].HubAID() {
		t.Fatalf("send hub while the home is down: %+v %v", sh, ok)
	}
	if _, ok := v.SendHub(true); ok {
		t.Fatal("a first contact was given a hub while the home is down")
	}
	if p.cnt.get(cntStateDown) == 0 {
		t.Fatal("no state change to down counted")
	}
	f.hubs["hub1.test"].SetDown(false)
	eventually(t, "home up again", func() bool { return v.Hubs()[0].State == nodesvc.HubUp })
}

// Publications reach every standby through its persistent queue; until the standby confirms a
// revocation, an envelope from it under the revoked capability is refused at step 0.
func TestRevocationQueueAndStepZero(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	for _, n := range f.names {
		f.serve(n, f.names, "")
	}
	p := startPool(t, f.options(), true)
	eventually(t, "a roster", func() bool { return p.Status().Roster != nil })
	id := newFakeID(t, "default", "https://hub1.test", f.hubs["hub1.test"].HubAID())
	f.hubs["hub1.test"].Register(id.c.KEL())
	v := attach(t, p, id)
	sb := f.hubs["hub2.test"]
	eventually(t, "the standby", func() bool { return sb.Ch.Subscribed(id.AID()) })
	sb.Locked(func(h *hubpooltest.Hub) { h.RevokeStatus = 500 })
	capID := []byte("0123456789abcdef")
	if err := v.Publish(nodesvc.Publication{Kind: nodesvc.PublishRevocations, CapIDs: [][]byte{capID}}); err != nil {
		t.Fatal(err)
	}
	if !v.RevocationPending(sb.HubAID(), capID) {
		t.Fatal("revocation not pending")
	}
	// The queue file exists.
	if _, err := os.Stat(filepath.Join(id.dir, sb.HubAID()+".json")); err != nil {
		t.Fatal(err)
	}
	// An envelope under the capability arrives from the standby: refused at step 0.
	envCapID = func([]byte) []byte { return capID }
	t.Cleanup(func() { envCapID = outerCapID })
	sb.Enqueue(id.AID(), []byte("under a revoked cap"), nil, nil)
	eventually(t, "refused at step 0", func() bool { return p.cnt.get(cntRevokedPending) == 1 })
	if len(id.mailIDs()) != 0 {
		t.Fatal("the pipeline saw an envelope under a capability the standby has not revoked yet")
	}
	sb.Locked(func(h *hubpooltest.Hub) { h.RevokeStatus = 0 })
	eventually(t, "the revocation confirmed", func() bool { return !v.RevocationPending(sb.HubAID(), capID) })
	var ids []string
	sb.Locked(func(h *hubpooltest.Hub) { ids = h.RevokedIDs })
	if len(ids) != 1 || ids[0] != hubapi.B64(capID) {
		t.Fatalf("revoked ids at the standby %v", ids)
	}
	// Key sets and KEL events too.
	if err := v.Publish(nodesvc.Publication{Kind: nodesvc.PublishKeys, Body: []byte(`{"keys":"oA","prev_seq":0}`)}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the key set at the standby", func() bool {
		var n int
		sb.Locked(func(h *hubpooltest.Hub) { n = h.KeyPosts })
		return n == 1
	})
	var homeKeys int
	f.hubs["hub1.test"].Locked(func(h *hubpooltest.Hub) { homeKeys = h.KeyPosts })
	if homeKeys != 0 {
		t.Fatal("the pool published to the home hub, which the daemon publishes to itself")
	}
}

// Review N-2: an older roster counts as an answer only when a trusted federation key signed it.
// A hub that serves an older seq under a signature of another key does not make the refresh
// confirmed; one that serves the signed older roster does (it answered, and lags).
func TestRollbackCountsOnlyWhenSigned(t *testing.T) {
	f := newFederation(t, map[string]string{"hub1.test": "cn-east", "hub2.test": "cn-north"}, "hub1.test", "hub2.test")
	f.serve("hub1.test", nil, "")
	f.serve("hub2.test", nil, "")
	oldRoster, oldSig := f.roster, f.sig
	p := startPool(t, f.options(), true)
	eventually(t, "a confirmed roster", func() bool {
		st := p.Status().Roster
		return st != nil && st.Seq == 1 && !p.rosterState().provisionalNow()
	})
	f.sign(2)
	f.serve("hub1.test", nil, "")
	// hub2 lags with seq 1, signed by a key the node does not trust.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	forged, _ := json.Marshal(map[string]any{"roster": hubapi.B64(oldRoster), "sig": hubapi.B64(fedroster.SignRoster(other, oldRoster))})
	f.hubs["hub2.test"].Locked(func(h *hubpooltest.Hub) { h.HubsAnswer = forged })
	refused := p.Counters()[cntRosterRefused]
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.Status().Roster.Seq != 2 || !p.rosterState().provisionalNow() {
		t.Fatalf("seq %d provisional %v: an unsigned rollback counted as the second answer", p.Status().Roster.Seq, p.rosterState().provisionalNow())
	}
	if p.Counters()[cntRosterRefused] <= refused {
		t.Fatal("the unsigned rollback was not counted as refused")
	}
	// The signed older roster: hub2 answered, and lags.
	signed, _ := json.Marshal(map[string]any{"roster": hubapi.B64(oldRoster), "sig": hubapi.B64(oldSig)})
	f.hubs["hub2.test"].Locked(func(h *hubpooltest.Hub) { h.HubsAnswer = signed })
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.Status().Roster.Seq != 2 || p.rosterState().provisionalNow() {
		t.Fatal("the signed rollback did not count as an answer")
	}
}

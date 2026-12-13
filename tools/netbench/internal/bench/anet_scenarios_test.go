package bench

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/tools/netbench/internal/peer"
)

func TestMain(m *testing.M) {
	if os.Getenv("NETBENCH_FAKE_PEER") == "1" {
		fakePeerMain()
		return
	}
	os.Exit(m.Run())
}

// fakeEnv is an Env whose stack "fake" is this test binary.
func fakeEnv(t *testing.T) *Env {
	bin := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(bin, "peer-fake")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NETBENCH_FAKE_PEER", "1")
	t.Setenv("NETBENCH_FAKE_DIR", t.TempDir())
	return &Env{BinDir: bin, Log: io.Discard, Place: Loopback, StartTimeout: 20 * time.Second}
}

func shortOptions() Options {
	o := Options{Messages: 4, NoReply: 2, NoReplyDelay: time.Second, IdentitySets: []int{1, 3}, HubIdle: 2 * time.Second,
		IdleSettle: 10 * time.Millisecond, Outage: 2 * time.Second, Probe: time.Second, Dials: 3, SoakFor: 3 * time.Second,
		SoakEvery: time.Second, SoakChange: time.Second, Pairs: 2, PairMessages: 2, Timeout: 10 * time.Second, Wait: time.Second,
		RetireWait: 10 * time.Millisecond}
	o.AnetDefaults()
	return o
}

func rowsOf(e *Env, scenario string) map[string]Row {
	out := map[string]Row{}
	for _, r := range e.Rows() {
		if r.Scenario == scenario {
			out[r.Metric] = r
		}
	}
	return out
}

func need(t *testing.T, rows map[string]Row, metric string) Row {
	t.Helper()
	r, ok := rows[metric]
	if !ok {
		t.Fatalf("no row %s in %v", metric, rows)
	}
	return r
}

func TestAnetPush(t *testing.T) {
	e := fakeEnv(t)
	if err := e.Run("fake", "push", shortOptions()); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "push")
	for _, m := range []string{"commit_to_pipeline.p50", "send_to_commit.p99", "send_to_confirmed.p95", "round_trip.p50", "send_to_confirmed_late_reply.p50"} {
		if r := need(t, rows, m); math.IsNaN(r.Value) || r.Value < 0 {
			t.Errorf("%s = %v", m, r.Value)
		}
	}
	if r := need(t, rows, "commit_to_pipeline.p50"); r.Value < 5 || r.Value > 500 || r.Params["n"] != 4 {
		t.Errorf("commit to pipeline %v (the fake takes about 10 ms) %v", r.Value, r.Params)
	}
}

func TestAnetIdleHub(t *testing.T) {
	e := fakeEnv(t)
	if err := e.Run("fake", "idle-hub", shortOptions()); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "idle-hub")
	r1 := need(t, rows, "requests_per_h.i1")
	r3 := need(t, rows, "requests_per_h.i3")
	// The fake hub counts one poll per identity per second: 3,600 per hour.
	if r1.Value < 3000 || r1.Value > 4200 || r3.Value < 3*3000 || r3.Value > 3*4200 {
		t.Fatalf("requests per hour %v and %v", r1.Value, r3.Value)
	}
	if w := need(t, rows, "sqlite_writes_per_h_per_identity.i3"); w.Value < 3000 || !strings.Contains(w.Note, "derived") {
		t.Fatalf("writes %v %q", w.Value, w.Note)
	}
	need(t, rows, "http_kb_per_h.i1")
	need(t, rows, "node_rss_per_identity.i3")
	if c := need(t, rows, "push_connections.i1"); c.Value != 0 || !strings.Contains(c.Note, "polls") {
		t.Fatalf("push connections %v", c)
	}
}

// TestAnetV4Rows runs idle-hub and p2p-matrix against a fake whose nodes
// have a push channel and peer links (as ANet 0.4.0 will): the rows of 8.4
// that 0.3.x cannot fill.
func TestAnetV4Rows(t *testing.T) {
	t.Setenv("NETBENCH_FAKE_P2P", "1")
	e := fakeEnv(t)
	o := shortOptions()
	o.IdentitySets = []int{2}
	o.Pairs, o.PairMessages = 2, 2
	for _, sc := range []string{"idle-hub", "p2p-matrix"} {
		if err := e.Run("fake", sc, o); err != nil {
			t.Fatal(sc, err)
		}
	}
	idle := rowsOf(e, "idle-hub")
	// A ping each way every 30 s: 120 per hour per connection.
	if p := need(t, idle, "push_pings_per_h_to_hub.i2"); p.Value < 100 || p.Value > 140 {
		t.Fatalf("pings %v", p)
	}
	need(t, idle, "push_pings_per_h_from_hub.i2")
	if k := need(t, idle, "push_kb_per_h_per_conn.i2"); k.Value <= 0 || k.Value > 10 {
		t.Fatalf("push KB/h %v", k)
	}
	pm := rowsOf(e, "p2p-matrix")
	if need(t, pm, "share.direct").Value != 100 {
		t.Fatalf("p2p-matrix %v", pm)
	}
	need(t, pm, "first_delivery_relay.p50")
	if r := need(t, pm, "relay_retired.max"); r.Value != 31 {
		t.Fatalf("relay retired %v", r)
	}
}

func TestAnetFailover(t *testing.T) {
	e := fakeEnv(t)
	o := shortOptions()
	if err := e.Run("fake", "failover", o); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "failover")
	s := need(t, rows, "sends_resume_ms")
	if s.Value < 1900 || !strings.Contains(s.Note, "only after the home hub returned") || !strings.Contains(s.Note, "home_unreachable") {
		t.Fatalf("sends resume %v %q", s.Value, s.Note)
	}
	m := need(t, rows, "mail_arrives_ms")
	if m.Value < 1900 || !strings.Contains(m.Note, "after") {
		t.Fatalf("mail %v %q", m.Value, m.Note)
	}
	if r := need(t, rows, "home_reconnect_ms"); math.IsNaN(r.Value) || r.Value < 0 {
		t.Fatalf("reconnect %v", r.Value)
	}
}

func TestAnetFailoverLong(t *testing.T) {
	e := fakeEnv(t)
	o := shortOptions()
	o.Outage = 3 * time.Second
	if err := e.Run("fake", "failover-7h", o); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "failover-7h")
	s := need(t, rows, "sending_continued_s")
	if s.Value != 0 || !strings.Contains(s.Note, "home_unreachable") || s.Params["probes"] != 3 {
		t.Fatalf("sending continued %v %q %v", s.Value, s.Note, s.Params)
	}
	if r := need(t, rows, "received_share"); r.Value != 0 {
		t.Fatalf("received %v", r.Value)
	}
}

func TestAnetFailover3(t *testing.T) {
	e := fakeEnv(t)
	if err := e.Run("fake", "failover-3hub", shortOptions()); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "failover-3hub")
	m := need(t, rows, "mail_arrives_ms")
	if math.IsNaN(m.Value) || !strings.Contains(m.Note, "only after the recipient's home hub returned") {
		t.Fatalf("mail %v %q", m.Value, m.Note)
	}
	need(t, rows, "confirmed_ms")
}

func TestAnetLossDialSoakMatrix(t *testing.T) {
	e := fakeEnv(t)
	o := shortOptions()
	for _, sc := range []string{"loss-dial", "soak", "p2p-matrix"} {
		if err := e.Run("fake", sc, o); err != nil {
			t.Fatalf("%s: %v", sc, err)
		}
	}
	ld := rowsOf(e, "loss-dial")
	if need(t, ld, "completed").Value != 100 || need(t, ld, "stalls").Value != 0 {
		t.Fatalf("loss-dial %v", ld)
	}
	need(t, ld, "dial.max")
	so := rowsOf(e, "soak")
	if m := need(t, so, "messages"); m.Value < 4 || need(t, so, "failed").Value != 0 {
		t.Fatalf("soak messages %v failed %v", m.Value, so["failed"].Value)
	}
	need(t, so, "round_trip.p50")
	need(t, so, "rss_growth.hub")
	pm := rowsOf(e, "p2p-matrix")
	if need(t, pm, "share.hub").Value != 100 || need(t, pm, "share.direct").Value != 0 {
		t.Fatalf("p2p-matrix %v", pm)
	}
	need(t, pm, "first_delivery.p50")
	if r := need(t, pm, "relay_retired.max"); !math.IsNaN(r.Value) || !strings.Contains(r.Note, "not measured") {
		t.Fatalf("relay retired on the hub path %v", r)
	}
	if r := need(t, pm, "send.4MiB"); r.Value <= 0 || r.Params["path"] != "hub" {
		t.Fatalf("matrix send %v", r)
	}
}

type fakeLab struct{ flaps, holes int }

func (l *fakeLab) Flap(string, int, time.Duration) error { l.flaps++; return nil }
func (l *fakeLab) Blackhole(on bool) error {
	if on {
		l.holes++
	}
	return nil
}

func TestAnetRelayBlackhole(t *testing.T) {
	e := fakeEnv(t)
	o := shortOptions()
	if err := e.Run("fake", "relay-blackhole", o); err == nil || !strings.Contains(err.Error(), "lab") {
		t.Fatalf("without a lab: %v", err)
	}
	lab := &fakeLab{}
	e.Lab = lab
	if err := e.Run("fake", "relay-blackhole", o); err != nil {
		t.Fatal(err)
	}
	if r := need(t, rowsOf(e, "relay-blackhole"), "applicable"); r.Value != 0 || lab.holes != 0 {
		t.Fatalf("a hub-path stack: %v, %d black holes", r, lab.holes)
	}
	// The soak changes the network through the lab when it has one.
	if err := e.Run("fake", "soak", o); err != nil {
		t.Fatal(err)
	}
	if lab.flaps == 0 {
		t.Fatal("the soak made no network change")
	}
}

func TestNeedsRelay(t *testing.T) {
	e := fakeEnv(t)
	a, err := e.Start("fake", "peer", 0, nil)
	if err != nil {
		t.Fatalf("a peer that needs a relay was not given one: %v", err)
	}
	b, err := e.Start("fake", "peer", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.auto) != 1 {
		t.Fatalf("%d automatic relays, want one shared", len(e.auto))
	}
	stopAll([]*peer.Proc{a, b})
	e.StopAuto()
	if len(e.auto) != 0 {
		t.Fatal("StopAuto left a relay")
	}
}

func TestAnetDefaults(t *testing.T) {
	var o Options
	o.AnetDefaults()
	if o.Messages != 50 || o.HubIdle != time.Hour || o.SoakFor != 72*time.Hour || len(o.IdentitySets) != 3 || o.Outage != time.Minute || o.RetireWait != 35*time.Second {
		t.Fatalf("%+v", o)
	}
	o = Options{NoReply: -1}
	o.AnetDefaults()
	if o.NoReply != 0 {
		t.Fatal("a negative late-reply count must mean none")
	}
}

func TestStartBudget(t *testing.T) {
	if b := startBudget(0, nil); b != 3*time.Minute {
		t.Fatal(b)
	}
	if b := startBudget(20*time.Second, map[string]any{"opts": map[string]any{"identities": 1}}); b != 135*time.Second {
		t.Fatal(b)
	}
	if b := startBudget(3*time.Minute, map[string]any{"opts": map[string]any{"identities": 16.0}}); b != 360*time.Second {
		t.Fatal(b)
	}
	if b := startBudget(10*time.Minute, map[string]any{"opts": map[string]any{"identities": 16}}); b != 10*time.Minute {
		t.Fatal(b)
	}
}

package bench

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJudge(t *testing.T) {
	cases := []struct {
		t, b   float64
		pass   bool
		judged string
	}{
		{900, 660, true, "T and T-B"},
		{1120, 770, true, "T and T-B"},  // both bounds exactly
		{1130, 790, true, "T-B only"},   // B above 0.77 s: T is not judged
		{1121, 760, false, "T and T-B"}, // T over 1.12 s
		{1000, 600, false, "T and T-B"}, // T - B over 0.35 s
		{1300, 900, false, "T-B only"},
	}
	for _, c := range cases {
		if v := Judge(c.t, c.b); v.Pass != c.pass || v.Judged != c.judged {
			t.Errorf("T %v B %v: %+v", c.t, c.b, v)
		}
	}
	if m := median([]float64{3, math.NaN(), 1, 2}); m != 2 {
		t.Errorf("median %v", m)
	}
	if !math.IsNaN(median(nil)) {
		t.Error("median of nothing")
	}
}

// goirohFake makes the fake stack answer as the go-iroh peer too.
func goirohFake(t *testing.T, e *Env) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(e.BinDir, "peer-goiroh")); err != nil {
		t.Fatal(err)
	}
}

// TestAnetPeerThroughputHub: on the hub path (anet 0.3.x) everything is
// measured and reported, and the verdict says why it is not judged.
func TestAnetPeerThroughputHub(t *testing.T) {
	e := fakeEnv(t)
	goirohFake(t, e)
	o := shortOptions()
	o.ThroughputRuns = 2
	if err := e.Run("fake", "peer-throughput", o); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "peer-throughput")
	for _, m := range []string{"t_ms", "b_ms", "t_minus_b_ms", "payload_mbit_s", "envelope_bytes", "base64_t_ms", "received_ms"} {
		if r := need(t, rows, m); math.IsNaN(r.Value) {
			t.Errorf("%s is NaN: %+v", m, r)
		}
	}
	if b := need(t, rows, "b_ms"); b.Value != 20 {
		t.Errorf("baseline %v", b.Value)
	}
	v := need(t, rows, "verdict")
	if !math.IsNaN(v.Value) || !strings.Contains(v.Note, "hub path") || !strings.Contains(v.Note, "would be: pass") {
		t.Errorf("verdict on the hub path %+v", v)
	}
	if runs, _ := v.Params["runs"].([]map[string]any); len(runs) != 2 {
		t.Errorf("runs %v", v.Params["runs"])
	}
	// Without a lab there is no link to follow.
	if r := need(t, rows, "wire_tx_bytes"); !math.IsNaN(r.Value) {
		t.Errorf("wire on loopback %v", r.Value)
	}
}

// TestAnetPeerThroughputDirect: a direct path on a shaped link is judged,
// with the envelope from the peer link and the split from the wire.
func TestAnetPeerThroughputDirect(t *testing.T) {
	t.Setenv("NETBENCH_FAKE_P2P", "1")
	e := fakeEnv(t)
	goirohFake(t, e)
	e.LabRate = AcceptRate
	e.Counter = func(string, int) (float64, float64, error) { return 0, 0, nil }
	o := shortOptions()
	o.ThroughputRuns = 3
	if err := e.Run("fake", "peer-throughput", o); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(e, "peer-throughput")
	if v := need(t, rows, "verdict"); v.Value != 1 || !strings.Contains(v.Note, "judged T and T-B") {
		t.Errorf("verdict %+v", v)
	}
	if r := need(t, rows, "envelope_bytes"); r.Value != ThroughputPayload+3000 {
		t.Errorf("envelope %v", r.Value)
	}
	if r := need(t, rows, "split_transfer_ms"); r.Value != 15 {
		t.Errorf("transfer %v", r.Value)
	}
	if r := need(t, rows, "wire_tx_bytes"); r.Value != ThroughputPayload+90000 {
		t.Errorf("wire %v", r.Value)
	}
	// Unshaped: measured, not judged.
	e2 := fakeEnv(t)
	goirohFake(t, e2)
	if err := e2.Run("fake", "peer-throughput", o); err != nil {
		t.Fatal(err)
	}
	if v := need(t, rowsOf(e2, "peer-throughput"), "verdict"); !math.IsNaN(v.Value) || !strings.Contains(v.Note, "not shaped") {
		t.Errorf("unshaped verdict %+v", v)
	}
}

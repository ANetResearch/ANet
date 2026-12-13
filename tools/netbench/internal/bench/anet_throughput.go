package bench

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/ANetResearch/ANet/tools/netbench/internal/peer"
)

// Peer throughput acceptance of connectivity v2, 8.4 (rev 5).
const (
	// ThroughputPayload is the acceptance payload: 4 MiB of random bytes as
	// one binary attachment.
	ThroughputPayload = 4 << 20
	// AcceptRate is the shaped rate of the acceptance link.
	AcceptRate = "100mbit"
	acceptT    = 1120.0 // ms: 30 Mbit/s on the payload
	acceptOver = 350.0  // ms: T minus the transport baseline B
	acceptB    = 770.0  // ms: above this B, only T - B is judged
)

// Verdict is the judgement of one call against 8.4: T (submit to the
// sender's dack) and B (go-iroh moving the envelope's size on the same
// pair), in ms.
type Verdict struct {
	Pass   bool
	Judged string // "T and T-B", or "T-B only" when B exceeds 0.77 s
}

// Judge applies 8.4 (rev 5): pass when T <= 1.12 s and T - B <= 0.35 s;
// when B alone exceeds 0.77 s the link cannot carry 30 Mbit/s with 0.35 s
// of processing, and only T - B is judged.
func Judge(t, b float64) Verdict {
	if b > acceptB {
		return Verdict{Pass: t-b <= acceptOver, Judged: "T-B only"}
	}
	return Verdict{Pass: t <= acceptT && t-b <= acceptOver, Judged: "T and T-B"}
}

func median(v []float64) float64 {
	var s []float64
	for _, x := range v {
		if !math.IsNaN(x) {
			s = append(s, x)
		}
	}
	if len(s) == 0 {
		return math.NaN()
	}
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// tpRun is one acceptance call and what was measured around it.
type tpRun struct {
	T, Submit           float64 // ms after the submit call
	Path, By            string
	Envelope            float64 // bytes: the peer link's sent bytes, or the body of POST /relay/send
	WireTx, WireRx      float64 // the sender's link, until the confirmation
	PayStart, PayEnd    float64 // ms: the payload began to leave, had left
	Received            float64 // ms: the recipient's bench capability got the call
	T64                 float64 // the base64 variant (reported only)
	B                   float64 // go-iroh, the envelope's size, same pair of places
	Sender, Transfer    float64 // the split of T
	Receiver, Confirmed float64
}

// anetPeerThroughput measures the 4 MiB call of 8.4 (rev 5) on the lab
// topology that is up: per run, the call with the payload as a binary
// attachment until the sender's dack (T), the bytes on the sender's link
// and the split of T, the same bytes base64 in the arguments (reported
// only), and the go-iroh peer moving one stream of the envelope's size
// between the same places (B). The verdict is judged on the medians, and
// only on a direct path over a link shaped to 100 Mbit/s; otherwise the
// rows say why it was not judged.
func (e *Env) anetPeerThroughput(stack string, o Options) error {
	size := o.ThroughputBytes
	runs := max(o.ThroughputRuns, 1)
	r, err := e.Start(stack, "relay", 0, nil)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{r})
	a, b, err := e.anetPair(stack, r, nil)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{a, b})
	c, _, _, err := Dial(a, b, o.Timeout)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	// A configuration with peer links moves to the direct path first; the
	// hub path answers at once.
	_, _ = call(a, "wait_direct", map[string]any{"conn": c, "timeout_ms": o.Wait.Milliseconds()}, o.Wait+30*time.Second)
	wire := ""
	if e.Counter != nil {
		wire = "eth0" // the side's link inside its namespace
	}
	rs := make([]tpRun, runs)
	for i := range rs {
		x := &rs[i]
		args := map[string]any{"cap": "sink", "bytes": size, "wait": "confirmed"}
		if wire != "" {
			args["wire_dev"] = wire
		}
		m, err := sendMsg(a, c, args, 5*time.Minute)
		if err != nil {
			return fmt.Errorf("run %d: %w", i+1, err)
		}
		if m.Error != "" || math.IsNaN(m.Confirmed) {
			return fmt.Errorf("run %d: the call was not confirmed: %s %s", i+1, m.Error, m.Wait)
		}
		x.T, x.Path, x.By = m.Confirmed, m.Path, m.ConfirmedBy
		x.Submit = numOr(m.Raw, "submit_ms")
		x.Envelope = numOr(m.Raw, "peer_tx_bytes")
		if math.IsNaN(x.Envelope) {
			// The hub path: the body the sender posted to the hub.
			if evs, err := hubEvents(r, m.T0, "POST /relay/send"); err == nil {
				end := m.T0 + int64(m.Confirmed*1000)
				for _, ev := range evs {
					if ev.T1 <= end && ev.In > 0 && (math.IsNaN(x.Envelope) || ev.In > x.Envelope) {
						x.Envelope = ev.In
					}
				}
			}
		}
		x.WireTx, x.WireRx, x.PayStart, x.PayEnd = math.NaN(), math.NaN(), math.NaN(), math.NaN()
		if w, ok := m.Raw["wire"].(map[string]any); ok {
			x.WireTx, x.WireRx = numOr(w, "tx_bytes"), numOr(w, "rx_bytes")
			x.PayStart, x.PayEnd = numOr(w, "payload_start_ms"), numOr(w, "payload_end_ms")
		}
		x.Received = math.NaN()
		if rx, err := rxTimes(b, m.T0); err == nil {
			if t, ok := rx[m.IX]; ok {
				x.Received = float64(t-m.T0) / 1000
			}
		}
		x.Sender, x.Transfer = x.PayStart, x.PayEnd-x.PayStart
		x.Receiver, x.Confirmed = x.Received-x.PayEnd, x.T-x.Received
		// The base64 variant: the same bytes in the arguments.
		x.T64 = math.NaN()
		if m64, err := sendMsg(a, c, map[string]any{"cap": "sink64", "bytes": size, "wait": "confirmed"}, 5*time.Minute); err == nil && m64.Error == "" {
			x.T64 = m64.Confirmed
		}
	}
	env := median(func() []float64 {
		var v []float64
		for _, x := range rs {
			v = append(v, x.Envelope)
		}
		return v
	}())
	if math.IsNaN(env) {
		env = float64(size)
	}
	bs, bErr := e.goirohBaseline(int64(env), runs, o)
	for i := range rs {
		rs[i].B = math.NaN()
		if i < len(bs) {
			rs[i].B = bs[i]
		}
	}
	e.throughputRows(stack, size, int64(env), rs, bErr)
	return nil
}

// goirohBaseline starts the go-iroh peer on the places the anet pair used
// (peer 0 and peer 1, with a go-iroh relay on the relay host), waits for
// the direct path, and times runs streams of n bytes: B of 8.4.
func (e *Env) goirohBaseline(n int64, runs int, o Options) ([]float64, error) {
	none := map[string]any{"opts": map[string]any{}}
	r, err := e.Start("goiroh", "relay", 0, none)
	if err != nil {
		return nil, fmt.Errorf("go-iroh relay: %w", err)
	}
	defer stopAll([]*peer.Proc{r})
	start := func(i int) (*peer.Proc, error) {
		return e.Start("goiroh", "peer", i, map[string]any{"relay": r.Addr, "opts": map[string]any{}})
	}
	a, err := start(0)
	if err != nil {
		return nil, fmt.Errorf("go-iroh peer: %w", err)
	}
	defer stopAll([]*peer.Proc{a})
	b, err := start(1)
	if err != nil {
		return nil, fmt.Errorf("go-iroh peer: %w", err)
	}
	defer stopAll([]*peer.Proc{b})
	c, _, path, err := Dial(a, b, o.Timeout)
	if err != nil {
		return nil, fmt.Errorf("go-iroh dial: %w", err)
	}
	if path != "direct" {
		if _, err := call(a, "wait_direct", map[string]any{"conn": c, "timeout_ms": o.Wait.Milliseconds()}, o.Wait+30*time.Second); err != nil {
			return nil, fmt.Errorf("go-iroh: no direct path: %w", err)
		}
	}
	var out []float64
	for i := 0; i < runs; i++ {
		res, err := call(a, "send", map[string]any{"conn": c, "bytes": n}, 5*time.Minute)
		if err != nil {
			return out, fmt.Errorf("go-iroh send: %w", err)
		}
		v, _ := peer.Num(res, "ms")
		out = append(out, v)
	}
	return out, nil
}

func (e *Env) throughputRows(stack string, size, env int64, rs []tpRun, bErr error) {
	col := func(f func(tpRun) float64) []float64 {
		v := make([]float64, len(rs))
		for i, x := range rs {
			v[i] = f(x)
		}
		return v
	}
	T, B := median(col(func(x tpRun) float64 { return x.T })), median(col(func(x tpRun) float64 { return x.B }))
	path := rs[0].Path
	for _, x := range rs {
		if x.Path != path {
			path = "mixed"
		}
	}
	runs := make([]map[string]any, len(rs))
	for i, x := range rs {
		v := Judge(x.T, x.B)
		runs[i] = map[string]any{"t_ms": x.T, "b_ms": nanNil(x.B), "submit_ms": nanNil(x.Submit), "path": x.Path, "confirmed_by": x.By,
			"envelope_bytes": nanNil(x.Envelope), "wire_tx_bytes": nanNil(x.WireTx), "wire_rx_bytes": nanNil(x.WireRx),
			"base64_t_ms": nanNil(x.T64), "pass": v.Pass && !math.IsNaN(x.B), "judged": v.Judged}
	}
	params := map[string]any{"payload_bytes": size, "envelope_bytes": env, "runs": runs, "path": path, "lab_rate": e.LabRate}
	add := func(metric string, v float64, unit, note string) {
		e.add(Row{Stack: stack, Scenario: "peer-throughput", Metric: metric, Value: v, Unit: unit, Params: params, Note: note})
	}
	add("t_ms", T, "ms", "median of the runs: submit call to the sending daemon's confirmation by dack, payload as a binary attachment")
	bNote := "median: the go-iroh peer moving one stream of the envelope's size between the same places"
	if bErr != nil {
		bNote = "the baseline did not complete: " + bErr.Error()
	}
	add("b_ms", B, "ms", bNote)
	add("t_minus_b_ms", T-B, "ms", "")
	add("payload_mbit_s", float64(size)*8/(T/1000)/1e6, "Mbit/s", "on the payload: 4,194,304 x 8 bits / T")
	add("envelope_bytes", float64(env), "B", "the peer link's sent bytes for the call, or the body of POST /relay/send on the hub path")
	add("wire_tx_bytes", median(col(func(x tpRun) float64 { return x.WireTx })), "B", "the sender's link until the confirmation (lab interface counters)")
	add("received_ms", median(col(func(x tpRun) float64 { return x.Received })), "ms", "submit until the recipient's bench capability got the call")
	add("split_sender_ms", median(col(func(x tpRun) float64 { return x.Sender })), "ms", "submit until the payload began to leave the sender's link")
	add("split_transfer_ms", median(col(func(x tpRun) float64 { return x.Transfer })), "ms", "while the payload left the sender's link")
	add("split_receiver_ms", median(col(func(x tpRun) float64 { return x.Receiver })), "ms", "until the recipient's bench capability got the call (on the hub path, the recipient's poll and download included)")
	add("split_confirm_ms", median(col(func(x tpRun) float64 { return x.Confirmed })), "ms", "until the sender held the dack")
	add("base64_t_ms", median(col(func(x tpRun) float64 { return x.T64 })), "ms", "reported, not judged: the same bytes base64 in the arguments")
	v := Judge(T, B)
	verdict, note := 0.0, "judged "+v.Judged+" on the medians"
	if v.Pass {
		verdict = 1
	}
	switch {
	case math.IsNaN(B):
		verdict, note = math.NaN(), "not judged: no transport baseline"
	case path != "direct":
		verdict, note = math.NaN(), fmt.Sprintf("not judged: the call took the %s path; the acceptance is a direct-path call (would be: %s)", path, passWord(v))
	case e.LabRate != AcceptRate:
		verdict, note = math.NaN(), fmt.Sprintf("not judged: the lab is not shaped to %s (would be: %s)", AcceptRate, passWord(v))
	}
	add("verdict", verdict, "", note)
}

func passWord(v Verdict) string {
	if v.Pass {
		return "pass, " + v.Judged
	}
	return "fail, " + v.Judged
}

func nanNil(v float64) any {
	if math.IsNaN(v) {
		return nil
	}
	return v
}

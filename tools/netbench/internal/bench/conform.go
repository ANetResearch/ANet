package bench

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ANetResearch/ANet/tools/netbench/internal/peer"
)

// Fail records that a scenario could not run.
func (e *Env) Fail(stack, scenario string, err error) {
	e.add(Row{Stack: stack, Scenario: scenario, Metric: "error", Value: math.NaN(), Unit: "", Note: err.Error()})
}

// MarshalJSON writes a value that is not a number (a timeout, a failure) as null.
func (r Row) MarshalJSON() ([]byte, error) {
	type plain Row
	v := any(r.Value)
	if math.IsNaN(r.Value) || math.IsInf(r.Value, 0) {
		v = nil
	}
	return json.Marshal(struct {
		plain
		Value any `json:"value"`
	}{plain(r), v})
}

// UnmarshalJSON reads null as NaN.
func (r *Row) UnmarshalJSON(b []byte) error {
	type plain Row
	var aux struct {
		plain
		Value *float64 `json:"value"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*r = Row(aux.plain)
	r.Value = math.NaN()
	if aux.Value != nil {
		r.Value = *aux.Value
	}
	return nil
}

// Conform exercises every request of the protocol on the loopback interface
// and returns the number of failed checks.
func Conform(e *Env, stack string) int {
	defer e.StopAuto()
	failed := 0
	check := func(name string, err error) bool {
		if err != nil {
			failed++
			fmt.Fprintf(e.Log, "FAIL %-28s %v\n", name, err)
			return false
		}
		fmt.Fprintf(e.Log, "ok   %s\n", name)
		return true
	}
	a, err := e.Start(stack, "peer", 0, nil)
	if !check("start A", err) {
		return failed
	}
	b, err := e.Start(stack, "peer", 1, nil)
	if !check("start B", err) {
		a.Stop()
		return failed
	}
	defer stopAll([]*peer.Proc{a, b})
	check("start returns peer_id and addr", nonEmpty(a.PeerID, a.Addr, b.PeerID, b.Addr))

	conn, _, path, err := Dial(b, a, 15*time.Second)
	if !check("dial B->A", err) {
		return failed
	}
	check("dial path is known", oneOf(path, Paths...))
	res, err := call(b, "path", map[string]any{"conn": conn}, 10*time.Second)
	if check("path", err) {
		check("path value", oneOf(peer.Str(res, "path"), Paths...))
	}
	if path == "direct" {
		_, err = call(b, "wait_direct", map[string]any{"conn": conn, "timeout_ms": 1000}, 15*time.Second)
		check("wait_direct on a direct connection", err)
	}
	res, err = call(b, "rtt", map[string]any{"conn": conn, "size": 64, "count": 10}, time.Minute)
	if check("rtt", err) {
		n := 0
		if s, ok := res["samples_ms"].([]any); ok {
			n = len(s)
		}
		check("rtt returns 10 samples", expect(n == 10, "got %d", n))
	}
	_, err = call(b, "rtt", map[string]any{"conn": conn, "size": 0, "count": 3}, time.Minute)
	check("rtt with empty frames", err)
	res, err = call(b, "send", map[string]any{"conn": conn, "bytes": 1 << 20, "chunk": 65536}, 5*time.Minute)
	if check("send 1 MiB", err) {
		got, _ := peer.Num(res, "bytes")
		check("receiver counted 1 MiB", expect(got == 1<<20, "counted %.0f", got))
	}
	res, err = call(b, "send", map[string]any{"conn": conn, "bytes": 0, "chunk": 65536}, time.Minute)
	if check("send 0 bytes", err) {
		got, _ := peer.Num(res, "bytes")
		check("receiver counted 0", expect(got == 0, "counted %.0f", got))
	}
	res, err = call(b, "hold", map[string]any{"conn": conn, "streams": 10}, time.Minute)
	if check("hold 10 streams", err) {
		n, _ := peer.Num(res, "open")
		check("hold opened 10", expect(n == 10, "opened %.0f", n))
	}
	res, err = call(b, "stats", nil, 10*time.Second)
	if check("stats", err) {
		_, hasRSS := peer.Num(res, "rss_kb")
		check("stats rss_kb", expect(hasRSS, "missing"))
		_, hasConns := peer.Num(res, "conns")
		check("stats conns", expect(hasConns, "missing"))
	}
	_, err = call(b, "close", map[string]any{"conn": conn}, 10*time.Second)
	check("close", err)
	_, err = call(b, "rtt", map[string]any{"conn": conn, "size": 8, "count": 1}, 30*time.Second)
	check("closed handle is refused", expect(err != nil, "a closed connection still answered"))
	c2, _, _, err := Dial(a, b, 15*time.Second)
	if check("dial A->B", err) {
		_, err = call(a, "send", map[string]any{"conn": c2, "bytes": 1 << 20, "chunk": 65536}, 5*time.Minute)
		check("send A->B", err)
	}
	_, err = call(a, "no-such-op", nil, 10*time.Second)
	check("unknown op is refused", expect(err != nil, "accepted"))

	r, err := e.Start(stack, "relay", 0, nil)
	switch {
	case errors.Is(err, peer.ErrUnsupported):
		fmt.Fprintf(e.Log, "--   relay: the stack has none\n")
	case check("start relay", err):
		procs := []*peer.Proc{r}
		ra, err1 := e.Start(stack, "peer", 2, map[string]any{"relay": r.Addr, "direct": false})
		rb, err2 := e.Start(stack, "peer", 3, map[string]any{"relay": r.Addr, "direct": false})
		procs = append(procs, ra, rb)
		if check("start peers on the relay", errors.Join(err1, err2)) {
			time.Sleep(2 * time.Second)
			rc, _, _, err := Dial(rb, ra, 30*time.Second)
			if check("dial through the relay", err) {
				_, err = call(rb, "send", map[string]any{"conn": rc, "bytes": 1 << 20, "chunk": 65536}, 5*time.Minute)
				check("send through the relay", err)
			}
		}
		stopAll(procs)
	}

	_, err = call(a, "stop", nil, 10*time.Second)
	check("stop", err)
	deadline := time.Now().Add(10 * time.Second)
	for !a.Exited() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	check("process exits after stop", expect(a.Exited(), "still running"))
	return failed
}

// Paths are the values a peer may report as the path of a connection:
// "hub" is the mailbox of a hub-based stack (PROTOCOL.md).
var Paths = []string{"direct", "relay", "overlay", "hub", "unknown"}

func nonEmpty(v ...string) error {
	for _, s := range v {
		if s == "" {
			return errors.New("empty")
		}
	}
	return nil
}

func oneOf(v string, set ...string) error {
	for _, s := range set {
		if v == s {
			return nil
		}
	}
	return fmt.Errorf("%q", v)
}

func expect(ok bool, format string, a ...any) error {
	if ok {
		return nil
	}
	return fmt.Errorf(format, a...)
}

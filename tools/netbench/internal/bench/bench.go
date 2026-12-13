// Package bench runs the scenarios of ANet-Network-Bench against bench peers
// (PROTOCOL.md) and records one row per measured value.
package bench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/tools/netbench/internal/peer"
)

// Row is one measured value.
type Row struct {
	Stack    string         `json:"stack"`
	Scenario string         `json:"scenario"`
	Metric   string         `json:"metric"`
	Value    float64        `json:"value"`
	Unit     string         `json:"unit"`
	Params   map[string]any `json:"params,omitempty"`
	Note     string         `json:"note,omitempty"`
}

// Place says where the n-th process of a role runs: its network namespace
// ("" for the driver's own) and the address it binds and advertises.
type Place func(role string, n int) (netns, ip string)

// Loopback places every process on 127.0.0.1 in the driver's namespace.
func Loopback(string, int) (string, string) { return "", "127.0.0.1" }

// Env is what a scenario needs.
type Env struct {
	BinDir string
	User   string
	Log    io.Writer
	Place  Place
	Opts   map[string]any // stack options passed in every start
	// Counter reads the bytes on the uplink of the side a role runs on (the
	// namespace lab); nil on the loopback.
	Counter func(role string, n int) (tx, rx float64, err error)
	// Lab changes the namespace lab during a scenario (nil on the loopback).
	Lab LabCtl
	// LabRate is the shaped rate of the lab's links ("" when unshaped).
	LabRate string

	// StartTimeout bounds one start request (default 3 minutes: a hub-based
	// peer starts daemons and registers them at its hub first).
	StartTimeout time.Duration

	mu   sync.Mutex
	rows []Row
	seq  int
	auto map[string]*peer.Proc // relays started for stacks whose peers need one
}

// Rows returns what was recorded.
func (e *Env) Rows() []Row {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Row(nil), e.rows...)
}

func (e *Env) add(r Row) {
	e.mu.Lock()
	e.rows = append(e.rows, r)
	e.mu.Unlock()
	fmt.Fprintf(e.Log, "  %-9s %-10s %-34s %12.3f %s\n", r.Stack, r.Scenario, r.Metric, r.Value, r.Unit)
}

func (e *Env) bin(stack string) string { return filepath.Join(e.BinDir, "peer-"+stack) }

// Start launches one peer and sends start. A peer that answers
// needs_relay (a hub-based stack started without a relay) is started again
// with the relay this Env keeps for that stack, which is started on first
// use and stopped by StopAuto.
func (e *Env) Start(stack, role string, n int, args map[string]any) (*peer.Proc, error) {
	p, err := e.start(stack, role, n, args)
	if !errors.Is(err, peer.ErrNeedsRelay) || role == "relay" || args["relay"] != nil {
		return p, err
	}
	r, err := e.AutoRelay(stack)
	if err != nil {
		return nil, fmt.Errorf("the stack needs a relay: %w", err)
	}
	a := map[string]any{"relay": r.Addr}
	for k, v := range args {
		a[k] = v
	}
	return e.start(stack, role, n, a)
}

// AutoRelay returns the relay this Env runs for a stack whose peers need
// one, starting it on first use.
func (e *Env) AutoRelay(stack string) (*peer.Proc, error) {
	e.mu.Lock()
	r := e.auto[stack]
	e.mu.Unlock()
	if r != nil {
		return r, nil
	}
	r, err := e.start(stack, "relay", 0, nil)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.auto == nil {
		e.auto = map[string]*peer.Proc{}
	}
	e.auto[stack] = r
	e.mu.Unlock()
	return r, nil
}

// StopAuto stops the relays AutoRelay started.
func (e *Env) StopAuto() {
	e.mu.Lock()
	var ps []*peer.Proc
	for k, r := range e.auto {
		ps = append(ps, r)
		delete(e.auto, k)
	}
	e.mu.Unlock()
	stopAll(ps)
}

func (e *Env) start(stack, role string, n int, args map[string]any) (*peer.Proc, error) {
	ns, ip := e.Place(role, n)
	e.mu.Lock()
	e.seq++
	label := fmt.Sprintf("%s/%s%d", stack, role, e.seq)
	e.mu.Unlock()
	p, err := peer.Start(peer.Options{Bin: e.bin(stack), NetNS: ns, User: e.User, Log: e.Log, Label: label})
	if err != nil {
		return nil, err
	}
	a := map[string]any{"role": "peer", "listen_ip": ip}
	if role == "relay" {
		a["role"] = "relay"
	}
	if len(e.Opts) > 0 {
		a["opts"] = e.Opts
	}
	for k, v := range args {
		a[k] = v
	}
	res, err := p.Call(context.Background(), "start", a, startBudget(e.StartTimeout, a))
	if err != nil {
		p.Stop()
		return nil, err
	}
	p.PeerID, p.Addr = peer.Str(res, "peer_id"), peer.Str(res, "addr")
	return p, nil
}

// startBudget is how long a start request may take: StartTimeout (default
// 3 minutes), and for a peer that starts many identities (the anet stack's
// option "identities") the peer's own bound of 60 s plus 15 s per identity,
// plus a minute, since each identity registers at its hub.
func startBudget(base time.Duration, args map[string]any) time.Duration {
	if base <= 0 {
		base = 3 * time.Minute
	}
	o, _ := args["opts"].(map[string]any)
	var n float64
	switch v := o["identities"].(type) {
	case int:
		n = float64(v)
	case float64:
		n = v
	}
	if b := time.Duration(120+15*n) * time.Second; n > 0 && b > base {
		return b
	}
	return base
}

func stopAll(ps []*peer.Proc) {
	var wg sync.WaitGroup
	for _, p := range ps {
		if p == nil {
			continue
		}
		wg.Add(1)
		go func(p *peer.Proc) { defer wg.Done(); p.Stop() }(p)
	}
	wg.Wait()
}

func call(p *peer.Proc, op string, args map[string]any, timeout time.Duration) (map[string]any, error) {
	return p.Call(context.Background(), op, args, timeout)
}

// Dial opens a connection from a to b.
func Dial(a, b *peer.Proc, timeout time.Duration) (conn string, ms float64, path string, err error) {
	res, err := call(a, "dial", map[string]any{"addr": b.Addr, "timeout_ms": timeout.Milliseconds(), "fresh": true}, timeout+10*time.Second)
	if err != nil {
		return "", 0, "", err
	}
	ms, _ = peer.Num(res, "ms")
	return peer.Str(res, "conn"), ms, peer.Str(res, "path"), nil
}

type statsResult struct {
	rss     float64
	hasRSS  bool
	tx, rx  float64
	hasWire bool
}

func stats(p *peer.Proc) (statsResult, error) {
	res, err := call(p, "stats", nil, 30*time.Second)
	if err != nil {
		return statsResult{}, err
	}
	var s statsResult
	s.rss, s.hasRSS = peer.Num(res, "rss_kb")
	if w, ok := res["wire"].(map[string]any); ok {
		tx, ok1 := peer.Num(w, "tx")
		rx, ok2 := peer.Num(w, "rx")
		s.tx, s.rx, s.hasWire = tx, rx, ok1 && ok2
	}
	return s, nil
}

// Percentile of sorted samples (nearest rank).
func Percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return math.NaN()
	}
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

func (e *Env) dist(stack, scenario, metric string, samples []float64, params map[string]any) {
	s := append([]float64(nil), samples...)
	sort.Float64s(s)
	for _, p := range []float64{50, 95, 99} {
		e.add(Row{Stack: stack, Scenario: scenario, Metric: fmt.Sprintf("%s.p%.0f", metric, p), Value: Percentile(s, p), Unit: "ms", Params: params})
	}
}

// Options of a run.
type Options struct {
	Warm      int           // warm dials per stack
	Cold      int           // cold pairs per stack
	RTTCount  int           // round trips
	Sizes     []int64       // throughput sizes
	Neighbors []int         // idle scenario
	IdleFor   time.Duration // idle window for keep-alive traffic
	Agents    []int         // agents scenario
	Hops      []int         // multihop scenario
	Relayed   int64         // bytes sent through the relay scenario
	Timeout   time.Duration // per dial
	Wait      time.Duration // wait_direct limit
	PortBase  int           // first fixed port for scenarios that need known ports
	RelayRuns int           // fresh endpoint pairs in the relay scenario

	// The anet scenarios (anet_scenarios.go).
	Messages        int           // push: messages with an immediate reply
	NoReply         int           // push: messages whose reply comes after NoReplyDelay
	NoReplyDelay    time.Duration // push: how late that reply comes
	IdentitySets    []int         // idle-hub: identities per node
	HubIdle         time.Duration // idle-hub: counting window
	IdleSettle      time.Duration // idle-hub: wait after the node is up, before counting
	Outage          time.Duration // failover*: how long the home hub stays down
	Probe           time.Duration // failover-7h: interval between probes
	Dials           int           // loss-dial: dials to the known peer
	SoakFor         time.Duration // soak: length of the run
	SoakEvery       time.Duration // soak: interval between messages
	SoakChange      time.Duration // soak: interval between network changes (lab)
	Pairs           int           // p2p-matrix, relay-blackhole: fresh pairs
	PairMessages    int           // p2p-matrix: messages per pair
	MatrixBytes     int64         // p2p-matrix: size of one larger message on the first pair (negative: none)
	ThroughputBytes int64         // peer-throughput: the payload (default 4 MiB, the acceptance size)
	ThroughputRuns  int           // peer-throughput: calls per run, each with its own baseline (default 3)
	RetireWait      time.Duration // relay-blackhole: wait after the direct path, for the relay path's retirement
}

// AnetDefaults fills the anet scenario options that are zero with the
// values of the specification (section 8.3).
func (o *Options) AnetDefaults() {
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	defD := func(v *time.Duration, d time.Duration) {
		if *v == 0 {
			*v = d
		}
	}
	def(&o.Messages, 50)
	def(&o.NoReply, 5)
	if o.NoReply < 0 {
		o.NoReply = 0
	}
	defD(&o.NoReplyDelay, 10*time.Second)
	if len(o.IdentitySets) == 0 {
		o.IdentitySets = []int{1, 4, 16}
	}
	defD(&o.HubIdle, time.Hour)
	defD(&o.IdleSettle, 30*time.Second)
	defD(&o.Outage, time.Minute)
	defD(&o.Probe, 5*time.Minute)
	def(&o.Dials, 30)
	defD(&o.SoakFor, 72*time.Hour)
	defD(&o.SoakEvery, time.Minute)
	defD(&o.SoakChange, time.Hour)
	def(&o.Pairs, 5)
	def(&o.PairMessages, 5)
	if o.MatrixBytes == 0 {
		o.MatrixBytes = 4 << 20
	}
	if o.ThroughputBytes <= 0 {
		o.ThroughputBytes = ThroughputPayload
	}
	def(&o.ThroughputRuns, 3)
	defD(&o.RetireWait, 35*time.Second)
	if o.Timeout == 0 {
		o.Timeout = 15 * time.Second
	}
}

// Scenario names in run order.
var Scenarios = []string{"connect", "rtt", "throughput", "idle", "agents", "relay", "multihop"}

// Run runs one scenario for one stack.
func (e *Env) Run(stack, scenario string, o Options) error {
	defer e.StopAuto()
	if run, ok := anetScenarios[scenario]; ok {
		return run(e, stack, o)
	}
	switch scenario {
	case "connect":
		return e.connect(stack, o)
	case "rtt":
		return e.rtt(stack, o)
	case "throughput":
		return e.throughput(stack, o)
	case "idle":
		return e.idle(stack, o)
	case "agents":
		return e.agents(stack, o)
	case "relay":
		return e.relay(stack, o)
	case "multihop":
		return e.multihop(stack, o)
	}
	return fmt.Errorf("unknown scenario %q", scenario)
}

func (e *Env) pair(stack string) (a, b *peer.Proc, err error) {
	a, err = e.Start(stack, "peer", 0, nil)
	if err != nil {
		return nil, nil, err
	}
	b, err = e.Start(stack, "peer", 1, nil)
	if err != nil {
		a.Stop()
		return nil, nil, err
	}
	return a, b, nil
}

// connect: warm dials between two running endpoints (a new connection each
// time) and cold dials between endpoints that have never connected.
func (e *Env) connect(stack string, o Options) error {
	a, b, err := e.pair(stack)
	if err != nil {
		return err
	}
	var warm []float64
	var path string
	for i := 0; i < o.Warm; i++ {
		c, ms, p, err := Dial(b, a, o.Timeout)
		if err != nil {
			stopAll([]*peer.Proc{a, b})
			return err
		}
		path = p
		warm = append(warm, ms)
		_, _ = call(b, "close", map[string]any{"conn": c}, 10*time.Second)
	}
	stopAll([]*peer.Proc{a, b})
	e.dist(stack, "connect", "warm", warm, map[string]any{"n": o.Warm, "path": path})
	var cold []float64
	for i := 0; i < o.Cold; i++ {
		a, b, err := e.pair(stack)
		if err != nil {
			return err
		}
		_, ms, _, err := Dial(b, a, o.Timeout)
		stopAll([]*peer.Proc{a, b})
		if err != nil {
			return err
		}
		cold = append(cold, ms)
	}
	e.dist(stack, "connect", "cold", cold, map[string]any{"n": o.Cold})
	return nil
}

func (e *Env) rtt(stack string, o Options) error {
	a, b, err := e.pair(stack)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{a, b})
	c, _, path, err := Dial(b, a, o.Timeout)
	if err != nil {
		return err
	}
	res, err := call(b, "rtt", map[string]any{"conn": c, "size": 64, "count": o.RTTCount}, 5*time.Minute)
	if err != nil {
		return err
	}
	var s []float64
	if raw, ok := res["samples_ms"].([]any); ok {
		for _, v := range raw {
			if f, ok := v.(float64); ok {
				s = append(s, f)
			}
		}
	}
	e.dist(stack, "rtt", "rtt64", s, map[string]any{"n": len(s), "path": path})
	return nil
}

func (e *Env) throughput(stack string, o Options) error {
	a, b, err := e.pair(stack)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{a, b})
	c, _, path, err := Dial(b, a, o.Timeout)
	if err != nil {
		return err
	}
	for _, size := range o.Sizes {
		res, err := call(b, "send", map[string]any{"conn": c, "bytes": size, "chunk": 65536}, 30*time.Minute)
		if err != nil {
			return err
		}
		ms, _ := peer.Num(res, "ms")
		got, _ := peer.Num(res, "bytes")
		if int64(got) != size {
			return fmt.Errorf("send %d: the receiver counted %.0f bytes", size, got)
		}
		e.add(Row{Stack: stack, Scenario: "throughput", Metric: "send." + sizeName(size), Value: float64(size) * 8 / (ms / 1000) / 1e6,
			Unit: "Mbit/s", Params: map[string]any{"bytes": size, "ms": ms, "path": path}})
	}
	return nil
}

// idle: one centre endpoint with N neighbours, each holding one stream.
// Resident memory per neighbour and keep-alive traffic per connection.
func (e *Env) idle(stack string, o Options) error {
	for _, n := range o.Neighbors {
		if err := e.idleOnce(stack, n, o); err != nil {
			return fmt.Errorf("%d neighbours: %w", n, err)
		}
	}
	return nil
}

func (e *Env) idleOnce(stack string, n int, o Options) error {
	center, err := e.Start(stack, "center", 0, nil)
	if err != nil {
		return err
	}
	procs := []*peer.Proc{center}
	defer func() { stopAll(procs) }()
	time.Sleep(2 * time.Second)
	base, err := stats(center)
	if err != nil {
		return err
	}
	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			p, err := e.Start(stack, "neighbor", i, nil)
			if err == nil {
				mu.Lock()
				procs = append(procs, p)
				mu.Unlock()
				var c string
				if c, _, _, err = Dial(p, center, o.Timeout); err == nil {
					_, err = call(p, "hold", map[string]any{"conn": c, "streams": 1}, 60*time.Second)
				}
			}
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	time.Sleep(5 * time.Second)
	loaded, err := stats(center)
	if err != nil {
		return err
	}
	params := map[string]any{"neighbors": n}
	if base.hasRSS && loaded.hasRSS {
		e.add(Row{Stack: stack, Scenario: "idle", Metric: "rss.base", Value: base.rss, Unit: "KiB", Params: params})
		e.add(Row{Stack: stack, Scenario: "idle", Metric: fmt.Sprintf("rss.per_neighbor.n%d", n), Value: (loaded.rss - base.rss) / float64(n), Unit: "KiB", Params: params})
	}
	if o.IdleFor <= 0 {
		return nil
	}
	w0, err := stats(center)
	if err != nil {
		return err
	}
	var l0tx, l0rx float64
	useLab := e.Counter != nil
	if useLab {
		if l0tx, l0rx, err = e.Counter("center", 0); err != nil {
			return err
		}
	}
	time.Sleep(o.IdleFor)
	w1, err := stats(center)
	if err != nil {
		return err
	}
	params = map[string]any{"neighbors": n, "window_s": o.IdleFor.Seconds()}
	if useLab {
		l1tx, l1rx, err := e.Counter("center", 0)
		if err != nil {
			return err
		}
		perHour := ((l1tx - l0tx) + (l1rx - l0rx)) / o.IdleFor.Hours() / float64(n)
		e.add(Row{Stack: stack, Scenario: "idle", Metric: fmt.Sprintf("keepalive.per_conn.n%d", n), Value: perHour / 1024, Unit: "KiB/h",
			Params: params, Note: "bytes on the centre's uplink (IP and transport headers included), both directions"})
	} else if w0.hasWire && w1.hasWire {
		perHour := ((w1.tx - w0.tx) + (w1.rx - w0.rx)) / o.IdleFor.Hours() / float64(n)
		e.add(Row{Stack: stack, Scenario: "idle", Metric: fmt.Sprintf("keepalive.per_conn.n%d", n), Value: perHour / 1024, Unit: "KiB/h",
			Params: params, Note: "bytes counted by the stack at the centre, both directions"})
	}
	return nil
}

// agents: M logical agents on one device, either as M streams over one
// endpoint and one connection, or as M endpoints with one connection each.
func (e *Env) agents(stack string, o Options) error {
	for _, m := range o.Agents {
		if err := e.agentsShared(stack, m, o); err != nil {
			return fmt.Errorf("shared %d: %w", m, err)
		}
		if err := e.agentsSeparate(stack, m, o); err != nil {
			return fmt.Errorf("separate %d: %w", m, err)
		}
	}
	return nil
}

func (e *Env) agentsShared(stack string, m int, o Options) error {
	center, dev, err := e.pair(stack)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{center, dev})
	c, _, _, err := Dial(dev, center, o.Timeout)
	if err != nil {
		return err
	}
	time.Sleep(time.Second)
	b0, err := stats(dev)
	if err != nil {
		return err
	}
	if _, err := call(dev, "hold", map[string]any{"conn": c, "streams": m}, 5*time.Minute); err != nil {
		return err
	}
	time.Sleep(3 * time.Second)
	b1, err := stats(dev)
	if err != nil {
		return err
	}
	if b0.hasRSS && b1.hasRSS {
		e.add(Row{Stack: stack, Scenario: "agents", Metric: fmt.Sprintf("shared.device_rss.m%d", m), Value: b1.rss, Unit: "KiB",
			Params: map[string]any{"agents": m}, Note: "one endpoint, one connection, one stream per agent"})
	}
	return nil
}

func (e *Env) agentsSeparate(stack string, m int, o Options) error {
	center, err := e.Start(stack, "center", 0, nil)
	if err != nil {
		return err
	}
	procs := []*peer.Proc{center}
	defer func() { stopAll(procs) }()
	for i := 0; i < m; i++ {
		p, err := e.Start(stack, "agent", i, nil)
		if err != nil {
			return err
		}
		procs = append(procs, p)
		c, _, _, err := Dial(p, center, o.Timeout)
		if err != nil {
			return err
		}
		if _, err := call(p, "hold", map[string]any{"conn": c, "streams": 1}, time.Minute); err != nil {
			return err
		}
	}
	time.Sleep(3 * time.Second)
	total := 0.0
	for _, p := range procs[1:] {
		s, err := stats(p)
		if err != nil {
			return err
		}
		if !s.hasRSS {
			return nil
		}
		total += s.rss
	}
	e.add(Row{Stack: stack, Scenario: "agents", Metric: fmt.Sprintf("separate.device_rss.m%d", m), Value: total, Unit: "KiB",
		Params: map[string]any{"agents": m}, Note: "one endpoint (process) per agent"})
	return nil
}

// relay: two endpoints that know only each other's identity and a relay,
// started fresh for every run (stacks remember the paths of peers they met).
// Time to connect through the relay, the share of runs that reached a
// direct path and the time it took, and a transfer on the final path.
func (e *Env) relay(stack string, o Options) error {
	r, err := e.Start(stack, "relay", 0, nil)
	if errors.Is(err, peer.ErrUnsupported) {
		e.add(Row{Stack: stack, Scenario: "relay", Metric: "supported", Value: 0, Unit: "bool", Note: "the stack has no relay"})
		return nil
	}
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{r})
	runs := o.RelayRuns
	if runs < 1 {
		runs = 1
	}
	var dials, toDirect []float64
	direct, failed := 0, 0
	var lastErr error
	for i := 0; i < runs; i++ {
		last := i == runs-1
		d, td, ok, err := e.relayOnce(stack, r, o, last)
		if err != nil {
			failed++
			lastErr = err
			fmt.Fprintf(e.Log, "   relay run %d: %v\n", i+1, err)
			continue
		}
		dials = append(dials, d)
		if ok {
			direct++
			toDirect = append(toDirect, td)
		}
	}
	params := map[string]any{"runs": runs, "failed": failed}
	if len(dials) == 0 {
		return fmt.Errorf("no run connected: %v", lastErr)
	}
	sort.Float64s(dials)
	e.add(Row{Stack: stack, Scenario: "relay", Metric: "dial.p50", Value: Percentile(dials, 50), Unit: "ms", Params: params})
	e.add(Row{Stack: stack, Scenario: "relay", Metric: "connected", Value: float64(len(dials)) / float64(runs) * 100, Unit: "%", Params: params})
	e.add(Row{Stack: stack, Scenario: "relay", Metric: "direct", Value: float64(direct) / float64(runs) * 100, Unit: "%", Params: params,
		Note: "runs whose connection reached a direct path within " + o.Wait.String()})
	if len(toDirect) > 0 {
		sort.Float64s(toDirect)
		e.add(Row{Stack: stack, Scenario: "relay", Metric: "to_direct.p50", Value: Percentile(toDirect, 50), Unit: "ms", Params: params})
	} else {
		e.add(Row{Stack: stack, Scenario: "relay", Metric: "to_direct.p50", Value: math.NaN(), Unit: "ms", Params: params, Note: "no direct path in any run"})
	}
	return nil
}

func (e *Env) relayOnce(stack string, r *peer.Proc, o Options, transfer bool) (dialMS, toDirectMS float64, direct bool, err error) {
	a, err := e.Start(stack, "peer", 0, map[string]any{"relay": r.Addr, "direct": false})
	if err != nil {
		return 0, 0, false, err
	}
	b, err := e.Start(stack, "peer", 1, map[string]any{"relay": r.Addr, "direct": false})
	if err != nil {
		a.Stop()
		return 0, 0, false, err
	}
	defer stopAll([]*peer.Proc{a, b})
	time.Sleep(2 * time.Second)
	c, ms, _, err := Dial(b, a, o.Timeout)
	if err != nil {
		return 0, 0, false, err
	}
	res, werr := call(b, "wait_direct", map[string]any{"conn": c, "timeout_ms": o.Wait.Milliseconds()}, o.Wait+15*time.Second)
	if werr == nil {
		toDirectMS, _ = peer.Num(res, "ms")
		direct = true
	}
	if transfer {
		pr, _ := call(b, "path", map[string]any{"conn": c}, 10*time.Second)
		res, err := call(b, "send", map[string]any{"conn": c, "bytes": o.Relayed, "chunk": 65536}, 10*time.Minute)
		if err == nil {
			sms, _ := peer.Num(res, "ms")
			e.add(Row{Stack: stack, Scenario: "relay", Metric: "send." + sizeName(o.Relayed), Value: float64(o.Relayed) * 8 / (sms / 1000) / 1e6, Unit: "Mbit/s",
				Params: map[string]any{"path": peer.Str(pr, "path")}})
		}
	}
	return ms, toDirectMS, direct, nil
}

// multihop: a chain of overlay nodes, each linked only to its predecessor;
// round trip from the last node to the first.
func (e *Env) multihop(stack string, o Options) error {
	for _, h := range o.Hops {
		if err := e.chain(stack, h, o); err != nil {
			if errors.Is(err, peer.ErrUnsupported) {
				e.add(Row{Stack: stack, Scenario: "multihop", Metric: "supported", Value: 0, Unit: "bool"})
				return nil
			}
			return fmt.Errorf("%d hops: %w", h, err)
		}
	}
	return nil
}

func (e *Env) chain(stack string, hops int, o Options) error {
	procs := []*peer.Proc{}
	defer func() { stopAll(procs) }()
	// Each node listens on a known port and links only to its predecessor
	// (opts.links); no node lists direct addresses, so the end-to-end dial
	// has to be routed through the overlay.
	base := o.PortBase + 100*hops
	prevLink := ""
	for i := 0; i <= hops; i++ {
		args := map[string]any{"direct": false, "port": base + i}
		if prevLink != "" {
			args["opts"] = mergeOpts(e.Opts, map[string]any{"links": []string{prevLink}})
		}
		p, err := e.Start(stack, "hop", i, args)
		if err != nil {
			return err
		}
		procs = append(procs, p)
		_, ip := e.Place("hop", i)
		prevLink = fmt.Sprintf("tcp://%s:%d", ip, base+i)
	}
	time.Sleep(3 * time.Second)
	first, last := procs[0], procs[len(procs)-1]
	c, ms, path, err := Dial(last, first, o.Timeout)
	if err != nil {
		return err
	}
	if path == "direct" {
		// The stack ignored the links and dialled the first node itself: it
		// has no overlay routing, so a chain cannot be measured.
		return peer.ErrUnsupported
	}
	res, err := call(last, "rtt", map[string]any{"conn": c, "size": 64, "count": 50}, 5*time.Minute)
	if err != nil {
		return err
	}
	var s []float64
	if raw, ok := res["samples_ms"].([]any); ok {
		for _, v := range raw {
			if f, ok := v.(float64); ok {
				s = append(s, f)
			}
		}
	}
	sort.Float64s(s)
	e.add(Row{Stack: stack, Scenario: "multihop", Metric: fmt.Sprintf("rtt64.p50.h%d", hops), Value: Percentile(s, 50), Unit: "ms", Params: map[string]any{"hops": hops, "dial_ms": ms}})
	return nil
}

func mergeOpts(a, b map[string]any) map[string]any {
	m := map[string]any{}
	for k, v := range a {
		m[k] = v
	}
	for k, v := range b {
		m[k] = v
	}
	return m
}

func sizeName(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%dGiB", n>>30)
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%dKiB", n>>10)
	}
	return fmt.Sprintf("%dB", n)
}

// ParseSize reads 1MiB, 100MiB, 1GiB, 512KiB or a plain byte count.
func ParseSize(s string) (int64, error) {
	units := []struct {
		suffix string
		mult   int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1}}
	for _, u := range units {
		if v, ok := strings.CutSuffix(s, u.suffix); ok {
			var n int64
			if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
				return 0, fmt.Errorf("size %q", s)
			}
			return n * u.mult, nil
		}
	}
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, fmt.Errorf("size %q", s)
	}
	return n, nil
}

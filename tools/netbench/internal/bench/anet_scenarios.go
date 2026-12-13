package bench

// The scenarios of the anet stack (connectivity v2, section 8.3). They drive
// peers through the protocol and through the stack's own requests
// (peers/anet/README.md, "Operations of the anet stack"): msg, rx_log,
// hub_stats, hub_events, hub_stop, hub_start, hub_federate. Each is written
// for ANet as a whole and measures what the configuration under test does:
// with anet 0.3.9 and anet-hub 0.3.3 the hub mailbox and its 1 Hz poll
// (the baseline), with anet 0.4.0 push, standby hubs and peer links, which
// plug in through the stack's options and leave the scenarios unchanged.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/tools/netbench/internal/peer"
)

// anetScenarios maps the anet-only scenario names to their functions.
var anetScenarios = map[string]func(*Env, string, Options) error{
	"push":            (*Env).anetPush,
	"idle-hub":        (*Env).anetIdleHub,
	"failover":        (*Env).anetFailover,
	"failover-7h":     (*Env).anetFailoverLong,
	"failover-3hub":   (*Env).anetFailover3,
	"loss-dial":       (*Env).anetLossDial,
	"soak":            (*Env).anetSoak,
	"p2p-matrix":      (*Env).anetP2PMatrix,
	"peer-throughput": (*Env).anetPeerThroughput,
	"relay-blackhole": (*Env).anetRelayBlackhole,
}

// AnetScenarios lists them in the order of the specification.
var AnetScenarios = []string{"push", "idle-hub", "failover", "failover-7h", "failover-3hub", "loss-dial", "soak", "relay-blackhole", "p2p-matrix", "peer-throughput"}

// LabCtl changes the namespace lab while a scenario runs (nil on the
// loopback interface).
type LabCtl interface {
	// Flap takes the uplink of the side a role runs on down for d, then up.
	Flap(role string, n int, d time.Duration) error
	// Blackhole drops (on) or again passes (off) every packet between the
	// two peer sides of the topology, in the uplink of side A; traffic to
	// and from the relay host is not touched.
	Blackhole(on bool) error
}

// msgOut is the answer to msg.
type msgOut struct {
	IX                       string
	T0                       int64 // Unix microseconds
	Confirmed, Completed     float64
	Path, Wait, State, Error string
	ConfirmedBy              string // p2p, hub (fetched with /relay/status) or implicit (a later message of the task)
	Raw                      map[string]any
}

func numOr(m map[string]any, k string) float64 {
	if v, ok := peer.Num(m, k); ok {
		return v
	}
	return math.NaN()
}

// sendMsg sends one message with the stack's msg request. A message that
// left the node and then timed out is returned with Error set and no error.
func sendMsg(p *peer.Proc, conn string, args map[string]any, timeout time.Duration) (msgOut, error) {
	a := map[string]any{"conn": conn, "timeout_ms": timeout.Milliseconds()}
	for k, v := range args {
		a[k] = v
	}
	res, err := p.Call(nilCtx(), "msg", a, timeout+30*time.Second)
	if err != nil {
		return msgOut{}, err
	}
	t0, _ := peer.Num(res, "t0_us")
	return msgOut{IX: peer.Str(res, "ix"), T0: int64(t0), Confirmed: numOr(res, "confirmed_ms"), Completed: numOr(res, "completed_ms"),
		Path: peer.Str(res, "path"), Wait: peer.Str(res, "wait_reason"), State: peer.Str(res, "state"), Error: peer.Str(res, "error"),
		ConfirmedBy: peer.Str(res, "confirmed_by"), Raw: res}, nil
}

// rxTimes maps interaction ids to the time (Unix microseconds) the
// receiving peer's backend got them.
func rxTimes(p *peer.Proc, since int64) (map[string]int64, error) {
	res, err := call(p, "rx_log", map[string]any{"since_us": since}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	evs, _ := res["events"].([]any)
	for _, e := range evs {
		m, _ := e.(map[string]any)
		t, _ := peer.Num(m, "t_us")
		if ix := peer.Str(m, "ix"); ix != "" {
			if _, seen := out[ix]; !seen {
				out[ix] = int64(t)
			}
		}
	}
	return out, nil
}

type hubEvent struct {
	T0, T1 int64
	Route  string
	Status int
	In     float64 // request bytes (head and body)
}

func hubEvents(r *peer.Proc, since int64, route string) ([]hubEvent, error) {
	res, err := call(r, "hub_events", map[string]any{"since_us": since, "route": route}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var out []hubEvent
	evs, _ := res["events"].([]any)
	for _, e := range evs {
		m, _ := e.(map[string]any)
		t0, _ := peer.Num(m, "t0_us")
		t1, _ := peer.Num(m, "t1_us")
		st, _ := peer.Num(m, "status")
		in, _ := peer.Num(m, "in")
		out = append(out, hubEvent{T0: int64(t0), T1: int64(t1), Route: peer.Str(m, "route"), Status: int(st), In: in})
	}
	return out, nil
}

type hubCount struct {
	requests, in, out float64
	window            float64 // seconds
	routes            map[string]float64
	ws                map[string]float64 // upgraded connections (push and watch channels), live
}

func hubStats(r *peer.Proc, reset bool) (hubCount, error) {
	res, err := call(r, "hub_stats", map[string]any{"reset": reset}, 30*time.Second)
	if err != nil {
		return hubCount{}, err
	}
	h := hubCount{routes: map[string]float64{}, ws: map[string]float64{}}
	if ws, ok := res["websocket"].(map[string]any); ok {
		for k := range ws {
			h.ws[k], _ = peer.Num(ws, k)
		}
	}
	h.requests, _ = peer.Num(res, "requests")
	h.in, _ = peer.Num(res, "bytes_in")
	h.out, _ = peer.Num(res, "bytes_out")
	h.window, _ = peer.Num(res, "window_s")
	if rs, ok := res["routes"].(map[string]any); ok {
		for k, v := range rs {
			if m, ok := v.(map[string]any); ok {
				h.routes[k], _ = peer.Num(m, "n")
			}
		}
	}
	return h, nil
}

// relays starts n relays (hubs) and, with more than one, federates each
// with the others so that hubs forward to one another.
func (e *Env) relays(stack string, n int) ([]*peer.Proc, error) {
	var rs []*peer.Proc
	for i := 0; i < n; i++ {
		r, err := e.Start(stack, "relay", i, nil)
		if err != nil {
			stopAll(rs)
			return nil, err
		}
		rs = append(rs, r)
	}
	if n > 1 {
		var addrs []any
		for _, r := range rs {
			addrs = append(addrs, r.Addr)
		}
		for _, r := range rs {
			if _, err := call(r, "hub_federate", map[string]any{"peers": addrs}, 2*time.Minute); err != nil {
				stopAll(rs)
				return nil, err
			}
		}
	}
	return rs, nil
}

// standbyNote records once whether the peers had standby hubs.
func (e *Env) startAnetPeer(stack string, n int, relay *peer.Proc, opts map[string]any) (*peer.Proc, error) {
	args := map[string]any{"relay": relay.Addr}
	if len(opts) > 0 {
		args["opts"] = mergeOpts(e.Opts, opts)
	}
	return e.Start(stack, "peer", n, args)
}

func samplesRows(e *Env, stack, scenario, metric string, s []float64, params map[string]any) {
	if len(s) == 0 {
		e.add(Row{Stack: stack, Scenario: scenario, Metric: metric + ".p50", Value: math.NaN(), Unit: "ms", Params: params, Note: "no sample"})
		return
	}
	p := map[string]any{"n": len(s)}
	for k, v := range params {
		p[k] = v
	}
	e.dist(stack, scenario, metric, s, p)
}

// spread is a pause that walks through [0, 1 s) in steps of 137 ms, so
// that consecutive samples do not keep one phase against a 1 Hz poll.
func spread(i int) time.Duration { return time.Duration((i*137)%1000) * time.Millisecond }

// anetPush: two nodes on one hub. For each message A sends to B
// (bench.echo): the hub's commit (the end of the POST /relay/send that
// carried it, from the hub's front), B's receipt (the call reaching B's
// backend), A's delivery confirmation and A's result. Then messages whose
// reply comes late, so that the confirmation travels the status path.
func (e *Env) anetPush(stack string, o Options) error {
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
	conn, _, path, err := Dial(a, b, o.Timeout)
	if err != nil {
		return err
	}
	for i := 0; i < 3; i++ { // warm-up: keys, credentials, connections
		if _, err := sendMsg(a, conn, map[string]any{"cap": "echo", "wait": "completed"}, time.Minute); err != nil {
			return err
		}
	}
	start := time.Now().UnixMicro()
	var outs []msgOut
	for i := 0; i < o.Messages; i++ {
		time.Sleep(spread(i))
		m, err := sendMsg(a, conn, map[string]any{"cap": "echo", "wait": "both"}, time.Minute)
		if err != nil {
			return err
		}
		if m.Error != "" {
			return fmt.Errorf("message %d: %s", i+1, m.Error)
		}
		outs = append(outs, m)
	}
	rx, err := rxTimes(b, start)
	if err != nil {
		return err
	}
	sends, err := hubEvents(r, start, "POST /relay/send")
	if err != nil {
		return err
	}
	var commit, toPipe, confirmed, roundTrip []float64
	by := map[string]int{}
	for _, m := range outs {
		by[m.ConfirmedBy]++
		confirmed = append(confirmed, m.Confirmed)
		roundTrip = append(roundTrip, m.Completed)
		t, ok := rx[m.IX]
		if !ok {
			continue
		}
		for _, ev := range sends {
			if ev.T1 >= m.T0 && ev.T1 <= t && ev.Status/100 == 2 {
				commit = append(commit, float64(ev.T1-m.T0)/1000)
				toPipe = append(toPipe, float64(t-ev.T1)/1000)
				break
			}
		}
	}
	params := map[string]any{"path": path, "confirmed_by": by}
	samplesRows(e, stack, "push", "commit_to_pipeline", toPipe, params)
	samplesRows(e, stack, "push", "send_to_commit", commit, params)
	samplesRows(e, stack, "push", "send_to_confirmed", confirmed, params)
	samplesRows(e, stack, "push", "round_trip", roundTrip, params)
	var late []float64
	lateBy := map[string]int{}
	for i := 0; i < o.NoReply; i++ {
		time.Sleep(spread(i))
		m, err := sendMsg(a, conn, map[string]any{"cap": "note", "delay_ms": o.NoReplyDelay.Milliseconds(), "wait": "confirmed"}, o.NoReplyDelay+time.Minute)
		if err != nil {
			return err
		}
		if m.Error != "" {
			return fmt.Errorf("late-reply message %d: %s", i+1, m.Error)
		}
		late = append(late, m.Confirmed)
		lateBy[m.ConfirmedBy]++
	}
	if o.NoReply > 0 {
		samplesRows(e, stack, "push", "send_to_confirmed_late_reply", late, map[string]any{"path": path,
			"reply_after_ms": o.NoReplyDelay.Milliseconds(), "confirmed_by": lateBy})
	}
	return nil
}

// anetPair starts two peers on the relay, A on side A and B on side B.
func (e *Env) anetPair(stack string, r *peer.Proc, opts map[string]any) (a, b *peer.Proc, err error) {
	if a, err = e.startAnetPeer(stack, 0, r, opts); err != nil {
		return nil, nil, err
	}
	if b, err = e.startAnetPeer(stack, 1, r, opts); err != nil {
		a.Stop()
		return nil, nil, err
	}
	return a, b, nil
}

// anetIdleHub: one node with 1, 4 and 16 identities, idle; what the hub
// receives (requests and bytes per hour, by route, from the hub's front)
// and what crosses the node's uplink (lab counters).
func (e *Env) anetIdleHub(stack string, o Options) error {
	for _, n := range o.IdentitySets {
		if err := e.anetIdleOnce(stack, n, o); err != nil {
			return fmt.Errorf("%d identities: %w", n, err)
		}
	}
	return nil
}

func (e *Env) anetIdleOnce(stack string, n int, o Options) error {
	r, err := e.Start(stack, "relay", 0, nil)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{r})
	p, err := e.startAnetPeer(stack, 0, r, map[string]any{"identities": n})
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{p})
	time.Sleep(o.IdleSettle)
	if _, err := hubStats(r, true); err != nil {
		return err
	}
	var l0tx, l0rx float64
	if e.Counter != nil {
		if l0tx, l0rx, err = e.Counter("peer", 0); err != nil {
			return err
		}
	}
	time.Sleep(o.HubIdle)
	h, err := hubStats(r, false)
	if err != nil {
		return err
	}
	hours := h.window / 3600
	if hours <= 0 {
		return errors.New("no counting window")
	}
	suffix := fmt.Sprintf(".i%d", n)
	routes := map[string]any{}
	for k, v := range h.routes {
		routes[k] = math.Round(v/hours*10) / 10
	}
	params := map[string]any{"identities": n, "window_s": math.Round(h.window), "routes_per_h": routes}
	e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "requests_per_h" + suffix, Value: h.requests / hours, Unit: "1/h", Params: params,
		Note: "HTTP requests the hub received from the idle node, counted at the hub's front"})
	e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "requests_per_h_per_identity" + suffix, Value: h.requests / hours / float64(n), Unit: "1/h", Params: params})
	e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "http_kb_per_h" + suffix, Value: (h.in + h.out) / 1000 / hours, Unit: "KB/h", Params: params,
		Note: "HTTP bytes at the hub's front, both directions, request and status lines, headers and bodies"})
	polls := h.routes["POST /relay/poll"]
	e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "sqlite_writes_per_h_per_identity" + suffix, Value: polls / hours / float64(n), Unit: "1/h", Params: params,
		Note: "derived: anet-hub 0.3.3 writes agent.last_seen_at once per POST /relay/poll (internal/aghub/liveness.go:58-69); the push channel of 0.4.0 reports its own counter"})
	if conns := h.ws["open"]; conns > 0 || h.ws["upgrades"] > 0 {
		conns = max(conns, 1)
		wp := map[string]any{"identities": n, "window_s": math.Round(h.window), "connections": h.ws["open"], "upgrades": h.ws["upgrades"]}
		note := "WebSocket frames at the hub's front, per open connection; a channel on the hub's own TLS listener does not pass the front (node_kb_per_h includes it)"
		e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "push_kb_per_h_per_conn" + suffix, Value: (h.ws["bytes_in"] + h.ws["bytes_out"]) / 1000 / hours / conns,
			Unit: "KB/h", Params: wp, Note: note})
		e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "push_pings_per_h_to_hub" + suffix, Value: h.ws["ping_in"] / hours / conns, Unit: "1/h", Params: wp, Note: note})
		e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "push_pings_per_h_from_hub" + suffix, Value: h.ws["ping_out"] / hours / conns, Unit: "1/h", Params: wp, Note: note})
	} else {
		e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "push_connections" + suffix, Value: 0, Params: params,
			Note: "no push or watch channel reached the hub's front: the node polls (anet 0.3.x)"})
	}
	if e.Counter != nil {
		l1tx, l1rx, err := e.Counter("peer", 0)
		if err != nil {
			return err
		}
		e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "node_kb_per_h" + suffix, Value: ((l1tx - l0tx) + (l1rx - l0rx)) / 1000 / hours, Unit: "KB/h",
			Params: params, Note: "bytes on the node's uplink, both directions, IP and TCP headers included (lab counters)"})
	}
	if s, err := stats(p); err == nil && s.hasRSS {
		e.add(Row{Stack: stack, Scenario: "idle-hub", Metric: "node_rss_per_identity" + suffix, Value: s.rss / float64(n), Unit: "KiB", Params: map[string]any{"identities": n}})
	}
	return nil
}

// probe sends one message in the background and reports it on a channel.
type probe struct {
	out msgOut
	err error
}

func sendAsync(p *peer.Proc, conn string, args map[string]any, timeout time.Duration) <-chan probe {
	ch := make(chan probe, 1)
	go func() {
		m, err := sendMsg(p, conn, args, timeout)
		ch <- probe{m, err}
	}()
	return ch
}

// absConfirmed is the Unix-microsecond time a message was confirmed, or 0.
func (m msgOut) absConfirmed() int64 {
	if math.IsNaN(m.Confirmed) {
		return 0
	}
	return m.T0 + int64(m.Confirmed*1000)
}

// anetFailover: two hubs; A and B have their home at hub 0 and (with a
// configuration that has them) a standby mailbox at hub 1; C has its home
// at hub 1. Hub 0's process is stopped by its recorded PID. Measured from
// that moment: when A's message to B is confirmed (sending resumed), when
// C's message reaches B (mail to an identity whose home is down), and,
// after hub 0 returns, when the hub again carries B's poll or push
// connection.
func (e *Env) anetFailover(stack string, o Options) error {
	rs, err := e.relays(stack, 2)
	if err != nil {
		return err
	}
	defer stopAll(rs)
	sb := map[string]any{"standby": []any{rs[1].Addr}}
	a, b, err := e.anetPair(stack, rs[0], sb)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{a, b})
	c, err := e.startAnetPeer(stack, 2, rs[1], map[string]any{"standby": []any{rs[0].Addr}})
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{c})
	ab, _, _, err := Dial(a, b, o.Timeout)
	if err != nil {
		return fmt.Errorf("A to B: %w", err)
	}
	cb, _, _, err := Dial(c, b, crossHub(o))
	if err != nil {
		return fmt.Errorf("C to B: %w", err)
	}
	res, err := call(rs[0], "hub_stop", nil, time.Minute)
	if err != nil {
		return err
	}
	tStop, _ := peer.Num(res, "t_us")
	wait := o.Outage + 5*time.Minute
	pa := sendAsync(a, ab, map[string]any{"cap": "echo", "wait": "confirmed"}, wait)
	pc := sendAsync(c, cb, map[string]any{"cap": "echo", "wait": "completed"}, wait)
	time.Sleep(time.Until(time.UnixMicro(int64(tStop)).Add(o.Outage)))
	res, err = call(rs[0], "hub_start", nil, time.Minute)
	if err != nil {
		return err
	}
	tStart, _ := peer.Num(res, "t_us")
	ra, rc := <-pa, <-pc
	if ra.err != nil {
		return ra.err
	}
	if rc.err != nil {
		return rc.err
	}
	params := map[string]any{"outage_s": o.Outage.Seconds(), "hubs": 2}
	rel := func(t int64) float64 { return float64(t-int64(tStop)) / 1000 }
	when := func(t int64) string {
		if t == 0 {
			return "never within the run"
		}
		if float64(t) < tStart {
			return "while the home hub was down"
		}
		return "only after the home hub returned"
	}
	ac := ra.out.absConfirmed()
	v := math.NaN()
	if ac > 0 {
		v = rel(ac)
	}
	e.add(Row{Stack: stack, Scenario: "failover", Metric: "sends_resume_ms", Value: v, Unit: "ms", Params: params,
		Note: "from the home hub's stop to the confirmation of a message sent by an identity of that hub: " + when(ac) + waitNote(ra.out)})
	rx, err := rxTimes(b, int64(tStop))
	if err != nil {
		return err
	}
	tc := rx[rc.out.IX]
	v = math.NaN()
	if tc > 0 {
		v = rel(tc)
	}
	e.add(Row{Stack: stack, Scenario: "failover", Metric: "mail_arrives_ms", Value: v, Unit: "ms", Params: params,
		Note: "from the stop to the arrival of mail sent from another hub to an identity whose home hub is down: " + when(tc) + waitNote(rc.out)})
	evs, err := hubEvents(rs[0], int64(tStart), "")
	if err != nil {
		return err
	}
	back := math.NaN()
	for _, ev := range evs {
		if (strings.HasPrefix(ev.Route, "POST /relay/poll") && ev.Status == 200) || ev.Status == 101 {
			back = float64(ev.T0-int64(tStart)) / 1000
			break
		}
	}
	e.add(Row{Stack: stack, Scenario: "failover", Metric: "home_reconnect_ms", Value: back, Unit: "ms", Params: params,
		Note: "from the start of the returned home hub to the first poll it answered or push connection it accepted"})
	return nil
}

// crossHub is the time a first contact between identities of two hubs may
// take: right after federation the hubs may still be learning each other,
// and the sender's outbox retries a refused first contact after its own
// delay.
func crossHub(o Options) time.Duration { return max(o.Timeout, 3*time.Minute) }

func waitNote(m msgOut) string {
	if m.Wait == "" {
		return ""
	}
	return " (the sender's waiting reason: " + m.Wait + ")"
}

// anetFailoverLong (failover-7h, SR-12): A's home hub stays down for the
// whole outage (7 h by default). Every probe interval A sends to B (home
// at hub 1) and B sends to A (A receives through its standby, when it has
// one). Sending must go on for at least 5.5 h and then stop with
// notice_stale; receiving must go on throughout.
func (e *Env) anetFailoverLong(stack string, o Options) error {
	rs, err := e.relays(stack, 2)
	if err != nil {
		return err
	}
	defer stopAll(rs)
	a, err := e.startAnetPeer(stack, 0, rs[0], map[string]any{"standby": []any{rs[1].Addr}})
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{a})
	b, err := e.startAnetPeer(stack, 1, rs[1], map[string]any{"standby": []any{rs[0].Addr}})
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{b})
	ab, _, _, err := Dial(a, b, crossHub(o))
	if err != nil {
		return fmt.Errorf("A to B: %w", err)
	}
	ba, _, _, err := Dial(b, a, crossHub(o))
	if err != nil {
		return fmt.Errorf("B to A: %w", err)
	}
	res, err := call(rs[0], "hub_stop", nil, time.Minute)
	if err != nil {
		return err
	}
	tStop, _ := peer.Num(res, "t_us")
	stop := time.UnixMicro(int64(tStop))
	var sentOK, recvOK, probes int
	lastSent := time.Duration(-1)
	var stopReason string
	for i := 0; ; i++ {
		at := stop.Add(time.Duration(i) * o.Probe).Add(o.Probe / 2)
		if at.After(stop.Add(o.Outage)) {
			break
		}
		time.Sleep(time.Until(at))
		budget := min(o.Probe/2, 5*time.Minute)
		pa := sendAsync(a, ab, map[string]any{"cap": "echo", "wait": "confirmed"}, budget)
		pb := sendAsync(b, ba, map[string]any{"cap": "echo", "wait": "completed"}, budget)
		ra, rb := <-pa, <-pb
		probes++
		if ra.err == nil && ra.out.Error == "" && !math.IsNaN(ra.out.Confirmed) {
			sentOK++
			lastSent = time.Since(stop)
		} else if stopReason == "" {
			stopReason = ra.out.Wait
			if stopReason == "" && ra.err != nil {
				stopReason = ra.err.Error()
			}
			if stopReason == "" {
				stopReason = ra.out.Error
			}
		}
		if rb.err == nil && rb.out.Error == "" && !math.IsNaN(rb.out.Completed) {
			recvOK++
		}
	}
	if _, err := call(rs[0], "hub_start", nil, time.Minute); err != nil {
		return err
	}
	params := map[string]any{"outage_s": o.Outage.Seconds(), "probe_s": o.Probe.Seconds(), "probes": probes}
	sent := 0.0
	if lastSent >= 0 {
		sent = lastSent.Seconds()
	}
	note := "time from the home hub's stop to the last probe the sender got confirmed"
	if stopReason != "" {
		note += "; the first probe that was not confirmed waited for: " + stopReason
	}
	e.add(Row{Stack: stack, Scenario: "failover-7h", Metric: "sending_continued_s", Value: sent, Unit: "s", Params: params, Note: note})
	e.add(Row{Stack: stack, Scenario: "failover-7h", Metric: "sent_share", Value: pct(sentOK, probes), Unit: "%", Params: params})
	e.add(Row{Stack: stack, Scenario: "failover-7h", Metric: "received_share", Value: pct(recvOK, probes), Unit: "%", Params: params,
		Note: "probes to the identity whose home hub is down that arrived within the probe's budget"})
	return nil
}

func pct(n, of int) float64 {
	if of == 0 {
		return math.NaN()
	}
	return float64(n) / float64(of) * 100
}

// anetFailover3 (three hubs, SR-10): A's home is hub 0, B's home is hub 1
// and B's standby (with a configuration that has one) hub 2. Hub 1 stops;
// hub 0 restarts so that its cache of where B lives is cold; then A sends
// to B. Measured: B's receipt and A's confirmation, from the send.
func (e *Env) anetFailover3(stack string, o Options) error {
	rs, err := e.relays(stack, 3)
	if err != nil {
		return err
	}
	defer stopAll(rs)
	a, err := e.startAnetPeer(stack, 0, rs[0], map[string]any{"standby": []any{rs[2].Addr}})
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{a})
	b, err := e.startAnetPeer(stack, 1, rs[1], map[string]any{"standby": []any{rs[2].Addr}})
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{b})
	ab, _, _, err := Dial(a, b, crossHub(o))
	if err != nil {
		return fmt.Errorf("A to B across hubs: %w", err)
	}
	res, err := call(rs[1], "hub_stop", nil, time.Minute)
	if err != nil {
		return err
	}
	tStop, _ := peer.Num(res, "t_us")
	if _, err := call(rs[0], "hub_stop", nil, time.Minute); err != nil {
		return err
	}
	if _, err := call(rs[0], "hub_start", nil, time.Minute); err != nil {
		return err
	}
	pa := sendAsync(a, ab, map[string]any{"cap": "echo", "wait": "both"}, o.Outage+5*time.Minute)
	time.Sleep(time.Until(time.UnixMicro(int64(tStop)).Add(o.Outage)))
	res, err = call(rs[1], "hub_start", nil, time.Minute)
	if err != nil {
		return err
	}
	tStart, _ := peer.Num(res, "t_us")
	ra := <-pa
	if ra.err != nil {
		return ra.err
	}
	rx, err := rxTimes(b, int64(tStop))
	if err != nil {
		return err
	}
	params := map[string]any{"outage_s": o.Outage.Seconds(), "hubs": 3}
	arrive := math.NaN()
	note := "from the send (after the sender's hub restarted cold) to the recipient's receipt: "
	if t := rx[ra.out.IX]; t > 0 {
		arrive = float64(t-ra.out.T0) / 1000
		if float64(t) < tStart {
			note += "while the recipient's home hub was down"
		} else {
			note += "only after the recipient's home hub returned"
		}
	} else {
		note += "never within the run"
	}
	e.add(Row{Stack: stack, Scenario: "failover-3hub", Metric: "mail_arrives_ms", Value: arrive, Unit: "ms", Params: params, Note: note + waitNote(ra.out)})
	e.add(Row{Stack: stack, Scenario: "failover-3hub", Metric: "confirmed_ms", Value: ra.out.Confirmed, Unit: "ms", Params: params})
	return nil
}

// anetLossDial (R11): repeated dials to a known peer, run on the lossy lab
// topologies (loss1, loss5, loss20). A dial is the stack's dial: for the
// anet stack the first message to the peer until it is confirmed. No dial
// may stall: every one completes within the timeout.
func (e *Env) anetLossDial(stack string, o Options) error {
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
	if _, _, _, err := Dial(a, b, 2*o.Timeout); err != nil { // the contact exchange
		return err
	}
	var times []float64
	stalls := 0
	path := ""
	for i := 0; i < o.Dials; i++ {
		time.Sleep(spread(i))
		c, ms, p, err := Dial(a, b, o.Timeout)
		if err != nil {
			stalls++
			fmt.Fprintf(e.Log, "   dial %d: %v\n", i+1, err)
			continue
		}
		path = p
		times = append(times, ms)
		_, _ = call(a, "close", map[string]any{"conn": c}, 10*time.Second)
	}
	params := map[string]any{"dials": o.Dials, "timeout_ms": o.Timeout.Milliseconds(), "path": path}
	e.add(Row{Stack: stack, Scenario: "loss-dial", Metric: "completed", Value: pct(len(times), o.Dials), Unit: "%", Params: params})
	e.add(Row{Stack: stack, Scenario: "loss-dial", Metric: "stalls", Value: float64(stalls), Unit: "", Params: params,
		Note: "dials that did not complete within the timeout"})
	samplesRows(e, stack, "loss-dial", "dial", times, params)
	if len(times) > 0 {
		s := append([]float64(nil), times...)
		sort.Float64s(s)
		e.add(Row{Stack: stack, Scenario: "loss-dial", Metric: "dial.max", Value: s[len(s)-1], Unit: "ms", Params: params})
	}
	return nil
}

// anetSoak: two nodes and a hub for a long run (72 h by default) with a
// message each way every interval, a network change of side A at every
// change interval (lab only: its uplink goes down for 10 s) and one hub
// restart half-way. Reported: messages, failures, round trips, and the
// growth of each process's memory between the first and the last hour.
func (e *Env) anetSoak(stack string, o Options) error {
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
	ab, _, _, err := Dial(a, b, o.Timeout)
	if err != nil {
		return err
	}
	ba, _, _, err := Dial(b, a, o.Timeout)
	if err != nil {
		return err
	}
	start := time.Now()
	end := start.Add(o.SoakFor)
	restartAt := start.Add(o.SoakFor / 2)
	restarted := false
	nextChange := start.Add(o.SoakChange)
	changes := 0
	var rtts []float64
	sent, failed := 0, 0
	type mem struct{ a, b, hub []float64 }
	var m mem
	sample := func() {
		for _, x := range []struct {
			p *peer.Proc
			s *[]float64
		}{{a, &m.a}, {b, &m.b}, {r, &m.hub}} {
			if st, err := stats(x.p); err == nil && st.hasRSS {
				*x.s = append(*x.s, st.rss)
			}
		}
	}
	sample()
	for i := 0; time.Now().Before(end); i++ {
		tick := start.Add(time.Duration(i) * o.SoakEvery)
		time.Sleep(time.Until(tick))
		if !restarted && time.Now().After(restartAt) {
			restarted = true
			if _, err := call(r, "hub_stop", nil, time.Minute); err != nil {
				return err
			}
			time.Sleep(10 * time.Second)
			if _, err := call(r, "hub_start", nil, time.Minute); err != nil {
				return err
			}
		}
		if e.Lab != nil && o.SoakChange > 0 && time.Now().After(nextChange) {
			nextChange = nextChange.Add(o.SoakChange)
			changes++
			if err := e.Lab.Flap("peer", 0, 10*time.Second); err != nil {
				fmt.Fprintf(e.Log, "   network change: %v\n", err)
			}
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, x := range []struct {
			p    *peer.Proc
			conn string
		}{{a, ab}, {b, ba}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, err := sendMsg(x.p, x.conn, map[string]any{"cap": "echo", "bytes": 1024, "wait": "completed"}, 5*time.Minute)
				mu.Lock()
				defer mu.Unlock()
				sent++
				if err != nil || out.Error != "" || math.IsNaN(out.Completed) {
					failed++
					return
				}
				rtts = append(rtts, out.Completed)
			}()
		}
		wg.Wait()
		sample()
	}
	hours := time.Since(start).Hours()
	params := map[string]any{"hours": math.Round(hours*100) / 100, "every_s": o.SoakEvery.Seconds(), "network_changes": changes, "hub_restarts": map[bool]int{true: 1, false: 0}[restarted]}
	e.add(Row{Stack: stack, Scenario: "soak", Metric: "messages", Value: float64(sent), Unit: "", Params: params})
	e.add(Row{Stack: stack, Scenario: "soak", Metric: "failed", Value: float64(failed), Unit: "", Params: params,
		Note: "messages whose result did not arrive within 5 minutes (stuck)"})
	samplesRows(e, stack, "soak", "round_trip", rtts, params)
	growth := func(s []float64) float64 {
		// The mean of the last sixth against the mean of the first sixth
		// (after the first sample), so that one sample does not decide.
		if len(s) < 7 {
			return math.NaN()
		}
		k := len(s) / 6
		mean := func(x []float64) float64 {
			t := 0.0
			for _, v := range x {
				t += v
			}
			return t / float64(len(x))
		}
		return mean(s[len(s)-k:]) - mean(s[1:1+k])
	}
	for _, x := range []struct {
		name string
		s    []float64
	}{{"node_a", m.a}, {"node_b", m.b}, {"hub", m.hub}} {
		e.add(Row{Stack: stack, Scenario: "soak", Metric: "rss_growth." + x.name, Value: growth(x.s), Unit: "KiB", Params: params,
			Note: "resident memory, mean of the last sixth of the run minus the mean of the first sixth"})
	}
	return nil
}

// anetP2PMatrix: on the lab topology that is up, fresh pairs of nodes on
// one hub; for each pair the first delivery and then messages; the share
// of messages each path delivered.
func (e *Env) anetP2PMatrix(stack string, o Options) error {
	r, err := e.Start(stack, "relay", 0, nil)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{r})
	counts := map[string]int{}
	total := 0
	var first, firstRelay, retired []float64
	retireNote := ""
	for i := 0; i < o.Pairs; i++ {
		a, b, err := e.anetPair(stack, r, nil)
		if err != nil {
			return err
		}
		c, ms, path, err := Dial(a, b, o.Timeout)
		if err == nil && i == 0 && o.MatrixBytes > 0 {
			// One larger message on the first pair: the throughput of the
			// path it takes (on the hub path, through the mailbox).
			res, serr := call(a, "send", map[string]any{"conn": c, "bytes": o.MatrixBytes}, 10*time.Minute)
			if serr != nil {
				return serr
			}
			sms, _ := peer.Num(res, "ms")
			e.add(Row{Stack: stack, Scenario: "p2p-matrix", Metric: "send." + sizeName(o.MatrixBytes), Value: float64(o.MatrixBytes) * 8 / (sms / 1000) / 1e6,
				Unit: "Mbit/s", Params: map[string]any{"bytes": o.MatrixBytes, "ms": sms, "path": path}})
		}
		if err == nil {
			first = append(first, ms)
			if path == "relay" {
				firstRelay = append(firstRelay, ms)
			}
			for j := 0; j < o.PairMessages; j++ {
				out, err := sendMsg(a, c, map[string]any{"cap": "echo", "wait": "confirmed"}, o.Timeout)
				if err != nil || out.Error != "" {
					counts["failed"]++
				} else {
					counts[out.Path]++
				}
				total++
			}
			// F10: the relay path closes once the direct path is stable.
			res, rerr := call(a, "relay_retired", map[string]any{"conn": c, "timeout_ms": (o.RetireWait + 15*time.Second).Milliseconds()},
				o.RetireWait+30*time.Second)
			switch {
			case rerr != nil:
				retireNote = "relay_retired: " + rerr.Error()
			case res["available"] != true:
				retireNote = "not measured: " + peer.Str(res, "reason")
			case res["direct"] != true:
				// the pair never took the direct path: nothing to retire
			default:
				if v, ok := peer.Num(res, "retired_ms"); ok {
					retired = append(retired, v/1000)
				} else {
					retired = append(retired, math.NaN())
				}
			}
		} else {
			fmt.Fprintf(e.Log, "   pair %d: %v\n", i+1, err)
			counts["failed"] += o.PairMessages
			total += o.PairMessages
		}
		stopAll([]*peer.Proc{a, b})
	}
	params := map[string]any{"pairs": o.Pairs, "messages": total}
	for _, p := range []string{"direct", "relay", "hub", "failed"} {
		e.add(Row{Stack: stack, Scenario: "p2p-matrix", Metric: "share." + p, Value: pct(counts[p], total), Unit: "%", Params: params})
	}
	samplesRows(e, stack, "p2p-matrix", "first_delivery", first, params)
	if len(firstRelay) > 0 {
		samplesRows(e, stack, "p2p-matrix", "first_delivery_relay", firstRelay, params)
	} else {
		e.add(Row{Stack: stack, Scenario: "p2p-matrix", Metric: "first_delivery_relay.p50", Value: math.NaN(), Unit: "ms", Params: params,
			Note: "no first delivery took the relay path"})
	}
	switch {
	case len(retired) > 0:
		closed, worst := 0, 0.0
		for _, v := range retired {
			if !math.IsNaN(v) {
				closed++
				worst = max(worst, v)
			}
		}
		rp := map[string]any{"direct_pairs": len(retired), "closed": closed, "limit_s": (o.RetireWait + 15*time.Second).Seconds()}
		note := ""
		if closed < len(retired) {
			worst = math.NaN()
			note = fmt.Sprintf("the relay path of %d of %d direct pairs was not seen closed within the limit", len(retired)-closed, len(retired))
		}
		e.add(Row{Stack: stack, Scenario: "p2p-matrix", Metric: "relay_retired.max", Value: worst, Unit: "s", Params: rp, Note: note})
	case retireNote != "":
		e.add(Row{Stack: stack, Scenario: "p2p-matrix", Metric: "relay_retired.max", Value: math.NaN(), Unit: "s", Params: params, Note: retireNote})
	default:
		e.add(Row{Stack: stack, Scenario: "p2p-matrix", Metric: "relay_retired.max", Value: math.NaN(), Unit: "s", Params: params,
			Note: "no pair took the direct path"})
	}
	return nil
}

func nilCtx() context.Context { return context.Background() }

// anetRelayBlackhole (rev 3, N-15, F10): a pair whose connection has a
// direct path; once the relay path has been retired (the direct path stable
// for 30 s, plus margin), a delivery is started and the direct path is
// black-holed in the lab while it is in flight. The delivery must complete
// over the reopened relay path within 5 s of the black hole. A stack whose
// pair reaches no direct path (the hub path of anet 0.3.x) reports that the
// scenario does not apply.
func (e *Env) anetRelayBlackhole(stack string, o Options) error {
	if e.Lab == nil {
		return errors.New("relay-blackhole needs the namespace lab (-lab)")
	}
	r, err := e.Start(stack, "relay", 0, nil)
	if err != nil {
		return err
	}
	defer stopAll([]*peer.Proc{r})
	runs := max(o.Pairs, 1)
	var done []float64
	completed, direct := 0, 0
	for i := 0; i < runs; i++ {
		a, b, err := e.anetPair(stack, r, nil)
		if err != nil {
			return err
		}
		ms, ok, err := e.blackholeOnce(a, b, o)
		stopAll([]*peer.Proc{a, b})
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		direct++
		if !math.IsNaN(ms) {
			completed++
			done = append(done, ms)
		}
	}
	params := map[string]any{"runs": runs, "retire_wait_s": o.RetireWait.Seconds()}
	if direct == 0 {
		e.add(Row{Stack: stack, Scenario: "relay-blackhole", Metric: "applicable", Value: 0, Unit: "bool", Params: params,
			Note: "no pair reached a direct path, so there was no direct path to black-hole"})
		return nil
	}
	params["direct_runs"] = direct
	within := 0
	for _, v := range done {
		if v <= 5000 {
			within++
		}
	}
	e.add(Row{Stack: stack, Scenario: "relay-blackhole", Metric: "completed_within_5s", Value: pct(within, direct), Unit: "%", Params: params,
		Note: "deliveries in flight when the direct path was black-holed that completed within 5 s"})
	samplesRows(e, stack, "relay-blackhole", "complete_after_blackhole", done, params)
	return nil
}

// blackholeOnce runs one pair; ok is false when the pair had no direct path.
// ms is the time from the black hole to the delivery's confirmation (NaN
// when it did not complete).
func (e *Env) blackholeOnce(a, b *peer.Proc, o Options) (ms float64, ok bool, err error) {
	conn, _, _, err := Dial(a, b, o.Timeout)
	if err != nil {
		return 0, false, err
	}
	if _, err := call(a, "wait_direct", map[string]any{"conn": conn, "timeout_ms": o.Wait.Milliseconds()}, o.Wait+15*time.Second); err != nil {
		return math.NaN(), false, nil
	}
	time.Sleep(o.RetireWait)
	// The delivery in flight: a message of 1 MiB, so that it is still
	// being carried when the black hole starts 20 ms later.
	pa := sendAsync(a, conn, map[string]any{"cap": "sink", "bytes": 1 << 20, "wait": "confirmed"}, time.Minute)
	time.Sleep(20 * time.Millisecond)
	t := time.Now()
	if err := e.Lab.Blackhole(true); err != nil {
		<-pa
		return 0, true, err
	}
	res := <-pa
	if err := e.Lab.Blackhole(false); err != nil {
		return 0, true, err
	}
	if res.err != nil {
		return 0, true, res.err
	}
	if c := res.out.absConfirmed(); c > 0 && res.out.Error == "" {
		return float64(c-t.UnixMicro()) / 1000, true, nil
	}
	return math.NaN(), true, nil
}

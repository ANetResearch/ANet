package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// node is the peer role: the identities of one device. With anet 0.3.x
// (layout "identity") every identity is its own daemon process; a later
// layout runs one node process for all of them (anet 0.4.0, section 3.5 of
// the connectivity specification).
type node struct {
	log  *slog.Logger
	o    options
	work string
	hub  hubAddr
	be   *backend
	ids  []*daemon
	p2p  bool // the configuration enables a peer-to-peer path

	mu    sync.Mutex
	conns map[string]*conn
	next  int
	exch  map[string]*exchange
}

type conn struct {
	id   string
	to   peerAddr
	from int
	path string

	// The first delivery seen on the direct path, and the node's
	// peer-relay-retired counter then (ANet 0.4.0; see relayRetired).
	directAt    time.Time
	retiredBase float64
}

// exchange is the contact exchange between one local identity and one
// remote AID: done once, before the first message.
type exchange struct {
	mu   sync.Mutex
	done bool
}

// errNeedsRelay is the answer to a start without relay: an anet node
// cannot exist without its home hub (PROTOCOL.md, "Hub-based stacks").
var errNeedsRelay = errors.New("needs_relay")

func startNode(req *request, o options, log *slog.Logger) (role, result, error) {
	if req.Relay == "" {
		return nil, nil, errNeedsRelay
	}
	hub, err := decodeHub(req.Relay)
	if err != nil {
		return nil, nil, fmt.Errorf("relay: %w", err)
	}
	bin, err := o.binary(o.AnetBin, "anet")
	if err != nil {
		return nil, nil, err
	}
	extra := map[string]any{}
	if len(o.NodeConfig) > 0 && string(o.NodeConfig) != "null" {
		_ = json.Unmarshal(o.NodeConfig, &extra)
	}
	tags := buildTags(bin)
	if wantsP2P(extra) && !hasTag(tags, "netbench") {
		// A node with peer-to-peer redeems its first relay admission 10 to
		// 60 minutes after the token request (connectivity v2, 4.3.2, rev
		// 3); only a build with the tag netbench redeems at once.
		return nil, nil, fmt.Errorf("%s was not built with the tag netbench: with peer-to-peer on, its first relay admission would wait 10 to 60 minutes (build.sh builds it with the tag)", bin)
	}
	work, err := o.mkWork("an")
	if err != nil {
		return nil, nil, err
	}
	n := &node{log: log, o: o, work: work, hub: hub, conns: map[string]*conn{}, exch: map[string]*exchange{}, p2p: wantsP2P(extra)}
	fail := func(err error) (role, result, error) {
		n.shutdown()
		return nil, nil, err
	}
	if n.be, err = newBackend(work, log, n.onHello); err != nil {
		return fail(err)
	}
	count := max(o.Identities, 1)
	n.ids = make([]*daemon, count)
	for i := range n.ids {
		if n.ids[i], err = newDaemon(log, bin, work, i, n.be, extra); err != nil {
			return fail(err)
		}
	}
	// Start and register up to four identities at a time.
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(60+15*count)*time.Second)
	defer cancel()
	sem := make(chan struct{}, 4)
	errs := make([]error, count)
	var wg sync.WaitGroup
	name := o.Name
	if name == "" {
		name = "bench"
	}
	for i, d := range n.ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if errs[i] = d.start(ctx); errs[i] != nil {
				return
			}
			errs[i] = d.register(ctx, hub, name+"-"+strconv.Itoa(i))
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return fail(err)
	}
	ids := make([]string, count)
	for i, d := range n.ids {
		ids[i] = d.aid
	}
	res := result{"peer_id": ids[0], "addr": encodePeer(peerAddr{AID: ids[0], IDs: ids, Hub: hub.URL, HubAID: hub.AID}), "build_tags": tags}
	if len(o.Standby) > 0 {
		// Standby mailboxes (connectivity v2, 3.3) need anet 0.4.0; a 0.3.x
		// node has its home hub only, and says so instead of failing, so
		// that the failover scenarios measure the baseline.
		res["standby"] = "unsupported"
	}
	log.Info("node up", "identities", count, "aid", ids[0], "hub", hub.URL)
	return n, res, nil
}

// wantsP2P reports whether a node configuration turns on a direct path:
// the 0.3.x p2p module or the 0.4.0 peer endpoint.
func wantsP2P(cfg map[string]any) bool {
	if m, ok := cfg["modules"].(map[string]any); ok {
		if _, ok := m["p2p"]; ok {
			return true
		}
	}
	if p, ok := cfg["peer"].(map[string]any); ok {
		if e, ok := p["enabled"].(bool); ok {
			return e
		}
	}
	return false
}

func (n *node) onHello(idx int, caller string) error {
	if idx >= len(n.ids) {
		return errNoSuchIdentity
	}
	return n.ids[idx].allow(caller)
}

func (n *node) identity(v *float64) (*daemon, error) {
	i, err := intArg("from", v, 0, 0, int64(len(n.ids)-1))
	if err != nil {
		return nil, err
	}
	return n.ids[i], nil
}

func (n *node) dispatch(req *request) (result, error) {
	switch req.Op {
	case "dial":
		return n.dial(req)
	case "path":
		c, err := n.conn(req.Conn)
		if err != nil {
			return nil, err
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		return result{"path": c.path, "rtt_ms": nil}, nil
	case "wait_direct":
		return n.waitDirect(req)
	case "rtt":
		return n.rtt(req)
	case "send":
		return n.send(req)
	case "hold":
		if _, err := n.conn(req.Conn); err != nil {
			return nil, err
		}
		m, err := intArg("streams", req.Streams, 1, 0, 1<<20)
		if err != nil {
			return nil, err
		}
		// A message path keeps no per-agent state open on a connection:
		// there is nothing to hold, so every requested agent is "open".
		return result{"open": m}, nil
	case "close":
		n.mu.Lock()
		defer n.mu.Unlock()
		if _, ok := n.conns[req.Conn]; !ok {
			return nil, fmt.Errorf("unknown conn %q", req.Conn)
		}
		delete(n.conns, req.Conn)
		return result{}, nil
	case "msg":
		return n.msg(req)
	case "relay_retired":
		return n.relayRetired(req)
	case "peer_status":
		d, err := n.identity(req.Identity)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		st, ok := d.peerStatus(ctx)
		return result{"available": ok, "status": st}, nil
	case "rx_log":
		var since int64
		if req.SinceUS != nil {
			since = int64(*req.SinceUS)
		}
		return result{"events": n.be.since(since)}, nil
	case "node_status":
		d, err := n.identity(req.Identity)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		st, err := d.status(ctx)
		if err != nil {
			return nil, err
		}
		return result{"hub": st["hub"], "identity": st["identity"], "delivery": st["delivery"]}, nil
	}
	return nil, fmt.Errorf("unknown op %q", req.Op)
}

func (n *node) conn(id string) (*conn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.conns[id]
	if !ok {
		return nil, fmt.Errorf("unknown conn %q", id)
	}
	return c, nil
}

// exchange introduces identity from to the remote AID once: the remote is
// put on the local allow list (so that the remote's replies get a contact
// credential), then bench.hello carries the first contact, after which the
// remote has this identity on its allow list and its reply carries a
// contact credential for the messages that follow. It returns the time the
// exchange took, or 0 when it had been done before.
func (n *node) exchange(ctx context.Context, from int, to string) (float64, error) {
	key := strconv.Itoa(from) + "/" + to
	n.mu.Lock()
	ex := n.exch[key]
	if ex == nil {
		ex = &exchange{}
		n.exch[key] = ex
	}
	n.mu.Unlock()
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.done {
		return 0, nil
	}
	d := n.ids[from]
	if err := d.allow(to); err != nil {
		return 0, err
	}
	out, err := d.call(ctx, to, "bench.hello", nil, "completed")
	if err != nil {
		return 0, fmt.Errorf("contact exchange: %w", err)
	}
	ex.done = true
	return out.Completed, nil
}

// dial makes sure the contact exchange is done and then times the first
// message (bench.echo, empty) until the sending node holds its delivery
// confirmation. The handle names the remote identity; nothing stays open.
func (n *node) dial(req *request) (result, error) {
	to, err := decodePeer(req.Addr)
	if err != nil {
		return nil, err
	}
	d, err := n.identity(req.From)
	if err != nil {
		return nil, err
	}
	if to.AID == d.aid {
		return nil, errors.New("dial: that is this identity")
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, 15*time.Second)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	exMS, err := n.exchange(ctx, d.idx, to.AID)
	if err != nil {
		return nil, err
	}
	before := n.pathBefore(ctx, d)
	out, err := d.call(ctx, to.AID, "bench.echo", map[string]any{"data": ""}, "confirmed")
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	path, by, after := n.pathAfter(ctx, d, before)
	n.mu.Lock()
	n.next++
	c := &conn{id: "c" + strconv.Itoa(n.next), to: to, from: d.idx}
	n.conns[c.id] = c
	n.mu.Unlock()
	n.sawPath(c, path, after)
	res := out.result()
	res["conn"], res["ms"], res["path"], res["exchange_ms"], res["confirmed_by"] = c.id, num(out.Confirmed), path, exMS, by
	return res, nil
}

// pathBefore and pathAfter tell which path delivered a message and what
// confirmed it. They read the identity's delivery counters (/status, which
// does not make the daemon poll): dack-confirmed-p2p (the dack came back on
// a peer link), dack-confirmed-hub (the sender fetched it from the hub with
// /relay/status) or dack-confirmed-implicit (a later message of the
// recipient on the same task confirmed it). With peer-to-peer configured
// they also read the node's counters from `anet node peer --json` (ANet
// 0.4.0, section 4.1.9; keys prefixed "node:"), whose peer-bytes-direct-*
// and peer-bytes-relay-* tell a direct link from a relayed one. Without
// them a peer-link delivery reports "direct".
func (n *node) pathBefore(ctx context.Context, d *daemon) map[string]float64 {
	m := d.counters(ctx)
	if m != nil && n.p2p {
		if st, ok := d.peerStatus(ctx); ok {
			for k, v := range nodeCounters(st) {
				m["node:"+k] = v
			}
		}
	}
	return m
}

var confirmKinds = []struct{ counter, kind string }{
	{"dack-confirmed-p2p", "p2p"}, {"dack-confirmed-hub", "hub"}, {"dack-confirmed-implicit", "implicit"},
}

func moved(after, before map[string]float64, keys ...string) bool {
	for _, k := range keys {
		if after[k] > before[k] {
			return true
		}
	}
	return false
}

// pathOf classifies one message from the counters before and after it.
func pathOf(after, before map[string]float64) (path, confirmedBy string) {
	nodeKnown := false // node counters on both sides: a failed status read is no movement
	for k := range before {
		if strings.HasPrefix(k, "node:") {
			nodeKnown = true
			break
		}
	}
	for _, k := range confirmKinds {
		if after[k.counter] > before[k.counter] {
			confirmedBy = k.kind
			break
		}
	}
	switch {
	case nodeKnown && moved(after, before, "node:peer-bytes-direct-tx", "node:peer-bytes-direct-rx"):
		return "direct", confirmedBy
	case nodeKnown && moved(after, before, "node:peer-bytes-relay-tx", "node:peer-bytes-relay-rx"):
		return "relay", confirmedBy
	case confirmedBy == "p2p":
		return "direct", confirmedBy
	}
	return "hub", confirmedBy
}

func (n *node) pathAfter(ctx context.Context, d *daemon, before map[string]float64) (path, confirmedBy string, after map[string]float64) {
	after = n.pathBefore(ctx, d)
	if after == nil || before == nil {
		if n.p2p {
			return "unknown", "", after
		}
		return "hub", "", after
	}
	path, confirmedBy = pathOf(after, before)
	return path, confirmedBy, after
}

// sawPath records on c the path a message took, and the first time one
// took the direct path.
func (n *node) sawPath(c *conn, path string, after map[string]float64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c.path = path
	if path == "direct" && c.directAt.IsZero() {
		c.directAt = time.Now()
		c.retiredBase = after["node:peer-relay-retired"]
	}
}

// relayRetired waits until the node's peer-relay-retired counter moves past
// its value at the conn's first direct delivery (F10: the relay path is
// closed once the direct path has been stable), and reports how long after
// that delivery it saw the move. It needs the node's peer status.
func (n *node) relayRetired(req *request) (result, error) {
	c, err := n.conn(req.Conn)
	if err != nil {
		return nil, err
	}
	d := n.ids[c.from]
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, 60*time.Second)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if !n.p2p {
		return result{"available": false, "reason": "no peer-to-peer configuration"}, nil
	}
	if _, ok := d.peerStatus(ctx); !ok {
		return result{"available": false, "reason": "the node reports no peer status (anet node peer --json)"}, nil
	}
	n.mu.Lock()
	at, base := c.directAt, c.retiredBase
	n.mu.Unlock()
	if at.IsZero() {
		return result{"available": true, "direct": false}, nil
	}
	for {
		if st, ok := d.peerStatus(ctx); ok && nodeCounters(st)["peer-relay-retired"] > base {
			return result{"available": true, "direct": true, "retired_ms": ms(time.Since(at))}, nil
		}
		select {
		case <-ctx.Done():
			return result{"available": true, "direct": true, "retired_ms": nil}, nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// waitDirect answers at once when no peer-to-peer path is configured: a
// message that goes through the hub never moves to a direct path.
func (n *node) waitDirect(req *request) (result, error) {
	c, err := n.conn(req.Conn)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	direct := c.path == "direct"
	n.mu.Unlock()
	if direct {
		return result{"ms": 0}, nil
	}
	if !n.p2p {
		return nil, errors.New("timeout")
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, 15*time.Second)
	if err != nil {
		return nil, err
	}
	t0 := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	d := n.ids[c.from]
	for ctx.Err() == nil {
		before := n.pathBefore(ctx, d)
		if _, err := d.call(ctx, c.to.AID, "bench.echo", map[string]any{"data": ""}, "confirmed"); err != nil {
			break
		}
		if p, _, after := n.pathAfter(ctx, d, before); p == "direct" {
			n.sawPath(c, p, after)
			return result{"ms": ms(time.Since(t0))}, nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil, errors.New("timeout")
}

func randomB64(n int64) (string, error) {
	if n == 0 {
		return "", nil
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// rtt times count round trips: each a bench.echo message carrying size
// bytes, from the request until its result arrived.
func (n *node) rtt(req *request) (result, error) {
	c, err := n.conn(req.Conn)
	if err != nil {
		return nil, err
	}
	size, err := intArg("size", req.Size, 64, 0, 16<<20)
	if err != nil {
		return nil, err
	}
	count, err := intArg("count", req.Count, 100, 1, 1_000_000)
	if err != nil {
		return nil, err
	}
	gap, err := durationArg("interval_ms", req.IntervalMS, 0)
	if err != nil {
		return nil, err
	}
	data, err := randomB64(size)
	if err != nil {
		return nil, err
	}
	d := n.ids[c.from]
	samples := make([]float64, 0, count)
	for i := int64(0); i < count; i++ {
		if i > 0 && gap > 0 {
			time.Sleep(gap)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		out, err := d.call(ctx, c.to.AID, "bench.echo", map[string]any{"data": data}, "completed")
		cancel()
		if err != nil {
			return nil, fmt.Errorf("round trip %d: %w", i+1, err)
		}
		samples = append(samples, out.Completed)
	}
	return result{"samples_ms": samples}, nil
}

// send times one bench.sink message carrying bytes (base64 in the call's
// arguments) until the receiver's count arrived in its result.
func (n *node) send(req *request) (result, error) {
	c, err := n.conn(req.Conn)
	if err != nil {
		return nil, err
	}
	size, err := intArg("bytes", req.Bytes, 0, 0, 64<<20)
	if err != nil {
		return nil, err
	}
	d := n.ids[c.from]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	// The bytes as one binary attachment of bench.sink (connectivity v2,
	// 8.3 and 8.4, rev 5); an attachment is never empty, so 0 bytes go
	// as empty arguments to bench.sink64.
	var out callOut
	if size > 0 {
		payload := make([]byte, size)
		if _, err := rand.Read(payload); err != nil {
			return nil, err
		}
		out, err = d.callFile(ctx, c.to.AID, "bench.sink", nil, payload, "payload.bin", "completed")
	} else {
		out, err = d.call(ctx, c.to.AID, "bench.sink64", map[string]any{"data": ""}, "completed")
	}
	if err != nil {
		return nil, fmt.Errorf("send: %w", err)
	}
	got, ok := out.Metrics["bytes"]
	if !ok {
		got = 0
	}
	return result{"ms": out.Completed, "bytes": got}, nil
}

// msg sends one message of this stack's own kinds and reports its times:
// cap "echo" (bytes of data), "sink" (bytes of data) or "note" (a reply
// after delay_ms); wait "confirmed", "completed" or "both". An error that
// happened after the message left still reports what was seen.
func (n *node) msg(req *request) (result, error) {
	c, err := n.conn(req.Conn)
	if err != nil {
		return nil, err
	}
	d, err := n.identity(req.From)
	if err != nil {
		return nil, err
	}
	if req.From == nil {
		d = n.ids[c.from]
	}
	size, err := intArg("bytes", req.Bytes, 0, 0, 64<<20)
	if err != nil {
		return nil, err
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, 2*time.Minute)
	if err != nil {
		return nil, err
	}
	delay, err := durationArg("delay_ms", req.DelayMS, 0)
	if err != nil {
		return nil, err
	}
	wait := req.Wait
	switch wait {
	case "":
		wait = "both"
	case "confirmed", "completed", "both":
	default:
		return nil, fmt.Errorf("msg: wait %q (confirmed, completed or both)", wait)
	}
	args := map[string]any{}
	cp := req.Cap
	var payload []byte
	if cp == "sink" {
		// bench.sink: the bytes as one binary attachment.
		if size == 0 {
			return nil, errors.New("msg: cap sink needs bytes (one attachment)")
		}
		payload = make([]byte, size)
		if _, err := rand.Read(payload); err != nil {
			return nil, err
		}
	}
	switch cp {
	case "", "echo", "sink", "sink64":
		if cp == "" {
			cp = "echo"
		}
		if payload == nil {
			data, err := randomB64(size)
			if err != nil {
				return nil, err
			}
			args["data"] = data
		}
	case "note":
		args["delay_ms"] = float64(delay.Milliseconds())
	default:
		return nil, fmt.Errorf("msg: cap %q (echo, sink, sink64 or note)", cp)
	}
	if d.idx != c.from {
		ex, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := n.exchange(ex, d.idx, c.to.AID)
		cancel()
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	before := n.pathBefore(ctx, d)
	var ws *wireSampler
	if req.WireDev != "" {
		if ws, err = startWire(req.WireDev); err != nil {
			return nil, err
		}
	}
	var out callOut
	if payload != nil {
		out, err = d.callFile(ctx, c.to.AID, "bench.sink", nil, payload, "payload.bin", wait)
	} else {
		out, err = d.call(ctx, c.to.AID, "bench."+cp, args, wait)
	}
	if ws != nil {
		samples := ws.finish()
		end := time.Now()
		if !math.IsNaN(out.Confirmed) {
			end = out.T0.Add(time.Duration(out.Confirmed * float64(time.Millisecond)))
		}
		tx, rx, s0, s1 := wireSplit(samples, out.T0, end, size)
		wire := result{"dev": req.WireDev, "tx_bytes": tx, "rx_bytes": rx, "payload_start_ms": num(s0), "payload_end_ms": num(s1)}
		if s0 < 0 {
			wire["payload_start_ms"] = nil
		}
		if s1 < 0 {
			wire["payload_end_ms"] = nil
		}
		out.Wire = wire
	}
	res := out.result()
	res["path"] = "unknown"
	if payload != nil {
		res["attached"] = len(payload)
	}
	if out.Wire != nil {
		res["wire"] = out.Wire
	}
	if err == nil {
		path, by, after := n.pathAfter(ctx, d, before)
		res["path"], res["confirmed_by"] = path, by
		if before != nil && after != nil {
			// What the identity's node sent on its peer links for this
			// message (ANet 0.4.0 counters): about the envelope's size.
			for _, k := range []string{"direct", "relay"} {
				if dv := after["node:peer-bytes-"+k+"-tx"] - before["node:peer-bytes-"+k+"-tx"]; dv > 0 {
					res["peer_tx_bytes"] = dv
				}
			}
		}
		if d.idx == c.from {
			n.sawPath(c, path, after)
		}
		if v, ok := out.Metrics["bytes"]; ok {
			res["bytes"] = v
		}
		return res, nil
	}
	if out.IX == "" {
		return nil, err
	}
	res["error"] = err.Error()
	return res, nil
}

func (n *node) stats() result {
	var total int64
	var per []map[string]any
	for _, d := range n.ids {
		if d == nil || d.proc == nil {
			continue
		}
		rss := int64(0)
		if !d.proc.exited() {
			rss = rssKBOf(d.proc.pid)
		}
		total += rss
		per = append(per, map[string]any{"aid": d.aid, "pid": d.proc.pid, "rss_kb": rss})
	}
	n.mu.Lock()
	conns := len(n.conns)
	n.mu.Unlock()
	return result{"rss_kb": total, "conns": 0, "streams": 0, "wire": nil, "handles": conns, "identities": per}
}

func (n *node) shutdown() {
	var wg sync.WaitGroup
	for _, d := range n.ids {
		if d == nil {
			continue
		}
		wg.Add(1)
		go func() { defer wg.Done(); d.stop() }()
	}
	wg.Wait()
	if n.be != nil {
		n.be.close()
	}
	if !n.o.Keep && n.work != "" {
		_ = os.RemoveAll(n.work)
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// realBins returns the directory holding anet and anet-hub (PEER_ANET_BIN,
// default ../../bin, where build.sh puts them), or skips the test.
func realBins(t *testing.T) string {
	dir := os.Getenv("PEER_ANET_BIN")
	if dir == "" {
		dir = filepath.Join("..", "..", "bin")
	}
	for _, b := range []string{"anet", "anet-hub"} {
		if st, err := os.Stat(filepath.Join(dir, b)); err != nil || st.Mode()&0o111 == 0 {
			t.Skipf("no %s in %s (run build.sh, or set PEER_ANET_BIN)", b, dir)
		}
	}
	abs, _ := filepath.Abs(dir)
	return abs
}

// TestRealHubPath runs a real anet-hub and real anet daemons through the
// protocol: the relay role, two peers (one with two identities), the
// protocol requests and this stack's own operations.
func TestRealHubPath(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real daemons")
	}
	bins := realBins(t)
	work := shortDir(t)
	opts := map[string]any{"anet_bin": filepath.Join(bins, "anet"), "hub_bin": filepath.Join(bins, "anet-hub"), "workdir": work}

	hub, hubDone := newProtoClient(t)
	r := hub.call("start", map[string]any{"role": "relay", "listen_ip": "127.0.0.1", "opts": opts})
	if r["ok"] != true {
		t.Fatalf("relay: %v", r)
	}
	relay := r["addr"].(string)
	defer func() { hub.call("stop", nil); <-hubDone }()

	a, aDone := newProtoClient(t)
	ra := a.call("start", map[string]any{"role": "peer", "relay": relay, "opts": opts})
	if ra["ok"] != true {
		t.Fatalf("peer A: %v", ra)
	}
	defer func() { a.call("stop", nil); <-aDone }()
	b, bDone := newProtoClient(t)
	bOpts := map[string]any{"identities": 2, "standby": []string{relay}}
	for k, v := range opts {
		bOpts[k] = v
	}
	rb := b.call("start", map[string]any{"role": "peer", "relay": relay, "opts": bOpts})
	if rb["ok"] != true {
		t.Fatalf("peer B: %v", rb)
	}
	defer func() { b.call("stop", nil); <-bDone }()
	if rb["standby"] != "unsupported" {
		t.Fatalf("a 0.3.x node must say that it has no standby: %v", rb["standby"])
	}
	pb, err := decodePeer(rb["addr"].(string))
	if err != nil || len(pb.IDs) != 2 || pb.IDs[0] != rb["peer_id"] {
		t.Fatalf("peer B addr: %v %+v", err, pb)
	}

	t0 := time.Now().UnixMicro()
	d := a.call("dial", map[string]any{"addr": rb["addr"], "timeout_ms": 30000})
	if d["ok"] != true || d["path"] != "hub" || d["exchange_ms"].(float64) <= 0 || d["ms"].(float64) <= 0 {
		t.Fatalf("dial: %v", d)
	}
	c := d["conn"].(string)
	if p := a.call("path", map[string]any{"conn": c}); p["path"] != "hub" {
		t.Fatalf("path: %v", p)
	}
	if w := a.call("wait_direct", map[string]any{"conn": c, "timeout_ms": 100}); w["ok"] != false || w["error"] != "timeout" {
		t.Fatalf("wait_direct: %v", w)
	}
	if rt := a.call("rtt", map[string]any{"conn": c, "size": 64, "count": 3}); rt["ok"] != true || len(rt["samples_ms"].([]any)) != 3 {
		t.Fatalf("rtt: %v", rt)
	}
	if s := a.call("send", map[string]any{"conn": c, "bytes": 4096}); s["ok"] != true || s["bytes"] != 4096.0 {
		t.Fatalf("send: %v", s)
	}
	// A reply that comes 3 s late: the confirmation travels the status path.
	m := a.call("msg", map[string]any{"conn": c, "cap": "note", "delay_ms": 3000, "wait": "both", "timeout_ms": 60000})
	if m["ok"] != true || m["confirmed_ms"] == nil || m["completed_ms"].(float64) < 3000 {
		t.Fatalf("msg note: %v", m)
	}
	// The payload of the throughput acceptance: 4 MiB as a binary
	// attachment of bench.sink (8.4, rev 5), with the link's counters
	// followed (loopback here: lo).
	f := a.call("msg", map[string]any{"conn": c, "cap": "sink", "bytes": 4 << 20, "wait": "both",
		"timeout_ms": 120000, "wire_dev": "lo"})
	if f["ok"] != true || f["bytes"] != float64(4<<20) || f["attached"] != float64(4<<20) || f["confirmed_ms"] == nil {
		t.Fatalf("msg with an attachment: %v", f)
	}
	if w, _ := f["wire"].(map[string]any); w == nil || w["tx_bytes"].(float64) < 4<<20 {
		t.Fatalf("wire of the attachment: %v", f["wire"])
	}
	t.Logf("4 MiB attachment through the hub: submit %v ms, confirmed %v ms, completed %v ms, wire %v",
		f["submit_ms"], f["confirmed_ms"], f["completed_ms"], f["wire"])
	// The second identity of B answers too (a contact exchange of its own).
	db := b.call("dial", map[string]any{"addr": ra["addr"], "from": 1, "timeout_ms": 30000})
	if db["ok"] != true {
		t.Fatalf("dial from identity 1: %v", db)
	}
	rx := b.call("rx_log", map[string]any{"since_us": t0})
	evs := rx["events"].([]any)
	var sawNote bool
	for _, e := range evs {
		if e.(map[string]any)["ix"] == m["ix"] {
			sawNote = true
		}
	}
	if !sawNote {
		t.Fatalf("rx_log has no entry for %v: %v", m["ix"], evs)
	}
	st := hub.call("hub_stats", nil)
	routes := st["routes"].(map[string]any)
	if routes["POST /relay/poll"] == nil || routes["POST /relay/send"] == nil {
		t.Fatalf("hub routes: %v", routes)
	}
	ev := hub.call("hub_events", map[string]any{"since_us": t0, "route": "POST /relay/send"})
	if len(ev["events"].([]any)) < 4 {
		t.Fatalf("hub events: %v", ev)
	}
	if s := b.call("stats", nil); s["rss_kb"].(float64) <= 0 || len(s["identities"].([]any)) != 2 {
		t.Fatalf("stats: %v", s)
	}
	if s := hub.call("stats", nil); s["rss_kb"].(float64) <= 0 {
		t.Fatalf("hub stats: %v", s)
	}
	if ns := a.call("node_status", nil); ns["ok"] != true || ns["hub"] == nil {
		t.Fatalf("node_status: %v", ns)
	}

	// The hub stops and returns; a message sent while it is down is
	// delivered after it returned.
	if s := hub.call("hub_stop", nil); s["ok"] != true {
		t.Fatalf("hub_stop: %v", s)
	}
	if s := hub.call("hub_stop", nil); s["ok"] != false {
		t.Fatalf("a second hub_stop: %v", s)
	}
	type answer = map[string]any
	pending := make(chan answer, 1)
	go func() {
		pending <- a.call("msg", map[string]any{"conn": c, "cap": "echo", "wait": "completed", "timeout_ms": 120000})
	}()
	time.Sleep(3 * time.Second)
	if s := hub.call("hub_start", nil); s["ok"] != true {
		t.Fatalf("hub_start: %v", s)
	}
	select {
	case p := <-pending:
		if p["ok"] != true || p["completed_ms"] == nil || p["completed_ms"].(float64) < 3000 {
			t.Fatalf("the message sent while the hub was down: %v", p)
		}
	case <-time.After(150 * time.Second):
		t.Fatal("the message sent while the hub was down was not delivered")
	}
	if c := a.call("close", map[string]any{"conn": c}); c["ok"] != true {
		t.Fatalf("close: %v", c)
	}
	if r := a.call("rtt", map[string]any{"conn": c, "count": 1}); r["ok"] != false || !strings.Contains(r["error"].(string), "unknown conn") {
		t.Fatalf("a closed handle: %v", r)
	}
}

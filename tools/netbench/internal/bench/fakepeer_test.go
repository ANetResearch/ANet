package bench

// A fake hub-based stack for the scenario tests: the test binary itself,
// started as a bench peer when NETBENCH_FAKE_PEER=1. Its relays and peers
// share state through files under NETBENCH_FAKE_DIR: a relay's directory
// holds "down" while its hub is stopped and a log of hub requests; a peer's
// directory holds the log of messages it received. A message waits while
// the sender's or the recipient's hub is down, as on the hub path.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

func fakePeerMain() {
	dir := os.Getenv("NETBENCH_FAKE_DIR")
	f := &fakePeer{dir: dir, conns: map[string]string{}}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var outMu sync.Mutex
	reply := func(id any, res map[string]any, err error) {
		m := map[string]any{"id": id, "ok": err == nil}
		if err != nil {
			m["error"] = err.Error()
		}
		for k, v := range res {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		outMu.Lock()
		os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		op, _ := req["op"].(string)
		if op == "stop" {
			reply(req["id"], nil, nil)
			os.Exit(0)
		}
		if op == "start" {
			res, err := f.start(req)
			reply(req["id"], res, err)
			continue
		}
		go func() {
			res, err := f.do(op, req)
			reply(req["id"], res, err)
		}()
	}
	os.Exit(0)
}

type fakePeer struct {
	dir   string
	relay bool
	me    string // this process's directory
	hub   string // the hub directory of a peer
	mu    sync.Mutex
	conns map[string]string
	next  int
}

func fakeNow() int64 { return time.Now().UnixMicro() }

func appendJSON(path string, v any) {
	b, _ := json.Marshal(v)
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer fh.Close()
	fh.Write(append(b, '\n'))
}

func readJSONL(path string) []map[string]any {
	b, _ := os.ReadFile(path)
	var out []map[string]any
	for _, line := range strings.Split(string(b), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func down(hub string) bool { _, err := os.Stat(filepath.Join(hub, "down")); return err == nil }

func (f *fakePeer) start(req map[string]any) (map[string]any, error) {
	role, _ := req["role"].(string)
	d, err := os.MkdirTemp(f.dir, role)
	if err != nil {
		return nil, err
	}
	f.me = d
	if role == "relay" {
		f.relay = true
		_ = os.WriteFile(filepath.Join(d, "reset"), []byte(fmt.Sprint(fakeNow())), 0o600)
		return map[string]any{"peer_id": filepath.Base(d), "addr": "fakehub:" + d}, nil
	}
	relay, _ := req["relay"].(string)
	if relay == "" {
		return nil, errors.New("needs_relay")
	}
	f.hub = strings.TrimPrefix(relay, "fakehub:")
	ids := 1.0
	if o, ok := req["opts"].(map[string]any); ok {
		if n, ok := o["identities"].(float64); ok {
			ids = n
		}
	}
	appendJSON(filepath.Join(f.hub, "ids.jsonl"), map[string]any{"n": ids})
	return map[string]any{"peer_id": filepath.Base(d), "addr": "fakepeer:" + d + "|" + f.hub}, nil
}

// deliver waits until both hubs are up, then logs the commit at the
// sender's hub and the receipt at the recipient.
func (f *fakePeer) deliver(to string, ix string, timeout time.Duration) (waited bool, err error) {
	target, toHub, _ := strings.Cut(strings.TrimPrefix(to, "fakepeer:"), "|")
	deadline := time.Now().Add(timeout)
	for down(f.hub) || down(toHub) {
		waited = true
		if time.Now().After(deadline) {
			return waited, errors.New("timeout")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t := fakeNow()
	appendJSON(filepath.Join(f.hub, "events.jsonl"), map[string]any{"t0_us": t, "t1_us": t + 2000, "route": "POST /relay/send", "status": 200})
	time.Sleep(10 * time.Millisecond)
	appendJSON(filepath.Join(target, "rx.jsonl"), map[string]any{"ix": ix, "t_us": fakeNow()})
	time.Sleep(10 * time.Millisecond)
	return waited, nil
}

func fakeMS(v any, def time.Duration) time.Duration {
	if f, ok := v.(float64); ok {
		return time.Duration(f) * time.Millisecond
	}
	return def
}

func (f *fakePeer) do(op string, req map[string]any) (map[string]any, error) {
	switch op {
	case "stats":
		return map[string]any{"rss_kb": 1000, "conns": 0, "streams": 0, "wire": nil}, nil
	case "hub_stop":
		if down(f.me) {
			return nil, errors.New("not running")
		}
		t := fakeNow()
		_ = os.WriteFile(filepath.Join(f.me, "down"), nil, 0o600)
		return map[string]any{"t_us": t}, nil
	case "hub_start":
		t := fakeNow()
		_ = os.Remove(filepath.Join(f.me, "down"))
		appendJSON(filepath.Join(f.me, "events.jsonl"), map[string]any{"t0_us": t + 5000, "t1_us": t + 6000, "route": "POST /relay/poll", "status": 200})
		return map[string]any{"t_us": t}, nil
	case "hub_federate":
		return map[string]any{}, nil
	case "hub_events":
		since, _ := req["since_us"].(float64)
		route, _ := req["route"].(string)
		var out []any
		for _, e := range readJSONL(filepath.Join(f.me, "events.jsonl")) {
			if e["t1_us"].(float64) >= since && strings.HasPrefix(e["route"].(string), route) {
				out = append(out, e)
			}
		}
		return map[string]any{"events": out}, nil
	case "hub_stats":
		b, _ := os.ReadFile(filepath.Join(f.me, "reset"))
		var since int64
		fmt.Sscan(string(b), &since)
		window := float64(fakeNow()-since) / 1e6
		ids := 0.0
		for _, e := range readJSONL(filepath.Join(f.me, "ids.jsonl")) {
			ids += e["n"].(float64)
		}
		polls := window * ids
		if reset, _ := req["reset"].(bool); reset {
			_ = os.WriteFile(filepath.Join(f.me, "reset"), []byte(fmt.Sprint(fakeNow())), 0o600)
		}
		res := map[string]any{"requests": polls, "bytes_in": polls * 300, "bytes_out": polls * 200, "window_s": window,
			"routes": map[string]any{"POST /relay/poll": map[string]any{"n": polls}}}
		if os.Getenv("NETBENCH_FAKE_P2P") == "1" {
			// One push channel per identity: a ping each way every 30 s, 20 bytes each.
			res["websocket"] = map[string]any{"open": ids, "upgrades": ids, "ping_in": window / 30 * ids, "ping_out": window / 30 * ids,
				"bytes_in": window / 30 * ids * 20, "bytes_out": window / 30 * ids * 20}
		}
		return res, nil
	case "rx_log":
		since, _ := req["since_us"].(float64)
		var out []any
		for _, e := range readJSONL(filepath.Join(f.me, "rx.jsonl")) {
			if e["t_us"].(float64) >= since {
				out = append(out, e)
			}
		}
		return map[string]any{"events": out}, nil
	case "dial":
		to, _ := req["addr"].(string)
		t0 := time.Now()
		f.mu.Lock()
		f.next++
		ix := fmt.Sprintf("ix_%s_%d", filepath.Base(f.me), f.next)
		c := fmt.Sprintf("c%d", f.next)
		f.conns[c] = to
		f.mu.Unlock()
		if _, err := f.deliver(to, ix, fakeMS(req["timeout_ms"], 15*time.Second)); err != nil {
			return nil, err
		}
		path := "hub"
		switch {
		case strings.HasSuffix(os.Args[0], "peer-goiroh"):
			path = "direct" // the fake standing in for the go-iroh peer
		case os.Getenv("NETBENCH_FAKE_P2P") == "1":
			path = "relay"
		}
		return map[string]any{"conn": c, "ms": float64(time.Since(t0).Microseconds()) / 1000, "path": path}, nil
	case "relay_retired":
		if os.Getenv("NETBENCH_FAKE_P2P") == "1" {
			return map[string]any{"available": true, "direct": true, "retired_ms": 31000.0}, nil
		}
		return map[string]any{"available": false, "reason": "no peer-to-peer configuration"}, nil
	case "close":
		return map[string]any{}, nil
	case "send":
		b, _ := req["bytes"].(float64)
		time.Sleep(20 * time.Millisecond)
		return map[string]any{"ms": 20.0, "bytes": b}, nil
	case "wait_direct":
		return nil, errors.New("timeout")
	case "msg":
		c, _ := req["conn"].(string)
		f.mu.Lock()
		to, ok := f.conns[c]
		f.next++
		ix := fmt.Sprintf("ix_%s_%d", filepath.Base(f.me), f.next)
		f.mu.Unlock()
		if !ok {
			return nil, errors.New("unknown conn")
		}
		t0 := time.Now()
		waited, err := f.deliver(to, ix, fakeMS(req["timeout_ms"], 2*time.Minute))
		res := map[string]any{"ix": ix, "t0_us": t0.UnixMicro(), "path": "hub", "confirmed_ms": nil, "completed_ms": nil}
		if os.Getenv("NETBENCH_FAKE_P2P") == "1" {
			res["path"] = "direct"
		}
		if waited {
			res["wait_reason"] = "home_unreachable"
		}
		if err != nil {
			res["error"] = err.Error()
			return res, nil
		}
		if req["cap"] == "note" {
			time.Sleep(50 * time.Millisecond)
		}
		if req["cap"] == "sink" {
			// The attachment call: a transfer the fake pretends took 300 ms.
			time.Sleep(30 * time.Millisecond)
			b, _ := req["bytes"].(float64)
			res["submit_ms"], res["attached"] = 5.0, b
			if os.Getenv("NETBENCH_FAKE_P2P") == "1" {
				res["peer_tx_bytes"] = b + 3000
			}
			if dev, _ := req["wire_dev"].(string); dev != "" {
				res["wire"] = map[string]any{"dev": dev, "tx_bytes": b + 90000, "rx_bytes": 70000.0, "payload_start_ms": 10.0, "payload_end_ms": 25.0}
			}
		}
		el := float64(time.Since(t0).Microseconds()) / 1000
		res["confirmed_ms"], res["completed_ms"] = el, el+1
		return res, nil
	}
	return nil, fmt.Errorf("unknown op %q", op)
}

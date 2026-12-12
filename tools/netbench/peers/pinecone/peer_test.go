// Process-level tests for the bench peer. This file is kept byte-identical in
// tools/netbench/peers/ironwood and tools/netbench/peers/pinecone.
//
// Each test builds the peer binary once, starts peer processes on 127.0.0.1,
// drives them over the stdio protocol and logs loopback numbers as lines
// starting with "RESULT". Environment:
//
//	NETBENCH_IDLE_SECONDS  idle measurement window (default 60, 10 with -short)
//	NETBENCH_MANY          peers linked to one node in TestManyPeers (default 256; 0 skips)

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "netbench-peer-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binPath = filepath.Join(dir, "peer-"+stackName)
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", binPath, ".")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// ---------------------------------------------------------------------------
// Process driver

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > 64<<10 {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-(32<<10):]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

type proc struct {
	t      *testing.T
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	wmu    sync.Mutex
	nextID atomic.Int64

	mu      sync.Mutex
	waiting map[int64]chan map[string]any
	events  []map[string]any
	done    chan struct{}
	stderr  *tailBuffer
}

func startProc(t *testing.T, name string) *proc {
	t.Helper()
	cmd := exec.Command(binPath, "--stdio", "--log-level", "warn")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &proc{t: t, name: name, cmd: cmd, stdin: stdin, waiting: map[int64]chan map[string]any{},
		done: make(chan struct{}), stderr: &tailBuffer{}}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.done)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 64<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				p.t.Errorf("%s: stdout line is not JSON: %q", p.name, sc.Text())
				continue
			}
			idv, ok := m["id"]
			if !ok {
				p.mu.Lock()
				p.events = append(p.events, m)
				p.mu.Unlock()
				continue
			}
			id := int64(idv.(float64))
			p.mu.Lock()
			ch := p.waiting[id]
			delete(p.waiting, id)
			p.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
		cmd.Wait()
	}()
	t.Cleanup(func() {
		p.stop()
		if t.Failed() {
			t.Logf("%s stderr:\n%s", p.name, p.stderr.String())
		}
	})
	return p
}

func (p *proc) call(op string, args map[string]any, timeout time.Duration) (map[string]any, error) {
	id := p.nextID.Add(1)
	req := map[string]any{"id": id, "op": op}
	for k, v := range args {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	ch := make(chan map[string]any, 1)
	p.mu.Lock()
	p.waiting[id] = ch
	p.mu.Unlock()
	p.wmu.Lock()
	_, err := p.stdin.Write(append(b, '\n'))
	p.wmu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if ok, _ := r["ok"].(bool); !ok {
			msg, _ := r["error"].(string)
			return r, errors.New(msg)
		}
		return r, nil
	case <-p.done:
		return nil, fmt.Errorf("%s exited", p.name)
	case <-time.After(timeout):
		return nil, fmt.Errorf("%s: %s timed out after %v", p.name, op, timeout)
	}
}

func (p *proc) must(op string, args map[string]any, timeout time.Duration) map[string]any {
	p.t.Helper()
	r, err := p.call(op, args, timeout)
	if err != nil {
		p.t.Fatalf("%s %s: %v", p.name, op, err)
	}
	return r
}

// stop asks the peer to exit and, failing that, ends it by its own PID.
func (p *proc) stop() {
	select {
	case <-p.done:
		return
	default:
	}
	p.call("stop", nil, 5*time.Second)
	p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		p.t.Errorf("%s (pid %d) did not exit; killing it", p.name, p.cmd.Process.Pid)
		p.cmd.Process.Kill()
		<-p.done
	}
}

func (p *proc) stats() (rssKB, conns, streams, tx, rx float64) {
	p.t.Helper()
	r := p.must("stats", nil, 5*time.Second)
	w, ok := r["wire"].(map[string]any)
	if !ok {
		p.t.Fatalf("%s: stats.wire is not an object: %v", p.name, r["wire"])
	}
	return r["rss_kb"].(float64), r["conns"].(float64), r["streams"].(float64), w["tx"].(float64), w["rx"].(float64)
}

func (p *proc) waitStats(what string, timeout time.Duration, ok func(conns, streams float64) bool) {
	p.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		_, c, s, _, _ := p.stats()
		if ok(c, s) {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: %s not reached within %v (conns %v, streams %v)", p.name, what, timeout, c, s)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Helpers

func seed(i int) string {
	return fmt.Sprintf("%064x", 0x1000+i)
}

func freePorts(t *testing.T, n int) []int {
	t.Helper()
	var ls []net.Listener
	var ports []int
	for i := 0; i < n; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ls = append(ls, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range ls {
		l.Close()
	}
	return ports
}

func samples(t *testing.T, r map[string]any) []float64 {
	t.Helper()
	raw, ok := r["samples_ms"].([]any)
	if !ok {
		t.Fatalf("samples_ms missing: %v", r)
	}
	v := make([]float64, len(raw))
	for i, x := range raw {
		v[i] = x.(float64)
	}
	sort.Float64s(v)
	return v
}

func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	i := int(p * float64(len(v)-1))
	return v[i]
}

func mibps(bytes, ms float64) float64 { return bytes / (1 << 20) / (ms / 1000) }

func idleWindow() time.Duration {
	if s := os.Getenv("NETBENCH_IDLE_SECONDS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			return time.Duration(v) * time.Second
		}
	}
	if testing.Short() {
		return 10 * time.Second
	}
	return 60 * time.Second
}

// ---------------------------------------------------------------------------
// Tests

func TestCommonFileInSync(t *testing.T) {
	for _, f := range []string{"common.go", "peer_test.go"} {
		mine, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, sib := range []string{"ironwood", "pinecone"} {
			if sib == stackName {
				continue
			}
			other, err := os.ReadFile(filepath.Join("..", sib, f))
			if err != nil {
				t.Skipf("sibling %s not present: %v", sib, err)
			}
			if !bytes.Equal(mine, other) {
				t.Errorf("%s differs from ../%s/%s; keep the shared files identical", f, sib, f)
			}
		}
	}
}

func TestProtocolErrors(t *testing.T) {
	a := startProc(t, "a")
	if _, err := a.call("dial", map[string]any{"addr": "00"}, 5*time.Second); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("dial before start: %v", err)
	}
	r := a.must("start", map[string]any{"listen_ip": "127.0.0.1", "key_seed": seed(1)}, 10*time.Second)
	r2 := startProc(t, "b").must("start", map[string]any{"listen_ip": "127.0.0.1", "key_seed": seed(1)}, 10*time.Second)
	if r["peer_id"] != r2["peer_id"] {
		t.Fatalf("key_seed is not deterministic: %v vs %v", r["peer_id"], r2["peer_id"])
	}
	if _, err := a.call("start", map[string]any{}, 5*time.Second); err == nil {
		t.Fatal("second start accepted")
	}
	if _, err := a.call("rtt", map[string]any{"conn": "nope"}, 5*time.Second); err == nil {
		t.Fatal("rtt on unknown conn accepted")
	}
	if _, err := a.call("frobnicate", nil, 5*time.Second); err == nil {
		t.Fatal("unknown op accepted")
	}
}

func TestTwoNodesDirect(t *testing.T) {
	a := startProc(t, "a")
	b := startProc(t, "b")
	a.must("start", map[string]any{"listen_ip": "127.0.0.1", "port": 0, "key_seed": seed(1)}, 10*time.Second)
	rb := b.must("start", map[string]any{"listen_ip": "127.0.0.1", "port": 0, "key_seed": seed(2)}, 10*time.Second)
	addrB := rb["addr"].(string)
	if !strings.Contains(addrB, "@tcp://127.0.0.1:") {
		t.Fatalf("addr with direct=true lacks the link URL: %q", addrB)
	}

	d := a.must("dial", map[string]any{"addr": addrB}, 20*time.Second)
	h := d["conn"].(string)
	if d["path"] != "direct" {
		t.Fatalf("dial path = %v, want direct", d["path"])
	}
	firstDial := d["ms"].(float64)
	pr := a.must("path", map[string]any{"conn": h}, 5*time.Second)
	if pr["path"] != "direct" {
		t.Fatalf("path = %v", pr["path"])
	}
	a.must("wait_direct", map[string]any{"conn": h, "timeout_ms": 1000}, 5*time.Second)

	rtt := samples(t, a.must("rtt", map[string]any{"conn": h, "size": 64, "count": 200}, 60*time.Second))

	const big = 100 << 20
	s := a.must("send", map[string]any{"conn": h, "bytes": big, "chunk": 65536}, 300*time.Second)
	if s["bytes"].(float64) != big {
		t.Fatalf("receiver counted %v bytes, want %d", s["bytes"], big)
	}
	sendMs := s["ms"].(float64)

	hr := a.must("hold", map[string]any{"conn": h, "streams": 100}, 30*time.Second)
	if hr["open"].(float64) != 100 {
		t.Fatalf("hold opened %v", hr["open"])
	}
	a.waitStats("100 held streams", 5*time.Second, func(c, s float64) bool { return c == 1 && s >= 100 })
	b.waitStats("100 served streams", 5*time.Second, func(c, s float64) bool { return c == 1 && s >= 100 })
	rssA, _, _, txA, rxA := a.stats()
	if txA == 0 || rxA == 0 {
		t.Fatalf("wire counters are zero: tx %v rx %v", txA, rxA)
	}

	a.must("close", map[string]any{"conn": h}, 10*time.Second)
	a.waitStats("no connections after close", 5*time.Second, func(c, s float64) bool { return c == 0 && s == 0 })
	b.waitStats("remote side closed", 5*time.Second, func(c, s float64) bool { return c == 0 && s == 0 })
	if _, err := a.call("rtt", map[string]any{"conn": h}, 5*time.Second); err == nil {
		t.Fatal("rtt on closed conn accepted")
	}

	// A fresh dial opens the direct link and the QUIC connection again.
	var dials []float64
	for i := 0; i < 5; i++ {
		d2 := a.must("dial", map[string]any{"addr": addrB, "fresh": true}, 20*time.Second)
		if d2["path"] != "direct" {
			t.Fatalf("redial path = %v", d2["path"])
		}
		dials = append(dials, d2["ms"].(float64))
		a.must("rtt", map[string]any{"conn": d2["conn"], "count": 1}, 10*time.Second)
		a.must("close", map[string]any{"conn": d2["conn"]}, 10*time.Second)
	}
	sort.Float64s(dials)

	// Reuse: fresh=false returns the existing connection.
	d3 := a.must("dial", map[string]any{"addr": addrB}, 20*time.Second)
	d4 := a.must("dial", map[string]any{"addr": addrB, "fresh": false}, 20*time.Second)
	if d3["conn"] != d4["conn"] {
		t.Fatalf("fresh=false opened a new connection: %v vs %v", d3["conn"], d4["conn"])
	}

	t.Logf("RESULT %s direct 1-hop: dial first %.1f ms, redial p50 %.1f ms; rtt64 p50 %.3f ms p90 %.3f ms; send 100 MiB %.0f ms = %.1f MiB/s; RSS after 100 MiB + 100 holds %.0f KiB",
		stackName, firstDial, pct(dials, 0.5), pct(rtt, 0.5), pct(rtt, 0.9), sendMs, mibps(big, sendMs), rssA)
}

func TestChain4(t *testing.T) {
	const n = 4
	ports := freePorts(t, n)
	nodes := make([]*proc, n)
	addrs := make([]string, n)
	for i := 0; i < n; i++ {
		nodes[i] = startProc(t, fmt.Sprintf("n%d", i))
		args := map[string]any{"listen_ip": "127.0.0.1", "port": ports[i], "direct": false, "key_seed": seed(10 + i)}
		if i > 0 {
			args["opts"] = map[string]any{"links": []string{fmt.Sprintf("tcp://127.0.0.1:%d", ports[i-1])}}
		}
		r := nodes[i].must("start", args, 15*time.Second)
		addrs[i] = r["addr"].(string)
		if strings.Contains(addrs[i], "@") {
			t.Fatalf("addr with direct=false carries a link URL: %q", addrs[i])
		}
	}

	// First dial right after the chain is built: includes overlay
	// convergence and lookup.
	d := nodes[n-1].must("dial", map[string]any{"addr": addrs[0], "timeout_ms": 30000}, 40*time.Second)
	if d["path"] != "overlay" {
		t.Fatalf("chain dial path = %v, want overlay", d["path"])
	}
	coldDial := d["ms"].(float64)
	nodes[n-1].must("close", map[string]any{"conn": d["conn"]}, 10*time.Second)

	time.Sleep(2 * time.Second)
	var dials []float64
	var h string
	for i := 0; i < 3; i++ {
		d = nodes[n-1].must("dial", map[string]any{"addr": addrs[0], "timeout_ms": 30000}, 40*time.Second)
		dials = append(dials, d["ms"].(float64))
		h = d["conn"].(string)
		if i < 2 {
			nodes[n-1].must("close", map[string]any{"conn": h}, 10*time.Second)
		}
	}
	sort.Float64s(dials)
	rtt3 := samples(t, nodes[n-1].must("rtt", map[string]any{"conn": h, "size": 64, "count": 100}, 60*time.Second))
	const ten = 10 << 20
	s := nodes[n-1].must("send", map[string]any{"conn": h, "bytes": ten}, 120*time.Second)
	if s["bytes"].(float64) != ten {
		t.Fatalf("receiver counted %v bytes", s["bytes"])
	}
	if _, err := nodes[n-1].call("wait_direct", map[string]any{"conn": h, "timeout_ms": 300}, 5*time.Second); err == nil || err.Error() != "timeout" {
		t.Fatalf("wait_direct on an overlay path: %v, want timeout", err)
	}
	pr := nodes[n-1].must("path", map[string]any{"conn": h}, 5*time.Second)
	if pr["path"] != "overlay" {
		t.Fatalf("path = %v", pr["path"])
	}

	// One overlay hop (adjacent nodes over a configured link).
	d1 := nodes[1].must("dial", map[string]any{"addr": addrs[0]}, 20*time.Second)
	if d1["path"] != "overlay" {
		t.Fatalf("1-hop dial over a configured link: path %v, want overlay", d1["path"])
	}
	rtt1 := samples(t, nodes[1].must("rtt", map[string]any{"conn": d1["conn"], "size": 64, "count": 100}, 60*time.Second))

	_, _, _, tx1, rx1 := nodes[1].stats()
	_, _, _, tx2, rx2 := nodes[2].stats()
	t.Logf("RESULT %s chain of 4 (3 links): cold dial %.1f ms, settled dial p50 %.1f ms; rtt64 p50 1 hop %.3f ms, 3 hops %.3f ms (p90 %.3f); send 10 MiB over 3 hops %.0f ms = %.1f MiB/s; relaying nodes wire tx+rx %.1f / %.1f MiB",
		stackName, coldDial, pct(dials, 0.5), pct(rtt1, 0.5), pct(rtt3, 0.5), pct(rtt3, 0.9), s["ms"].(float64), mibps(ten, s["ms"].(float64)),
		(tx1+rx1)/(1<<20), (tx2+rx2)/(1<<20))
}

func TestIdleWire(t *testing.T) {
	window := idleWindow()
	ports := freePorts(t, 2)
	mk := func(name string, i, port int, link int) (*proc, string) {
		p := startProc(t, name)
		args := map[string]any{"listen_ip": "127.0.0.1", "port": port, "direct": false, "key_seed": seed(40 + i)}
		if link > 0 {
			args["opts"] = map[string]any{"links": []string{fmt.Sprintf("tcp://127.0.0.1:%d", link)}}
		}
		r := p.must("start", args, 15*time.Second)
		return p, r["addr"].(string)
	}
	// Pair 1: one idle link, no QUIC connection.
	a, _ := mk("idle-a", 0, ports[0], 0)
	b, _ := mk("idle-b", 1, 0, ports[0])
	// Pair 2: one link carrying one idle QUIC connection with one held stream.
	c, cAddr := mk("idle-c", 2, ports[1], 0)
	d, _ := mk("idle-d", 3, 0, ports[1])
	dc := d.must("dial", map[string]any{"addr": cAddr}, 20*time.Second)
	d.must("hold", map[string]any{"conn": dc["conn"], "streams": 1}, 10*time.Second)

	time.Sleep(3 * time.Second)
	type snap struct{ rss, tx, rx float64 }
	take := func() []snap {
		var out []snap
		for _, p := range []*proc{a, b, c, d} {
			rss, _, _, tx, rx := p.stats()
			out = append(out, snap{rss, tx, rx})
		}
		return out
	}
	before := take()
	t.Logf("measuring idle traffic for %v", window)
	time.Sleep(window)
	after := take()
	perMin := func(i int) float64 {
		return (after[i].tx - before[i].tx + after[i].rx - before[i].rx) / window.Minutes()
	}
	d.waitStats("held connection still open", time.Second, func(c, s float64) bool { return c == 1 && s == 1 })
	t.Logf("RESULT %s idle over %v: link only %.0f B/min per link (tx+rx at one end; other end %.0f); link + 1 QUIC conn with keepalive %.0f B/min (other end %.0f); idle RSS %.0f KiB (1 link, no conn), %.0f KiB (1 link, 1 conn)",
		stackName, window, perMin(1), perMin(0), perMin(3), perMin(2), after[1].rss, after[3].rss)
}

func manyPeers() int {
	if s := os.Getenv("NETBENCH_MANY"); s != "" {
		v, _ := strconv.Atoi(s)
		return v
	}
	if testing.Short() {
		return 0
	}
	return 256
}

func TestManyPeers(t *testing.T) {
	n := manyPeers()
	if n <= 0 {
		t.Skip("NETBENCH_MANY=0 or -short")
	}
	relay := startProc(t, "relay")
	rr := relay.must("start", map[string]any{"role": "relay", "listen_ip": "127.0.0.1", "port": 0, "key_seed": seed(100)}, 15*time.Second)
	raddr := rr["addr"].(string)
	if !strings.HasPrefix(raddr, "tcp://") {
		t.Fatalf("relay addr is not a link URL: %q", raddr)
	}
	_, _, _, rtx0, rrx0 := relay.stats()

	peers := make([]*proc, n)
	addrs := make([]string, n)
	for i := range peers {
		peers[i] = startProc(t, fmt.Sprintf("p%d", i))
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	errs := make(chan error, n)
	t0 := time.Now()
	for i := range peers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := peers[i].call("start", map[string]any{"listen_ip": "127.0.0.1", "port": 0, "relay": raddr, "direct": false, "key_seed": seed(1000 + i)}, 30*time.Second)
			if err != nil {
				errs <- fmt.Errorf("p%d start: %v", i, err)
				return
			}
			addrs[i] = r["addr"].(string)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	startAll := time.Since(t0)
	time.Sleep(3 * time.Second)

	// The relay dials every peer through its link; every link must work.
	t0 = time.Now()
	var failed atomic.Int64
	var dialMs []float64
	var mu sync.Mutex
	for i := range peers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := relay.call("dial", map[string]any{"addr": addrs[i], "timeout_ms": 20000}, 30*time.Second)
			if err == nil {
				_, err = relay.call("rtt", map[string]any{"conn": r["conn"], "count": 1}, 10*time.Second)
			}
			if err != nil {
				failed.Add(1)
				t.Errorf("relay -> p%d: %v", i, err)
				return
			}
			mu.Lock()
			dialMs = append(dialMs, r["ms"].(float64))
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	sweep := time.Since(t0)
	if failed.Load() > 0 {
		t.Fatalf("%d of %d peers failed", failed.Load(), n)
	}
	sort.Float64s(dialMs)
	rss, conns, _, _, _ := relay.stats()

	// Two peers talk through the relay: the path is overlay and stays so.
	d := peers[0].must("dial", map[string]any{"addr": addrs[n-1]}, 20*time.Second)
	if d["path"] != "overlay" {
		t.Fatalf("peer-to-peer dial through the relay: path %v", d["path"])
	}
	rtt := samples(t, peers[0].must("rtt", map[string]any{"conn": d["conn"], "count": 50}, 30*time.Second))
	if _, err := peers[0].call("wait_direct", map[string]any{"conn": d["conn"], "timeout_ms": 200}, 5*time.Second); err == nil || err.Error() != "timeout" {
		t.Fatalf("wait_direct through the relay: %v, want timeout", err)
	}
	_, _, _, rtx1, rrx1 := relay.stats()
	t.Logf("RESULT %s %d peers linked to one relay: all started in %v; relay dial sweep %v (dial p50 %.1f ms, p99 %.1f ms); relay RSS %.0f KiB with %v conns; relay wire %.1f MiB; peer-relay-peer rtt64 p50 %.3f ms",
		stackName, n, startAll.Round(time.Millisecond), sweep.Round(time.Millisecond), pct(dialMs, 0.5), pct(dialMs, 0.99), rss, conns,
		(rtx1-rtx0+rrx1-rrx0)/(1<<20), pct(rtt, 0.5))
}

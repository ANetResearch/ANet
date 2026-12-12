package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"net/netip"

	"github.com/tmc/go-iroh/iroh"
)

// The bench peer is exercised as the driver uses it: a separate process
// per endpoint on 127.0.0.1, spoken to over standard input and output.

const mib = 1 << 20

func TestPeer(t *testing.T) {
	bin := buildPeer(t)
	t.Run("direct", func(t *testing.T) { testDirect(t, bin) })
	t.Run("relay", func(t *testing.T) { testRelay(t, bin, nil) })
	t.Run("rust_relay", func(t *testing.T) {
		rust := filepath.Join("..", "..", "bin", "peer-iroh")
		if v := os.Getenv("PEER_GOIROH_RUST_RELAY"); v != "" {
			rust = v
		}
		if _, err := os.Stat(rust); err != nil {
			t.Skipf("no peer-iroh at %s", rust)
		}
		// The child is looked up next to the peer binary.
		link := filepath.Join(filepath.Dir(bin), "peer-iroh")
		abs, _ := filepath.Abs(rust)
		if err := os.Symlink(abs, link); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
		testRelay(t, bin, obj{"relay_impl": "iroh"})
	})
	t.Run("inbound", func(t *testing.T) {
		n := 256
		if testing.Short() {
			n = 32
		}
		testInbound(t, bin, n)
	})
	t.Run("protocol_errors", func(t *testing.T) { testErrors(t, bin) })
}

func testDirect(t *testing.T, bin string) {
	seed := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	b := startProc(t, bin, "B")
	bs := b.must("start", obj{"listen_ip": "127.0.0.1", "key_seed": seed})
	if got, want := bs["peer_id"], seedPeerID(t, seed); got != want {
		t.Fatalf("peer_id from key_seed = %v, want %s", got, want)
	}
	idle := b.must("stats", nil)
	t.Logf("idle peer: rss_kb=%v conns=%v streams=%v wire=%v", idle["rss_kb"], idle["conns"], idle["streams"], idle["wire"])

	a := startProc(t, bin, "A")
	a.must("start", obj{"listen_ip": "127.0.0.1"})

	// Five fresh dials; the last one stays for the rest of the test.
	var dialMS []float64
	var conn string
	for i := 0; i < 5; i++ {
		d := a.must("dial", obj{"addr": bs["addr"]})
		if d["path"] != "direct" {
			t.Fatalf("dial path = %v, want direct", d["path"])
		}
		dialMS = append(dialMS, num(d["ms"]))
		conn = d["conn"].(string)
	}
	t.Logf("direct dial ms (handshake and first E exchange): %v; median %.2f", dialMS, median(dialMS))
	waitFor(t, "one connection after fresh dials", func() bool { return num(b.must("stats", nil)["conns"]) == 1 })

	p := a.must("path", obj{"conn": conn})
	if p["path"] != "direct" {
		t.Fatalf("path = %v", p["path"])
	}
	t.Logf("path: %v, stack rtt_ms %v", p["path"], p["rtt_ms"])
	w := a.must("wait_direct", obj{"conn": conn, "timeout_ms": 1000})
	if w["already"] != true {
		t.Errorf("wait_direct on a direct conn: already = %v", w["already"])
	}
	t.Logf("wait_direct on a direct conn answers at once: ms since dial %v", w["ms"])

	r := a.must("rtt", obj{"conn": conn, "size": 64, "count": 100, "interval_ms": 0})
	samples := nums(r["samples_ms"])
	if len(samples) != 100 {
		t.Fatalf("rtt samples = %d", len(samples))
	}
	t.Logf("direct rtt 64 B: p50 %.3f ms, p90 %.3f ms, max %.3f ms", pct(samples, 50), pct(samples, 90), pct(samples, 100))

	s := a.mustT("send", obj{"conn": conn, "bytes": 100 * mib, "chunk": 65536}, 120*time.Second)
	if num(s["bytes"]) != 100*mib {
		t.Fatalf("send bytes = %v", s["bytes"])
	}
	t.Logf("direct send 100 MiB: %.1f ms, %.1f MiB/s", num(s["ms"]), 100/(num(s["ms"])/1000))

	h := a.must("hold", obj{"conn": conn, "streams": 100})
	if num(h["open"]) != 100 {
		t.Fatalf("hold open = %v", h["open"])
	}
	waitFor(t, "100 held streams at the receiver", func() bool { return num(b.must("stats", nil)["streams"]) >= 100 })
	bst := b.must("stats", nil)
	ast := a.must("stats", nil)
	t.Logf("after hold 100: receiver %v; dialer %v", bst, ast)
	if num(bst["conns"]) != 1 {
		t.Errorf("receiver conns = %v, want 1", bst["conns"])
	}
	bw, aw := bst["wire"].(map[string]any), ast["wire"].(map[string]any)
	if num(bw["rx"]) < 100*mib || num(aw["tx"]) < 100*mib {
		t.Errorf("wire counters below the payload: receiver %v, dialer %v", bw, aw)
	}
	t.Logf("wire overhead of 100 MiB: dialer tx %.2f%%", (num(aw["tx"])/(100*mib)-1)*100)

	// Idle traffic of one connection with 100 held streams: datagrams as
	// go-iroh's socket counts them, bytes as the wire counter counts them.
	idleFor := 10 * time.Second
	if v := os.Getenv("PEER_GOIROH_IDLE_SECS"); v != "" {
		var secs int
		fmt.Sscanf(v, "%d", &secs)
		idleFor = time.Duration(secs) * time.Second
	}
	s0 := a.must("stats", nil)
	time.Sleep(idleFor)
	s1 := a.must("stats", nil)
	dq := num(s1["wire"].(map[string]any)["tx"]) - num(s0["wire"].(map[string]any)["tx"])
	dd := num(s1["socket"].(map[string]any)["send_ipv4"]) - num(s0["socket"].(map[string]any)["send_ipv4"])
	t.Logf("idle direct connection, dialer, %v: %.0f datagrams, %.0f B sent", idleFor, dd, dq)

	a.must("close", obj{"conn": conn})
	if _, err := a.call("path", obj{"conn": conn}, 5*time.Second); err == nil {
		t.Errorf("path on a closed conn succeeded")
	}
	waitFor(t, "receiver back to no connections", func() bool {
		st := b.must("stats", nil)
		return num(st["conns"]) == 0 && num(st["streams"]) == 0
	})

	// fresh: false reuses a live connection.
	d1 := a.must("dial", obj{"addr": bs["addr"]})
	d2 := a.must("dial", obj{"addr": bs["addr"], "fresh": false})
	t.Logf("dial fresh %.2f ms, then fresh=false %.2f ms", num(d1["ms"]), num(d2["ms"]))
	if d1["conn"] != d2["conn"] {
		t.Errorf("fresh=false returned %v, want %v", d2["conn"], d1["conn"])
	}
	if num(b.must("stats", nil)["conns"]) != 1 {
		t.Errorf("fresh=false opened another connection")
	}
}

func testRelay(t *testing.T, bin string, relayOpts obj) {
	r := startProc(t, bin, "R")
	ra := r.must("start", obj{"role": "relay", "listen_ip": "127.0.0.1", "opts": relayOpts})
	t.Logf("relay addr: %.120s...", ra["addr"])
	if !strings.HasPrefix(fmt.Sprint(ra["addr"]), "iroh-relay:?url=") {
		t.Fatalf("relay addr = %v", ra["addr"])
	}

	b := startProc(t, bin, "B")
	t0 := time.Now()
	bs := b.must("start", obj{"listen_ip": "127.0.0.1", "relay": ra["addr"], "direct": false})
	t.Logf("start with relay: %v", time.Since(t0).Round(time.Millisecond))
	if strings.Contains(fmt.Sprint(bs["addr"]), "&ip=") {
		t.Fatalf("direct: false addr lists IP addresses: %v", bs["addr"])
	}
	a := startProc(t, bin, "A")
	a.must("start", obj{"listen_ip": "127.0.0.1", "relay": ra["addr"], "direct": false})

	d := a.must("dial", obj{"addr": bs["addr"]})
	conn := d["conn"].(string)
	t.Logf("relay-first dial: %.2f ms, path at answer %v", num(d["ms"]), d["path"])
	w, err := a.call("wait_direct", obj{"conn": conn, "timeout_ms": 10000}, 20*time.Second)
	if err != nil {
		t.Errorf("wait_direct after a relay-first dial: %v", err)
	} else {
		t.Logf("direct path: %v ms after wait_direct, %v ms after dial (already %v)", w["ms"], w["since_dial_ms"], w["already"])
	}
	if d["path"] == "relay" && err == nil {
		waitFor(t, "a path event to direct", func() bool {
			for _, e := range a.eventsOf("path") {
				if e["conn"] == conn && e["path"] == "direct" {
					return true
				}
			}
			return false
		})
	}
	s := a.mustT("send", obj{"conn": conn, "bytes": 10 * mib, "chunk": 65536}, 120*time.Second)
	if num(s["bytes"]) != 10*mib {
		t.Fatalf("send bytes = %v", s["bytes"])
	}
	p := a.must("path", obj{"conn": conn})
	t.Logf("send 10 MiB on path %v: %.1f MiB/s", p["path"], 10/(num(s["ms"])/1000))

	// A peer without IP transports: every packet goes through the relay.
	c := startProc(t, bin, "C")
	cs := c.must("start", obj{"listen_ip": "127.0.0.1", "relay": ra["addr"], "direct": false, "opts": obj{"relay_only": true}})
	d = a.must("dial", obj{"addr": cs["addr"]})
	if d["path"] != "relay" {
		t.Fatalf("dial to a relay-only peer: path %v", d["path"])
	}
	rr := a.must("rtt", obj{"conn": d["conn"], "size": 64, "count": 20})
	s = a.mustT("send", obj{"conn": d["conn"], "bytes": 10 * mib, "chunk": 65536}, 120*time.Second)
	p = a.must("path", obj{"conn": d["conn"]})
	if p["path"] != "relay" {
		t.Errorf("relay-only connection reports path %v", p["path"])
	}
	t.Logf("relayed only: dial %.2f ms, rtt p50 %.3f ms, send 10 MiB %.1f MiB/s",
		num(d["ms"]), median(nums(rr["samples_ms"])), 10/(num(s["ms"])/1000))
	rs := r.must("stats", nil)
	t.Logf("relay stats: %v", rs)
	if num(rs["conns"]) < 3 {
		t.Errorf("relay conns = %v, want at least 3", rs["conns"])
	}
	if _, err := r.call("dial", obj{"addr": bs["addr"]}, 5*time.Second); err == nil {
		t.Errorf("dial on a relay succeeded")
	}
}

// testInbound dials one peer from n in-process go-iroh endpoints at once,
// each completing one empty echo exchange.
func testInbound(t *testing.T, bin string, n int) {
	b := startProc(t, bin, "B")
	bs := b.must("start", obj{"listen_ip": "127.0.0.1"})
	target, err := parsePeer(bs["addr"].(string))
	if err != nil {
		t.Fatal(err)
	}
	before := num(b.must("stats", nil)["rss_kb"])
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var eps []*iroh.Endpoint
	defer func() {
		for _, ep := range eps {
			_ = ep.Shutdown(context.Background())
		}
	}()
	var failed atomic.Int64
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []*iroh.Conn
	t0 := time.Now()
	for i := 0; i < n; i++ {
		ep, err := iroh.Bind(ctx, iroh.WithBindAddr(mustAddrPort("127.0.0.1:0")))
		if err != nil {
			t.Fatal(err)
		}
		eps = append(eps, ep)
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := ep.Connect(ctx, target, alpn)
			if err == nil {
				var g gauge
				err = emptyEcho(ctx, c, &g)
			}
			if err != nil {
				failed.Add(1)
				t.Logf("inbound dial: %v", err)
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}()
	}
	wg.Wait()
	took := time.Since(t0)
	if f := failed.Load(); f > 0 {
		t.Fatalf("%d of %d inbound connections failed", f, n)
	}
	waitFor(t, "all inbound connections counted", func() bool { return num(b.must("stats", nil)["conns"]) == float64(n) })
	after := num(b.must("stats", nil)["rss_kb"])
	t.Logf("%d concurrent inbound connections with one echo each: %v; %.0f KiB RSS per connection on the accepting peer",
		n, took.Round(time.Millisecond), (after-before)/float64(n))
}

func testErrors(t *testing.T, bin string) {
	a := startProc(t, bin, "A")
	if _, err := a.call("dial", obj{"addr": "iroh:?id=00"}, 5*time.Second); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Errorf("dial before start: %v", err)
	}
	st := a.must("stats", nil)
	if st["wire"] != nil || num(st["conns"]) != 0 {
		t.Errorf("stats before start: %v", st)
	}
	a.must("start", obj{"listen_ip": "127.0.0.1"})
	if _, err := a.call("start", obj{"listen_ip": "127.0.0.1"}, 5*time.Second); err == nil {
		t.Errorf("second start succeeded")
	}
	if _, err := a.call("no-such-op", nil, 5*time.Second); err == nil {
		t.Errorf("unknown op succeeded")
	}
	if _, err := a.call("rtt", obj{"conn": "c99"}, 5*time.Second); err == nil {
		t.Errorf("rtt on an unknown conn succeeded")
	}
	// A peer that does not exist: nothing answers on the port.
	dead := "iroh:?id=" + seedPeerID(t, strings.Repeat("ab", 32)) + "&ip=127.0.0.1%3A9"
	t0 := time.Now()
	if _, err := a.call("dial", obj{"addr": dead, "timeout_ms": 2000}, 10*time.Second); err == nil {
		t.Errorf("dial to an unreachable peer succeeded")
	} else {
		t.Logf("unreachable peer: %v after %v", err, time.Since(t0).Round(time.Millisecond))
	}
	// A line that is not a JSON object is answered with id null.
	if _, err := a.in.Write([]byte("[1,2]\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "an answer with id null", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.nullAnswers > 0
	})
	// stop answers and exits.
	a.must("stop", nil)
	select {
	case <-a.exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("no exit after stop")
	}
	// End of standard input exits as well.
	b := startProc(t, bin, "B")
	b.must("start", obj{"listen_ip": "127.0.0.1"})
	_ = b.in.Close()
	select {
	case <-b.exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("no exit at end of input")
	}
}

type obj = map[string]any

type proc struct {
	t      *testing.T
	name   string
	cmd    *exec.Cmd
	in     io.WriteCloser
	logf   string
	exited chan struct{}

	mu          sync.Mutex
	nextID      int64
	waiting     map[int64]chan obj
	events      []obj
	nullAnswers int
}

func startProc(t *testing.T, bin, name string) *proc {
	t.Helper()
	logf := filepath.Join(t.TempDir(), name+".log")
	lf, err := os.Create(logf)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "--stdio", "--log-level", "info")
	cmd.Stderr = lf
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{t: t, name: name, cmd: cmd, in: in, logf: logf, exited: make(chan struct{}), waiting: map[int64]chan obj{}}
	go func() {
		defer close(p.exited)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var m obj
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("%s: non-JSON line on stdout: %q", name, sc.Text())
				continue
			}
			if _, ok := m["event"]; ok {
				p.mu.Lock()
				p.events = append(p.events, m)
				p.mu.Unlock()
				continue
			}
			if m["id"] == nil {
				p.mu.Lock()
				p.nullAnswers++
				p.mu.Unlock()
				continue
			}
			id := int64(num(m["id"]))
			p.mu.Lock()
			ch := p.waiting[id]
			delete(p.waiting, id)
			p.mu.Unlock()
			if ch == nil {
				t.Errorf("%s: response to no request: %v", name, m)
				continue
			}
			ch <- m
		}
		_ = cmd.Wait()
		_ = lf.Close()
	}()
	t.Cleanup(p.stop)
	return p
}

// stop asks the process to stop, then closes its input, and kills it by
// its own PID only if it has not exited within ten seconds.
func (p *proc) stop() {
	select {
	case <-p.exited:
	default:
		_, _ = p.call("stop", nil, 5*time.Second)
	}
	_ = p.in.Close()
	select {
	case <-p.exited:
	case <-time.After(10 * time.Second):
		p.t.Errorf("%s (pid %d) did not exit; killing it", p.name, p.cmd.Process.Pid)
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
	if p.t.Failed() || os.Getenv("PEER_TEST_LOGS") != "" {
		if b, err := os.ReadFile(p.logf); err == nil {
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) > 40 {
				lines = lines[len(lines)-40:]
			}
			p.t.Logf("%s stderr (tail):\n%s", p.name, strings.Join(lines, "\n"))
		}
	}
}

func (p *proc) call(op string, args obj, timeout time.Duration) (obj, error) {
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	ch := make(chan obj, 1)
	p.waiting[id] = ch
	p.mu.Unlock()
	req := obj{}
	for k, v := range args {
		req[k] = v
	}
	req["id"] = id
	req["op"] = op
	b, _ := json.Marshal(req)
	if _, err := p.in.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m["ok"] != true {
			return nil, fmt.Errorf("%v", m["error"])
		}
		return m, nil
	case <-p.exited:
		return nil, errors.New("process exited")
	case <-time.After(timeout):
		return nil, fmt.Errorf("%s %s: no answer in %v", p.name, op, timeout)
	}
}

func (p *proc) mustT(op string, args obj, timeout time.Duration) obj {
	p.t.Helper()
	m, err := p.call(op, args, timeout)
	if err != nil {
		p.t.Fatalf("%s %s %v: %v", p.name, op, args, err)
	}
	return m
}

func (p *proc) must(op string, args obj) obj {
	p.t.Helper()
	return p.mustT(op, args, 30*time.Second)
}

func (p *proc) eventsOf(kind string) []obj {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []obj
	for _, e := range p.events {
		if e["event"] == kind {
			out = append(out, e)
		}
	}
	return out
}

func buildPeer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "peer-goiroh")
	gocmd := "go"
	if root := runtime.GOROOT(); root != "" {
		if _, err := os.Stat(filepath.Join(root, "bin", "go")); err == nil {
			gocmd = filepath.Join(root, "bin", "go")
		}
	}
	cmd := exec.Command(gocmd, "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// seedPeerID is the hexadecimal Ed25519 public key of a 32-byte seed.
func seedPeerID(t *testing.T, seedHex string) string {
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatal(err)
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return hex.EncodeToString(pub)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

func nums(v any) []float64 {
	l, _ := v.([]any)
	out := make([]float64, 0, len(l))
	for _, x := range l {
		out = append(out, num(x))
	}
	return out
}

func pct(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	i := int(p / 100 * float64(len(s)-1))
	return s[i]
}

func median(xs []float64) float64 { return pct(xs, 50) }

func mustAddrPort(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

func TestAddrRoundTrip(t *testing.T) {
	id := seedPeerID(t, strings.Repeat("07", 32))
	in := "iroh:?id=" + id + "&relay=https%3A%2F%2F127.0.0.1%3A4433%2F&ip=127.0.0.1%3A5000&ip=%5B%3A%3A1%5D%3A5001"
	a, err := parsePeer(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(a.IPAddrs()); got != 2 {
		t.Fatalf("ip addrs = %d", got)
	}
	if got := len(a.RelayURLs()); got != 1 {
		t.Fatalf("relay urls = %d", got)
	}
	b, err := parsePeer(encodePeer(a))
	if err != nil {
		t.Fatal(err)
	}
	if encodePeer(a) != encodePeer(b) {
		t.Fatalf("round trip: %s != %s", encodePeer(a), encodePeer(b))
	}
	// The relay addr format of peer-iroh.
	r, err := parseRelay("iroh-relay:?url=https%3A%2F%2F10.0.0.1%3A4433%2F&qad=4433&ca=0102fa")
	if err != nil {
		t.Fatal(err)
	}
	if r.url.String() != "https://10.0.0.1:4433/" || r.qadPort != 4433 || hex.EncodeToString(r.caDER) != "0102fa" {
		t.Fatalf("relay addr = %+v", r)
	}
	if s := encodeRelay(r); s != "iroh-relay:?url=https%3A%2F%2F10.0.0.1%3A4433%2F&qad=4433&ca=0102fa" {
		t.Fatalf("encoded relay addr = %s", s)
	}
	for _, bad := range []string{"", "iroh:?ip=1.2.3.4%3A5", "tcp://x", "iroh:?id=zz"} {
		if _, err := parsePeer(bad); err == nil {
			t.Errorf("parsePeer(%q) succeeded", bad)
		}
	}
}

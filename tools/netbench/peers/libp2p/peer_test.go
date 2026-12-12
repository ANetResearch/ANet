package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/binary"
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
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	quic "github.com/libp2p/go-libp2p/p2p/transport/quic"
)

// The bench peer is exercised as the driver uses it: a separate process
// per endpoint on 127.0.0.1, spoken to over standard input and output.

const mib = 1 << 20

func TestPeer(t *testing.T) {
	bin := buildPeer(t)
	t.Run("direct", func(t *testing.T) { testDirect(t, bin) })
	t.Run("tcp", func(t *testing.T) { testTCP(t, bin) })
	t.Run("relay", func(t *testing.T) { testRelay(t, bin, nil) })
	t.Run("relay_public_cidrs", func(t *testing.T) {
		testRelay(t, bin, map[string]any{"public_cidrs": []string{"127.0.0.0/8"}})
	})
	t.Run("inbound256", func(t *testing.T) {
		if testing.Short() {
			t.Skip("256 in-process dialers; skipped in -short")
		}
		testInbound(t, bin, 256)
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
	var dialMS, connectMS []float64
	var conn string
	for i := 0; i < 5; i++ {
		d := a.must("dial", obj{"addr": bs["addr"]})
		if d["path"] != "direct" {
			t.Fatalf("dial path = %v, want direct", d["path"])
		}
		dialMS = append(dialMS, num(d["ms"]))
		connectMS = append(connectMS, num(d["connect_ms"]))
		conn = d["conn"].(string)
	}
	t.Logf("direct QUIC dial ms (to first E exchange): %v; median %.2f; connect+identify median %.2f",
		dialMS, median(dialMS), median(connectMS))
	waitFor(t, "one connection after fresh dials", func() bool { return num(b.must("stats", nil)["conns"]) == 1 })

	p := a.must("path", obj{"conn": conn})
	if p["path"] != "direct" {
		t.Fatalf("path = %v", p["path"])
	}
	t.Logf("path: %v, stack rtt_ms %v", p["path"], p["rtt_ms"])
	w := a.must("wait_direct", obj{"conn": conn, "timeout_ms": 1000})
	t.Logf("wait_direct on a direct conn answers at once: ms since dial %v", w["ms"])

	r := a.must("rtt", obj{"conn": conn, "size": 64, "count": 100, "interval_ms": 0})
	samples := nums(r["samples_ms"])
	if len(samples) != 100 {
		t.Fatalf("rtt samples = %d", len(samples))
	}
	t.Logf("direct QUIC rtt 64 B: p50 %.3f ms, p90 %.3f ms, max %.3f ms", pct(samples, 50), pct(samples, 90), pct(samples, 100))

	s := a.mustT("send", obj{"conn": conn, "bytes": 100 * mib, "chunk": 65536}, 120*time.Second)
	if num(s["bytes"]) != 100*mib {
		t.Fatalf("send bytes = %v", s["bytes"])
	}
	t.Logf("direct QUIC send 100 MiB: %.1f ms, %.1f MiB/s", num(s["ms"]), 100/(num(s["ms"])/1000))

	h := a.must("hold", obj{"conn": conn, "streams": 100})
	if num(h["open"]) != 100 {
		t.Fatalf("hold open = %v (%v)", h["open"], h["note"])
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
	t.Logf("wire overhead of 100 MiB over QUIC: dialer tx %.2f%%", (num(aw["tx"])/(100*mib)-1)*100)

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
	if num(b.must("stats", nil)["conns"]) != 1 {
		t.Errorf("fresh=false opened another connection")
	}
}

func testTCP(t *testing.T, bin string) {
	b := startProc(t, bin, "B")
	bs := b.must("start", obj{"listen_ip": "127.0.0.1"})
	a := startProc(t, bin, "A")
	a.must("start", obj{"listen_ip": "127.0.0.1", "opts": obj{"transports": []string{"tcp"}}})
	var dialMS []float64
	var conn string
	for i := 0; i < 5; i++ {
		d := a.must("dial", obj{"addr": bs["addr"]})
		dialMS = append(dialMS, num(d["ms"]))
		conn = d["conn"].(string)
	}
	t.Logf("direct TCP (Noise, yamux) dial ms: %v; median %.2f", dialMS, median(dialMS))
	r := a.must("rtt", obj{"conn": conn, "size": 64, "count": 100})
	samples := nums(r["samples_ms"])
	t.Logf("direct TCP rtt 64 B: p50 %.3f ms; stack rtt_ms %v", pct(samples, 50), a.must("path", obj{"conn": conn})["rtt_ms"])
	s := a.mustT("send", obj{"conn": conn, "bytes": 100 * mib}, 120*time.Second)
	if num(s["bytes"]) != 100*mib {
		t.Fatalf("send bytes = %v", s["bytes"])
	}
	t.Logf("direct TCP send 100 MiB: %.1f ms, %.1f MiB/s", num(s["ms"]), 100/(num(s["ms"])/1000))
	// More streams than QUIC's 256 per connection: yamux has no such cap.
	h := a.must("hold", obj{"conn": conn, "streams": 300})
	if num(h["open"]) != 300 {
		t.Fatalf("hold open = %v (%v)", h["open"], h["note"])
	}
	waitFor(t, "300 held streams at the receiver", func() bool { return num(b.must("stats", nil)["streams"]) >= 300 })
	ast := a.must("stats", nil)
	aw := ast["wire"].(map[string]any)
	t.Logf("TCP dialer after 100 MiB and 300 streams: %v; tx overhead %.2f%%", ast, (num(aw["tx"])/(100*mib)-1)*100)
}

func testRelay(t *testing.T, bin string, opts obj) {
	r := startProc(t, bin, "R")
	rs := r.must("start", obj{"role": "relay", "listen_ip": "127.0.0.1"})
	ridle := r.must("stats", nil)

	peerStart := obj{"listen_ip": "127.0.0.1", "relay": rs["addr"], "direct": false}
	if opts != nil {
		peerStart["opts"] = opts
	}
	b := startProc(t, bin, "B")
	bs := b.must("start", peerStart)
	for _, part := range strings.Split(bs["addr"].(string), ",") {
		if !strings.Contains(part, "/p2p-circuit/") {
			t.Fatalf("direct: false addr lists a direct address: %s", part)
		}
	}
	a := startProc(t, bin, "A")
	a.must("start", peerStart)

	d := a.must("dial", obj{"addr": bs["addr"]})
	if d["path"] != "relay" {
		t.Fatalf("dial path = %v, want relay", d["path"])
	}
	conn := d["conn"].(string)
	t.Logf("relayed dial: %.2f ms (connect+identify %.2f ms)", num(d["ms"]), num(d["connect_ms"]))

	if opts == nil {
		// Measure the relayed path before anything could upgrade it.
		r1 := a.must("rtt", obj{"conn": conn, "size": 64, "count": 100})
		t.Logf("relayed rtt 64 B: p50 %.3f ms; stack rtt_ms %v", pct(nums(r1["samples_ms"]), 50), a.must("path", obj{"conn": conn})["rtt_ms"])
		s := a.mustT("send", obj{"conn": conn, "bytes": 10 * mib}, 120*time.Second)
		if num(s["bytes"]) != 10*mib {
			t.Fatalf("relayed send bytes = %v", s["bytes"])
		}
		t.Logf("relayed send 10 MiB: %.1f ms, %.1f MiB/s", num(s["ms"]), 10/(num(s["ms"])/1000))
		h := a.must("hold", obj{"conn": conn, "streams": 100})
		if num(h["open"]) != 100 {
			t.Fatalf("relayed hold open = %v (%v)", h["open"], h["note"])
		}
		if p := a.must("path", obj{"conn": conn}); p["path"] != "relay" {
			t.Errorf("path after relayed traffic = %v", p["path"])
		}
		rst := r.must("stats", nil)
		t.Logf("relay: idle rss_kb %v; after 10 MiB and 100 streams %v", ridle["rss_kb"], rst)
	}

	w, err := a.call("wait_direct", obj{"conn": conn, "timeout_ms": 8000}, 15*time.Second)
	if err != nil {
		t.Logf("wait_direct (opts %v): %v", opts, err)
		if p := a.must("path", obj{"conn": conn}); p["path"] != "relay" {
			t.Errorf("path after a wait_direct timeout = %v", p["path"])
		}
		return
	}
	t.Logf("wait_direct (opts %v): direct after %.1f ms; path events seen: %v", opts, num(w["ms"]), a.eventsOf("path"))
	if p := a.must("path", obj{"conn": conn}); p["path"] != "direct" {
		t.Errorf("path after wait_direct = %v", p["path"])
	}
	s := a.mustT("send", obj{"conn": conn, "bytes": 10 * mib}, 120*time.Second)
	t.Logf("send 10 MiB after the upgrade: %.1f MiB/s", 10/(num(s["ms"])/1000))
}

// testInbound connects n separate in-process libp2p hosts to one bench
// peer process, each completing one E exchange, as the idle-memory
// scenario's neighbours do.
func testInbound(t *testing.T, bin string, n int) {
	b := startProc(t, bin, "B")
	bs := b.must("start", obj{"listen_ip": "127.0.0.1"})
	before := b.must("stats", nil)
	ai, err := parsePeerAddr(bs["addr"].(string))
	if err != nil {
		t.Fatal(err)
	}
	hosts := make([]host.Host, n)
	t.Cleanup(func() {
		for _, h := range hosts {
			if h != nil {
				_ = h.Close()
			}
		}
	})
	sem := make(chan struct{}, 32)
	errs := make(chan error, n)
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := range hosts {
		h, err := libp2p.New(libp2p.NoListenAddrs, libp2p.Transport(quic.NewTransport), libp2p.DisableRelay(),
			libp2p.DisableMetrics(), libp2p.ResourceManager(&network.NullResourceManager{}))
		if err != nil {
			t.Fatal(err)
		}
		hosts[i] = h
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs <- echoFrom(h, ai)
		}()
	}
	wg.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		if err != nil {
			failed++
			if failed == 1 {
				t.Errorf("inbound connection: %v", err)
			}
		}
	}
	if failed > 0 {
		t.Fatalf("%d of %d inbound connections failed", failed, n)
	}
	elapsed := time.Since(t0)
	waitFor(t, "all inbound connections counted", func() bool { return num(b.must("stats", nil)["conns"]) >= float64(n) })
	time.Sleep(2 * time.Second) // let identify and the first keep-alives settle
	after := b.must("stats", nil)
	if num(after["conns"]) != float64(n) {
		t.Errorf("conns = %v, want %d", after["conns"], n)
	}
	perConn := (num(after["rss_kb"]) - num(before["rss_kb"])) / float64(n)
	t.Logf("%d inbound QUIC connections in %v: rss_kb %v -> %v (%.0f kB per connection); stats %v",
		n, elapsed.Round(time.Millisecond), before["rss_kb"], after["rss_kb"], perConn, after)
}

func echoFrom(h host.Host, ai peer.AddrInfo) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Connect(ctx, ai); err != nil {
		return err
	}
	s, err := h.NewStream(ctx, ai.ID, protoID)
	if err != nil {
		return err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := s.Write([]byte{'E', 0, 0, 0, 1, 'x'}); err != nil {
		return err
	}
	var back [5]byte
	if _, err := io.ReadFull(s, back[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(back[:4]) != 1 || back[4] != 'x' {
		return errors.New("bad echo")
	}
	return nil
}

func testErrors(t *testing.T, bin string) {
	p := startProc(t, bin, "P")
	if _, err := p.call("dial", obj{"addr": "/p2p/12D3KooWA4Xop1JaT3MHxwYMkCepYsv4iPVopMXwCz5iHYdBfeSB"}, 5*time.Second); err == nil || err.Error() != "not started" {
		t.Errorf("dial before start: %v", err)
	}
	st := p.must("stats", nil)
	if st["wire"] != nil {
		t.Errorf("stats before start: %v", st)
	}
	p.must("start", obj{"listen_ip": "127.0.0.1"})
	if _, err := p.call("start", obj{"listen_ip": "127.0.0.1"}, 5*time.Second); err == nil {
		t.Errorf("second start succeeded")
	}
	if _, err := p.call("bogus", nil, 5*time.Second); err == nil {
		t.Errorf("unknown op succeeded")
	}
	if _, err := p.call("wait_direct", obj{"conn": "c99"}, 5*time.Second); err == nil {
		t.Errorf("wait_direct on an unknown conn succeeded")
	}
	// A dial to an address nobody listens on fails within its timeout.
	t0 := time.Now()
	_, err := p.call("dial", obj{"addr": "/ip4/127.0.0.1/udp/9/quic-v1/p2p/12D3KooWA4Xop1JaT3MHxwYMkCepYsv4iPVopMXwCz5iHYdBfeSB", "timeout_ms": 1500}, 10*time.Second)
	if err == nil || time.Since(t0) > 5*time.Second {
		t.Errorf("dial to nowhere: %v after %v", err, time.Since(t0))
	}
	if _, err := p.call("start", obj{"role": "rendezvous"}, 5*time.Second); err == nil {
		t.Errorf("unknown role accepted")
	}
}

// ---- process harness ----

type obj = map[string]any

type proc struct {
	t      *testing.T
	name   string
	cmd    *exec.Cmd
	in     io.WriteCloser
	logf   string
	exited chan struct{}

	mu      sync.Mutex
	nextID  int64
	waiting map[int64]chan obj
	events  []obj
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
	_, _ = p.call("stop", nil, 5*time.Second)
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
	bin := filepath.Join(t.TempDir(), "peer-libp2p")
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

func seedPeerID(t *testing.T, seedHex string) string {
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatal(err)
	}
	k, err := crypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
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

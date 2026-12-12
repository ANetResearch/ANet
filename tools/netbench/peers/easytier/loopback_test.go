package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestLoopback drives three bench peer processes on 127.0.0.1 through the
// protocol: a relay (EasyTier shared node) and two peers. It runs twice:
// with direct addresses in the peers' addr, and without them. It needs the
// EasyTier programs that build.sh fetches (../../bin, or EASYTIER_CORE and
// EASYTIER_CLI) and is skipped without them and under -short.
//
//	go test -run TestLoopback -v
func TestLoopback(t *testing.T) {
	if testing.Short() {
		t.Skip("loopback run skipped under -short")
	}
	core, cli := os.Getenv("EASYTIER_CORE"), os.Getenv("EASYTIER_CLI")
	bin := os.Getenv("NETBENCH_BIN")
	if bin == "" {
		bin = filepath.Join("..", "..", "bin")
	}
	if core == "" {
		core = filepath.Join(bin, "easytier-core")
	}
	if cli == "" {
		cli = filepath.Join(bin, "easytier-cli")
	}
	for _, p := range []string{core, cli} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("%s not found: run build.sh first", p)
		}
	}
	core, _ = filepath.Abs(core)
	cli, _ = filepath.Abs(cli)
	secret := make([]byte, 16)
	rand.Read(secret)
	opts := map[string]any{"network": "nbtest", "secret": hex.EncodeToString(secret)}

	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		t.Logf("load average: %s", strings.TrimSpace(string(b)))
	}
	t.Run("direct", func(t *testing.T) { loopbackRun(t, core, cli, opts, true) })
	t.Run("relayed", func(t *testing.T) { loopbackRun(t, core, cli, opts, false) })
}

func loopbackRun(t *testing.T, core, cli string, opts map[string]any, direct bool) {
	relay := startAdapter(t, "relay", core, cli)
	a := startAdapter(t, "a", core, cli)
	b := startAdapter(t, "b", core, cli)

	rs := relay.must("start", map[string]any{"role": "relay", "listen_ip": "127.0.0.1", "port": 0, "opts": opts})
	t.Logf("relay start: %.0f ms wall, addr %s", relay.last, rs["addr"])
	seeds := []string{strings.Repeat("a1", 32), strings.Repeat("b2", 32)}
	var addrs [2]string
	for i, p := range []*adapter{a, b} {
		r := p.must("start", map[string]any{"role": "peer", "listen_ip": "127.0.0.1", "relay": rs["addr"],
			"direct": direct, "key_seed": seeds[i], "opts": opts})
		addrs[i] = r["addr"].(string)
		t.Logf("%s start: %.0f ms wall (exec to answer %.0f ms), addr %s", p.name, p.last, p.sinceExec, addrs[i])
	}
	if direct != strings.Contains(addrs[1], ";") {
		t.Fatalf("addr %s does not match direct=%v", addrs[1], direct)
	}

	time.Sleep(3 * time.Second)
	for _, p := range []*adapter{relay, a, b} {
		st := p.must("stats", nil)
		t.Logf("idle %s: rss_kb %v (adapter %d kB, easytier-core %d kB), wire %v",
			p.name, st["rss_kb"], vmRSS(strconv.Itoa(p.cmd.Process.Pid)), vmRSS(strconv.Itoa(p.corePID(t))), st["wire"])
	}

	d := a.must("dial", map[string]any{"addr": addrs[1], "timeout_ms": 15000})
	c := d["conn"]
	t.Logf("dial: %.3f ms, path %v", d["ms"], d["path"])
	pa := a.must("path", map[string]any{"conn": c})
	t.Logf("path: %v, rtt_ms %v", pa["path"], pa["rtt_ms"])
	wd, err := a.req("wait_direct", map[string]any{"conn": c, "timeout_ms": 10000})
	if err != nil {
		t.Logf("wait_direct: %v", err)
		if direct {
			t.Errorf("no direct path with direct addresses: %v", err)
		}
	} else {
		t.Logf("wait_direct: %.3f ms", wd["ms"])
	}
	pa = a.must("path", map[string]any{"conn": c})
	t.Logf("path after wait_direct: %v, rtt_ms %v", pa["path"], pa["rtt_ms"])
	if direct && pa["path"] != "direct" {
		t.Errorf("path %v after wait_direct", pa["path"])
	}
	if !direct && pa["path"] != "relay" {
		t.Logf("note: path %v without direct addresses", pa["path"])
	}

	rt := a.must("rtt", map[string]any{"conn": c, "size": 64, "count": 100, "interval_ms": 0})
	var samples []float64
	for _, v := range rt["samples_ms"].([]any) {
		samples = append(samples, v.(float64))
	}
	if len(samples) != 100 {
		t.Fatalf("%d rtt samples", len(samples))
	}
	sort.Float64s(samples)
	t.Logf("rtt 64 B x100: p50 %.3f ms, p90 %.3f ms, max %.3f ms", samples[49], samples[89], samples[99])

	const total = 100 << 20
	sd := a.must("send", map[string]any{"conn": c, "bytes": total, "chunk": 65536})
	if int64(sd["bytes"].(float64)) != total {
		t.Fatalf("receiver counted %v of %d bytes", sd["bytes"], total)
	}
	msec := sd["ms"].(float64)
	t.Logf("send 100 MiB: %.0f ms, %.1f MiB/s (%.0f Mbit/s)", msec, 100/(msec/1000), 100*8*1.048576/(msec/1000))

	h := a.must("hold", map[string]any{"conn": c, "streams": 20})
	if h["open"].(float64) != 20 {
		t.Fatalf("hold opened %v", h["open"])
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		sb := b.must("stats", nil)
		if sb["streams"].(float64) >= 20 || time.Now().After(deadline) {
			t.Logf("receiver with 20 held streams: streams %v, rss_kb %v", sb["streams"], sb["rss_kb"])
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, p := range []*adapter{relay, a, b} {
		st := p.must("stats", nil)
		t.Logf("after the run %s: rss_kb %v, conns %v, streams %v, wire %v", p.name, st["rss_kb"], st["conns"], st["streams"], st["wire"])
	}
	a.must("close", map[string]any{"conn": c})
	if st := a.must("stats", nil); st["conns"].(float64) != 0 || st["streams"].(float64) != 0 {
		t.Errorf("after close: %v", st)
	}

	pids := map[string]int{}
	for _, p := range []*adapter{a, b, relay} {
		pids[p.name] = p.corePID(t)
		p.must("stop", nil)
		if err := p.wait(10 * time.Second); err != nil {
			t.Errorf("%s did not exit after stop: %v", p.name, err)
		}
	}
	for name, pid := range pids {
		if err := syscall.Kill(pid, 0); err == nil {
			t.Errorf("easytier-core of %s (pid %d) still runs after stop", name, pid)
		}
	}
}

// adapter is one bench peer process started by the test.
type adapter struct {
	t         *testing.T
	name      string
	cmd       *exec.Cmd
	in        io.WriteCloser
	exec      time.Time
	mu        sync.Mutex
	next      int
	waiting   map[int]chan map[string]any
	exited    chan struct{}
	last      float64 // wall time of the last request, ms
	sinceExec float64 // exec to the answer of the last request, ms
}

func startAdapter(t *testing.T, name, core, cli string) *adapter {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "--stdio", "--log-level", "info")
	cmd.Env = append(os.Environ(), "PEER_EASYTIER_AS_ADAPTER=1", "EASYTIER_CORE="+core, "EASYTIER_CLI="+cli)
	logf, err := os.Create(filepath.Join(t.TempDir(), name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = logf
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	a := &adapter{t: t, name: name, cmd: cmd, in: in, waiting: map[int]chan map[string]any{}, exited: make(chan struct{})}
	a.exec = time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("%s wrote a line that is not JSON: %q", name, sc.Text())
				continue
			}
			if ev, ok := m["event"]; ok {
				t.Logf("%s event %v: %v", name, ev, m)
				continue
			}
			id := int(m["id"].(float64))
			a.mu.Lock()
			ch := a.waiting[id]
			delete(a.waiting, id)
			a.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
		cmd.Wait()
		logf.Close()
		close(a.exited)
	}()
	t.Cleanup(func() {
		in.Close()
		if a.wait(10*time.Second) != nil {
			cmd.Process.Kill() // this adapter only, by its PID; its child gets SIGTERM from the kernel
			<-a.exited
		}
		b, _ := os.ReadFile(logf.Name())
		if strings.Contains(string(b), "DATA RACE") {
			t.Errorf("%s reported a data race (go test -race)", name)
		}
		if t.Failed() {
			t.Logf("%s standard error:\n%s", name, b)
			return
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, " warn: ") || strings.Contains(line, " error: ") {
				t.Logf("%s logged: %s", name, line)
			}
		}
	})
	return a
}

func (a *adapter) req(op string, args map[string]any) (map[string]any, error) {
	a.mu.Lock()
	a.next++
	id := a.next
	ch := make(chan map[string]any, 1)
	a.waiting[id] = ch
	a.mu.Unlock()
	m := map[string]any{"id": id, "op": op}
	for k, v := range args {
		m[k] = v
	}
	line, _ := json.Marshal(m)
	t0 := time.Now()
	if _, err := a.in.Write(append(line, '\n')); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		a.last = float64(time.Since(t0).Microseconds()) / 1000
		a.sinceExec = float64(time.Since(a.exec).Microseconds()) / 1000
		if r["ok"] != true {
			return r, fmt.Errorf("%s %s: %v", a.name, op, r["error"])
		}
		return r, nil
	case <-a.exited:
		return nil, fmt.Errorf("%s exited during %s", a.name, op)
	case <-time.After(120 * time.Second):
		return nil, fmt.Errorf("%s %s: no answer", a.name, op)
	}
}

func (a *adapter) must(op string, args map[string]any) map[string]any {
	a.t.Helper()
	r, err := a.req(op, args)
	if err != nil {
		a.t.Fatal(err)
	}
	return r
}

func (a *adapter) wait(d time.Duration) error {
	select {
	case <-a.exited:
		return nil
	case <-time.After(d):
		return fmt.Errorf("still running after %v", d)
	}
}

// corePID finds the easytier-core child of this adapter in /proc.
func (a *adapter) corePID(t *testing.T) int {
	t.Helper()
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", a.cmd.Process.Pid))
	for _, f := range tasks {
		b, _ := os.ReadFile(f)
		for _, s := range strings.Fields(string(b)) {
			comm, _ := os.ReadFile("/proc/" + s + "/comm")
			if strings.TrimSpace(string(comm)) == "easytier-core" {
				pid, _ := strconv.Atoi(s)
				return pid
			}
		}
	}
	t.Fatalf("no easytier-core child of %s", a.name)
	return 0
}

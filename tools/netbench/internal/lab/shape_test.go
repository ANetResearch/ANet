package lab

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuf is a buffer the probe goroutine writes while the test reads.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRateBits(t *testing.T) {
	for in, want := range map[string]float64{"100mbit": 100e6, "1gbit": 1e9, "512kbit": 512e3, "2.5Mbit": 2.5e6} {
		if got, err := RateBits(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "100", "100mb", "-1mbit", "0mbit", "fast"} {
		if _, err := RateBits(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestLinkSteps(t *testing.T) {
	s, _ := find("cone-cone")
	s.Rate = "100mbit"
	var lines []string
	for _, st := range linkSteps(s) {
		lines = append(lines, strings.Join(st, " "))
	}
	all := strings.Join(lines, "\n")
	for _, want := range []string{
		"ip netns exec nb-nat1 tc qdisc add dev eth0 root handle 1: netem delay 20ms limit 10000",
		"ip netns exec nb-nat1 tc qdisc add dev eth0 parent 1:1 handle 10: tbf rate 100mbit burst 64kb latency 40ms",
		"ip netns exec nb-inet tc qdisc add dev u3 root tbf rate 100mbit burst 64kb latency 40ms",
		"ip netns exec nb-nat2 tc qdisc add dev eth0 parent 1:1 handle 10: tbf rate 100mbit",
		"ip netns exec nb-inet tc qdisc add dev u4 root tbf",
		"ip netns exec nb-relay tc qdisc add dev eth0 parent 1:1 handle 10: tbf rate 100mbit",
		"ip netns exec nb-inet tc qdisc add dev u0 root tbf",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in\n%s", want, all)
		}
	}
	if len(lines) != 9 {
		t.Errorf("%d steps, want 9 (netem, tbf, bridge tbf for three uplinks)", len(lines))
	}
	// Loss on the peers' uplinks, not on the relay's; no rate, no tbf.
	l, _ := find("loss5")
	steps := linkSteps(l)
	if len(steps) != 3 || !strings.Contains(strings.Join(steps[0], " "), "loss 5%") ||
		strings.Contains(strings.Join(steps[2], " "), "loss") || strings.Contains(strings.Join(steps[2], " "), "tbf") {
		t.Errorf("loss5 steps %v", steps)
	}
	// The ports in nb-inet follow the order the hosts are built in.
	if bridgePort("nb-pub2") != "u2" || bridgePort("nb-lan1") != "" {
		t.Error("bridge ports")
	}
}

func TestSteadyRate(t *testing.T) {
	// 12.5 MB/s (100 Mbit/s) after a slow start, with one late mark.
	var ms []mark
	n := int64(16 << 20)
	for b := int64(1 << 20); b <= n; b += 1 << 20 {
		tm := float64(b) / 12.5e6
		if b < 4<<20 {
			tm *= 3 // slow start
		}
		ms = append(ms, mark{tm, float64(b)})
	}
	ms[12].t += 0.02 // a read the busy host delayed
	if r := steadyRate(ms, n); r < 97 || r > 103 {
		t.Fatalf("steady rate %.1f Mbit/s", r)
	}
	if steadyRate(ms[:2], n) != 0 {
		t.Fatal("a rate from too few marks")
	}
}

func TestRateJudge(t *testing.T) {
	c := RateCheck{Rate: "100mbit", Results: []Probe{{Side: "nb-pub1", Direction: "up", SteadyMbit: 94.8}, {Side: "nb-pub1", Direction: "down", SteadyMbit: 95.1}}}
	c.judge(100e6)
	if !c.Pass || c.Note != "" {
		t.Fatalf("shaped link judged %+v", c)
	}
	c.Results = append(c.Results, Probe{Side: "nb-pub2", Direction: "down", SteadyMbit: 107})
	c.judge(100e6)
	if !c.Pass {
		t.Fatalf("a delayed read failed the check %+v", c)
	}
	c.Results = append(c.Results, Probe{Side: "nb-pub2", Direction: "up", SteadyMbit: 2400})
	c.judge(100e6)
	if c.Pass || !strings.Contains(c.Note, "nb-pub2 up 2400.0") {
		t.Fatalf("unshaped link judged %+v", c)
	}
	c = RateCheck{Rate: "100mbit"}
	c.judge(100e6)
	if c.Pass {
		t.Fatal("a check without probes passed")
	}
}

// TestProbe runs both probe modes over loopback: the receiving end reports
// the bytes and a rate.
func TestProbe(t *testing.T) {
	for _, mode := range []string{"recv", "send"} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		var lout, cout syncBuf
		done := make(chan error, 1)
		go func() { done <- ProbeListen(addr, mode, 4<<20, 10*time.Second, &lout) }()
		for i := 0; i < 100 && !strings.Contains(lout.String(), "listening"); i++ {
			time.Sleep(10 * time.Millisecond)
		}
		cmode := map[string]string{"recv": "send", "send": "recv"}[mode]
		if err := ProbeConnect(addr, cmode, 4<<20, 10*time.Second, &cout); err != nil {
			t.Fatal(mode, err)
		}
		if err := <-done; err != nil {
			t.Fatal(mode, err)
		}
		report := cout.String()
		if mode == "recv" {
			report = strings.TrimPrefix(lout.String(), "listening\n")
		}
		var p Probe
		if err := json.Unmarshal([]byte(strings.TrimSpace(report)), &p); err != nil || p.Bytes != 4<<20 || p.Mbit <= 0 || p.SteadyMbit <= 0 {
			t.Fatalf("%s: report %q %+v %v", mode, report, p, err)
		}
	}
}

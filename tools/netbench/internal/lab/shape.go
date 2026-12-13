package lab

// Rate shaping of the lab's links and its self-check (connectivity v2, 8.4,
// rev 5: the direct path is shaped to 100 Mbit/s per uplink and direction,
// beside the 20 ms delay, so that throughput does not depend on the host).
//
// Each uplink a topology uses (sides A and B, and the relay host) gets, on
// the egress of its eth0, netem (delay and loss) as the root qdisc and a
// token bucket filter (tbf) as netem's child: a packet waits out its delay
// and then leaves at the rate. Traffic toward the uplink is shaped on the
// egress of the bridge port in nb-inet that faces it, with a tbf of the
// same rate (no second delay), so both directions of every uplink carry at
// most the rate. The tbf queue holds what the link carries in 40 ms plus
// the burst, about the send buffer of a home router, so a sender that
// outruns the rate sees drops rather than a growing delay.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// tbfBurst and tbfLatency are the token bucket's burst (at least one
// rate/HZ worth of bytes at 100 Mbit/s and HZ 250) and queue bound.
const (
	tbfBurst   = "64kb"
	tbfLatency = "40ms"
)

var rateRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)(kbit|mbit|gbit)$`)

// RateBits parses a tc rate such as "100mbit" into bits per second.
func RateBits(r string) (float64, error) {
	m := rateRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(r)))
	if m == nil {
		return 0, fmt.Errorf("rate %q: want a number with kbit, mbit or gbit, for example 100mbit", r)
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	switch m[2] {
	case "kbit":
		v *= 1e3
	case "mbit":
		v *= 1e6
	case "gbit":
		v *= 1e9
	}
	if v <= 0 {
		return 0, fmt.Errorf("rate %q must be positive", r)
	}
	return v, nil
}

// inetHosts are the hosts on the simulated Internet, in the order of their
// bridge ports u0..u4 in nb-inet.
var inetHosts = []string{"nb-relay", "nb-pub1", "nb-pub2", "nb-nat1", "nb-nat2"}

// bridgePort is the interface in nb-inet that faces an uplink host.
func bridgePort(up string) string {
	for i, h := range inetHosts {
		if h == up {
			return fmt.Sprintf("u%d", i)
		}
	}
	return ""
}

// usedUplinks are the uplink hosts of a topology's sides and of the relay.
func usedUplinks(s Spec) []string {
	var out []string
	seen := map[string]bool{}
	for _, side := range []string{s.A, s.B, "nb-relay"} {
		up := uplink(side)
		if !seen[up] {
			seen[up] = true
			out = append(out, up)
		}
	}
	return out
}

// linkSteps are the qdisc commands of the uplinks: netem with the delay
// and loss and, with a rate, a tbf child on the uplink's egress and a tbf
// on the bridge port toward it.
func linkSteps(s Spec) [][]string {
	if s.Delay == "" && s.Loss == "" && s.Rate == "" {
		return nil
	}
	var steps [][]string
	for _, up := range usedUplinks(s) {
		lossy := s.Loss != "" && up != "nb-relay"
		if s.Delay != "" || lossy {
			args := ns(up, "tc", "qdisc", "add", "dev", "eth0", "root", "handle", "1:", "netem")
			if s.Delay != "" {
				args = append(args, "delay", s.Delay)
			}
			if lossy {
				args = append(args, "loss", s.Loss)
			}
			steps = append(steps, append(args, "limit", "10000"))
			if s.Rate != "" {
				steps = append(steps, ns(up, "tc", "qdisc", "add", "dev", "eth0", "parent", "1:1", "handle", "10:",
					"tbf", "rate", s.Rate, "burst", tbfBurst, "latency", tbfLatency))
			}
		} else if s.Rate != "" {
			steps = append(steps, ns(up, "tc", "qdisc", "add", "dev", "eth0", "root", "handle", "1:",
				"tbf", "rate", s.Rate, "burst", tbfBurst, "latency", tbfLatency))
		}
		if s.Rate != "" {
			steps = append(steps, []string{"ip", "netns", "exec", "nb-inet", "tc", "qdisc", "add", "dev", bridgePort(up), "root",
				"tbf", "rate", s.Rate, "burst", tbfBurst, "latency", tbfLatency})
		}
	}
	return steps
}

// RateCheck is what the self-check measured: for each side, the steady
// rate of one TCP transfer up to the relay host and one down from it.
type RateCheck struct {
	Rate    string    `json:"rate"`
	At      time.Time `json:"at"`
	Bytes   int64     `json:"bytes"`
	Results []Probe   `json:"results"`
	Pass    bool      `json:"pass"`
	Note    string    `json:"note,omitempty"`
}

// Probe is one transfer of the self-check.
type Probe struct {
	Side       string  `json:"side"`
	Direction  string  `json:"direction"` // up (side to relay) or down
	Bytes      int64   `json:"bytes"`
	MS         float64 `json:"ms"`
	Mbit       float64 `json:"mbit_s"`        // whole transfer
	SteadyMbit float64 `json:"steady_mbit_s"` // second half, after slow start
}

// Rate check bounds: the steady TCP goodput of one transfer must lie in
// this share of the configured rate. TCP and IP headers and the Ethernet
// header that tbf counts leave at most about 0.956 of the rate as payload
// at an MTU of 1500; an unshaped link gives many times the rate.
const (
	checkLow  = 0.85
	checkHigh = 1.10 // a busy host delays the receiver's reads a little; an unshaped link is far above
)

// judge sets c.Pass and c.Note from the probes.
func (c *RateCheck) judge(rate float64) {
	c.Pass = len(c.Results) > 0
	var bad []string
	for _, p := range c.Results {
		share := p.SteadyMbit * 1e6 / rate
		if share < checkLow || share > checkHigh {
			c.Pass = false
			bad = append(bad, fmt.Sprintf("%s %s %.1f Mbit/s", p.Side, p.Direction, p.SteadyMbit))
		}
	}
	if !c.Pass {
		c.Note = fmt.Sprintf("steady rate outside %.0f-%.0f %% of %s: %s", checkLow*100, checkHigh*100, c.Rate, strings.Join(bad, "; "))
	}
}

// CheckRate measures the shaped rate of the lab that is up: for each side,
// a TCP transfer of n bytes up to the relay host and one down from it (the
// side always connects, so the check works behind the NATs). The probe
// processes run as the invoking user through `sudo -n ip netns exec`, end
// on their own and, if they do not, are stopped by their recorded PIDs.
func (t Topology) CheckRate(n int64, log io.Writer) (RateCheck, error) {
	c := RateCheck{Rate: t.Rate, At: time.Now().UTC(), Bytes: n}
	if t.Rate == "" {
		return c, errors.New("the lab that is up has no rate (netbench lab up <topology> -rate 100mbit)")
	}
	rate, err := RateBits(t.Rate)
	if err != nil {
		return c, err
	}
	self, err := os.Executable()
	if err != nil {
		return c, err
	}
	port := 47000
	for _, side := range []string{t.A, t.B} {
		for _, dir := range []string{"up", "down"} {
			port++
			p, err := probeOnce(self, side, dir, ips["nb-relay"]+":"+strconv.Itoa(port), n)
			if err != nil {
				return c, fmt.Errorf("rate check %s %s: %w", side, dir, err)
			}
			fmt.Fprintf(log, "rate check: %s %-4s %6.1f Mbit/s steady, %6.1f Mbit/s overall\n", side, dir, p.SteadyMbit, p.Mbit)
			c.Results = append(c.Results, p)
		}
	}
	c.judge(rate)
	return c, nil
}

// inNS returns the command that runs this program in a namespace as the
// invoking user.
func inNS(self, nsName string, args ...string) *exec.Cmd {
	user := os.Getenv("USER")
	cmd := exec.Command("sudo", append([]string{"-n", "ip", "netns", "exec", nsName, "sudo", "-n", "-u", user, "--", self}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// probeOnce runs one transfer between side and the relay host. dir "up":
// the side sends; "down": the relay host sends. The receiving end reports.
func probeOnce(self, side, dir, addr string, n int64) (Probe, error) {
	mode := "recv"
	if dir == "down" {
		mode = "send"
	}
	listen := inNS(self, "nb-relay", "lab", "probe-listen", addr, mode, strconv.FormatInt(n, 10), "30")
	lout, err := listen.StdoutPipe()
	if err != nil {
		return Probe{}, err
	}
	if err := listen.Start(); err != nil {
		return Probe{}, err
	}
	stop := func(c *exec.Cmd) {
		if c.ProcessState == nil && c.Process != nil {
			// The recorded PID of the sudo that runs the probe; sudo passes
			// the signal on to it.
			_ = exec.Command("sudo", "-n", "kill", "-TERM", strconv.Itoa(c.Process.Pid)).Run()
		}
	}
	lines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(lout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	select {
	case l := <-lines:
		if l != "listening" {
			stop(listen)
			_ = listen.Wait()
			return Probe{}, fmt.Errorf("listener: %q", l)
		}
	case <-time.After(15 * time.Second):
		stop(listen)
		_ = listen.Wait()
		return Probe{}, errors.New("listener did not start")
	}
	cmode := "send"
	if mode == "send" {
		cmode = "recv"
	}
	conn := inNS(self, side, "lab", "probe-connect", addr, cmode, strconv.FormatInt(n, 10), "30")
	var cbuf strings.Builder
	conn.Stdout = &cbuf
	if err := conn.Start(); err != nil {
		stop(listen)
		_ = listen.Wait()
		return Probe{}, err
	}
	done := make(chan error, 1)
	go func() { done <- conn.Wait() }()
	var cerr error
	select {
	case cerr = <-done:
	case <-time.After(60 * time.Second):
		stop(conn)
		cerr = <-done
		if cerr == nil {
			cerr = errors.New("timeout")
		}
	}
	var report string
	for l := range lines {
		report = l
	}
	lerr := listen.Wait()
	if cerr != nil {
		return Probe{}, fmt.Errorf("connector: %v", cerr)
	}
	if lerr != nil {
		return Probe{}, fmt.Errorf("listener: %v", lerr)
	}
	if mode == "send" {
		report = strings.TrimSpace(cbuf.String())
	}
	var p Probe
	if err := json.Unmarshal([]byte(report), &p); err != nil {
		return Probe{}, fmt.Errorf("report %q: %v", report, err)
	}
	p.Side, p.Direction = side, dir
	return p, nil
}

// mark is one point of a transfer: bytes received by a time (seconds
// after the first byte).
type mark struct{ t, bytes float64 }

// steadyRate fits bytes over time by least squares on the marks from 40 %
// of the bytes on (after slow start) and returns the slope in Mbit/s; a
// fit over many points is not thrown off by one late read.
func steadyRate(ms []mark, n int64) float64 {
	var sx, sy, sxx, sxy, k float64
	for _, m := range ms {
		if m.bytes < 0.4*float64(n) {
			continue
		}
		sx += m.t
		sy += m.bytes
		sxx += m.t * m.t
		sxy += m.t * m.bytes
		k++
	}
	if k < 3 {
		return 0
	}
	den := k*sxx - sx*sx
	if den <= 0 {
		return 0
	}
	return (k*sxy - sx*sy) / den * 8 / 1e6
}

// probeReport is what the receiving end of a probe prints.
func probeReport(n int64, start, end time.Time, marks []mark) Probe {
	p := Probe{Bytes: n, MS: float64(end.Sub(start).Microseconds()) / 1000}
	if d := end.Sub(start).Seconds(); d > 0 {
		p.Mbit = float64(n) * 8 / d / 1e6
	}
	p.SteadyMbit = steadyRate(marks, n)
	return p
}

// probeRecv reads n bytes from c and reports the transfer: from the first
// byte, with a mark at every 2 % of the bytes.
func probeRecv(c net.Conn, n int64) (Probe, error) {
	buf := make([]byte, 64<<10)
	var got int64
	var start time.Time
	var marks []mark
	step := max(n/50, 1)
	next := step
	for got < n {
		k, err := c.Read(buf)
		if k > 0 {
			now := time.Now()
			if start.IsZero() {
				start = now
			}
			got += int64(k)
			for got >= next && next <= n {
				marks = append(marks, mark{now.Sub(start).Seconds(), float64(got)})
				next += step
			}
		}
		if err != nil {
			if got >= n {
				break
			}
			return Probe{}, fmt.Errorf("after %d of %d bytes: %w", got, n, err)
		}
	}
	end := time.Now()
	_, _ = c.Write([]byte{1}) // done: the sender may close
	return probeReport(n, start, end, marks), nil
}

func probeSend(c net.Conn, n int64) error {
	buf := make([]byte, 256<<10)
	for i := range buf {
		buf[i] = byte(i*131 + 7)
	}
	for left := n; left > 0; {
		k := int64(len(buf))
		if left < k {
			k = left
		}
		if _, err := c.Write(buf[:k]); err != nil {
			return err
		}
		left -= k
	}
	ack := make([]byte, 1)
	_, err := io.ReadFull(c, ack)
	return err
}

// ProbeListen serves one probe connection on addr: mode "recv" reads n
// bytes and prints the report, "send" writes n bytes. It prints
// "listening" once it accepts connections, and gives up after timeout.
func ProbeListen(addr, mode string, n int64, timeout time.Duration, out io.Writer) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer l.Close()
	fmt.Fprintln(out, "listening")
	if f, ok := out.(*os.File); ok {
		_ = f.Sync()
	}
	_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(timeout))
	c, err := l.Accept()
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	return probeServe(c, mode, n, out)
}

// ProbeConnect makes the probe connection to addr; mode as in ProbeListen.
func ProbeConnect(addr, mode string, n int64, timeout time.Duration, out io.Writer) error {
	c, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	return probeServe(c, mode, n, out)
}

func probeServe(c net.Conn, mode string, n int64, out io.Writer) error {
	switch mode {
	case "send":
		return probeSend(c, n)
	case "recv":
		p, err := probeRecv(c, n)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(p)
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	return fmt.Errorf("probe mode %q (send or recv)", mode)
}

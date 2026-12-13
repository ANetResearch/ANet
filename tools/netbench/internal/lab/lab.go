// Package lab builds a small Internet out of Linux network namespaces, so
// that stacks can be measured across NATs and lossy links on one machine.
//
//	            nb-relay 11.0.0.10
//	                  |
//	nb-pub1 11.0.0.21 -+- nb-inet (bridge inet0, 11.0.0.0/24) -+- nb-pub2 11.0.0.22
//	                  |                                      |
//	      nb-nat1 11.0.0.31                       nb-nat2 11.0.0.32
//	      192.168.1.1                             192.168.2.1
//	          |                                       |
//	      nb-lan1 192.168.1.2                     nb-lan2 192.168.2.2
//
// The NAT routers translate with the kernel's MASQUERADE: plain, it keeps a
// mapping per internal address and port and admits only replies from the
// endpoint that was contacted (a port-restricted cone); with --random-fully
// every new destination gets a new external port (a symmetric NAT). Like a
// home router, each NAT router's firewall drops unsolicited inbound packets
// (see Up for why this matters to hole punching). netem
// adds delay and loss on the routers' or public peers' uplinks.
//
// The dual-stack topologies (dual-cone, dual-sym, dual-broken) add IPv6:
// global addresses from 3fff::/20 on every host (the documentation prefix of
// RFC 9637: inside 2000::/3, never routed, and not among the prefixes the
// peer address rules of connectivity v2, section 4.1.5, refuse), a /64 per
// home network routed through its router, and on each router a stateful
// IPv6 firewall that admits only replies from the Internet, as home routers
// do (RFC 6092). dual-broken keeps the addresses but drops IPv6 leaving the
// home networks, as on hosts whose IPv6 egress does not work.
//
//	Internet 3fff:0:0:1::/64   relay ::10, pub1 ::21, pub2 ::22, nat1 ::31, nat2 ::32
//	home 1   3fff:0:1:1::/64   router ::1, lan1 ::2
//	home 2   3fff:0:2:1::/64   router ::1, lan2 ::2
//
// Every command runs through `sudo -n`. Only namespaces named nb-* are
// created, and only those are removed; the host's own interfaces, routes
// and firewall are not touched.
package lab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Spec describes one topology.
type Spec struct {
	STUNPID int `json:"stun_pid,omitempty"` // the sudo process running the lab's STUN responder

	Name  string
	Desc  string
	A, B  string // namespaces of side A (peer 0, centre) and side B (other peers)
	NAT1  string // "", "cone" or "symmetric" for nb-nat1
	NAT2  string
	Delay string // netem delay on each uplink, e.g. "20ms"
	Loss  string // netem loss on each uplink, e.g. "5%"
	V6    string // "" (IPv4 only), "firewall" (IPv6, replies only from the Internet) or "broken" (IPv6 egress dropped)

	// Rate is the shaped rate of every uplink in each direction (tc, for
	// example "100mbit"), set by `lab up -rate`; "" leaves the links
	// unshaped. RateCheck is what the self-check measured after shaping.
	Rate      string     `json:",omitempty"`
	RateCheck *RateCheck `json:",omitempty"`
}

var specs = []Spec{
	{Name: "flat", Desc: "two public peers, 20 ms per uplink", A: "nb-pub1", B: "nb-pub2", Delay: "20ms"},
	{Name: "loss1", Desc: "two public peers, 20 ms and 1 % loss per uplink", A: "nb-pub1", B: "nb-pub2", Delay: "20ms", Loss: "1%"},
	{Name: "loss5", Desc: "two public peers, 20 ms and 5 % loss per uplink", A: "nb-pub1", B: "nb-pub2", Delay: "20ms", Loss: "5%"},
	{Name: "loss20", Desc: "two public peers, 20 ms and 20 % loss per uplink", A: "nb-pub1", B: "nb-pub2", Delay: "20ms", Loss: "20%"},
	{Name: "cone-cone", Desc: "both peers behind port-restricted cone NATs", A: "nb-lan1", B: "nb-lan2", NAT1: "cone", NAT2: "cone", Delay: "20ms"},
	{Name: "cone-sym", Desc: "one cone NAT, one symmetric NAT", A: "nb-lan1", B: "nb-lan2", NAT1: "cone", NAT2: "symmetric", Delay: "20ms"},
	{Name: "sym-sym", Desc: "both peers behind symmetric NATs", A: "nb-lan1", B: "nb-lan2", NAT1: "symmetric", NAT2: "symmetric", Delay: "20ms"},
	{Name: "pub-sym", Desc: "a public peer and a peer behind a symmetric NAT", A: "nb-pub1", B: "nb-lan2", NAT2: "symmetric", Delay: "20ms"},
	{Name: "dual-cone", Desc: "dual stack: IPv4 behind cone NATs, global IPv6 behind stateful firewalls", A: "nb-lan1", B: "nb-lan2", NAT1: "cone", NAT2: "cone", Delay: "20ms", V6: "firewall"},
	{Name: "dual-sym", Desc: "dual stack: IPv4 behind symmetric NATs, global IPv6 behind stateful firewalls", A: "nb-lan1", B: "nb-lan2", NAT1: "symmetric", NAT2: "symmetric", Delay: "20ms", V6: "firewall"},
	{Name: "dual-broken", Desc: "IPv4 behind symmetric NATs, IPv6 addresses whose egress is dropped", A: "nb-lan1", B: "nb-lan2", NAT1: "symmetric", NAT2: "symmetric", Delay: "20ms", V6: "broken"},
}

// Names lists the topologies.
func Names() []string {
	var out []string
	for _, s := range specs {
		out = append(out, fmt.Sprintf("%-10s %s", s.Name, s.Desc))
	}
	return out
}

var ips = map[string]string{
	"nb-relay": "11.0.0.10", "nb-pub1": "11.0.0.21", "nb-pub2": "11.0.0.22",
	"nb-nat1": "11.0.0.31", "nb-nat2": "11.0.0.32", "nb-lan1": "192.168.1.2", "nb-lan2": "192.168.2.2",
}

// ip6s are the IPv6 addresses of the dual-stack topologies; the routers'
// home-side addresses are in lan6.
var ip6s = map[string]string{
	"nb-relay": "3fff:0:0:1::10", "nb-pub1": "3fff:0:0:1::21", "nb-pub2": "3fff:0:0:1::22",
	"nb-nat1": "3fff:0:0:1::31", "nb-nat2": "3fff:0:0:1::32", "nb-lan1": "3fff:0:1:1::2", "nb-lan2": "3fff:0:2:1::2",
}

var lan6 = map[string]struct{ gw, net48 string }{
	"nb-nat1": {"3fff:0:1:1::1", "3fff:0:1::/48"},
	"nb-nat2": {"3fff:0:2:1::1", "3fff:0:2::/48"},
}

// Topology is a lab that is up.
type Topology struct{ Spec }

// Place puts the relay in nb-relay, peer 0 and the centre on side A and
// every other process on side B.
func (t Topology) Place(role string, n int) (string, string) {
	switch {
	case role == "relay":
		return "nb-relay", ips["nb-relay"]
	case role == "center" || role == "hop" || (role == "peer" && n%2 == 0):
		return t.A, ips[t.A]
	}
	return t.B, ips[t.B]
}

// IP6 is the IPv6 address of the side a role is placed on, or "" when the
// topology has no IPv6.
func (t Topology) IP6(role string, n int) string {
	if t.V6 == "" {
		return ""
	}
	ns, _ := t.Place(role, n)
	return ip6s[ns]
}

// uplink is the namespace whose eth0 connects a side to the Internet: the
// host itself, or the router of its home network.
func uplink(side string) string {
	if strings.HasPrefix(side, "nb-lan") {
		return "nb-nat" + strings.TrimPrefix(side, "nb-lan")
	}
	return side
}

// Flap cuts the network of the side a role runs on for d and then restores
// it, as a lost Wi-Fi or mobile connection does: every packet in and out of
// the host's eth0 is dropped (its loopback interface keeps working, so the
// processes on it can still be driven). Addresses and routes stay.
func (t Topology) Flap(role string, n int, d time.Duration) error {
	ns, _ := t.Place(role, n)
	rules := flapRules(ns, t.V6 != "")
	for _, r := range rules {
		if err := sudo(io.Discard, fwArgs(r, "-I")...); err != nil {
			return err
		}
	}
	time.Sleep(d)
	var errs []error
	for _, r := range rules {
		errs = append(errs, sudo(io.Discard, fwArgs(r, "-D")...))
	}
	return errors.Join(errs...)
}

// rule is one firewall rule without its verb (-I or -D); fwArgs puts the
// verb in place.
type rule struct{ cmd []string }

func fw(ns, tool, chain string, match ...string) rule {
	return rule{cmd: append([]string{"ip", "netns", "exec", ns, tool, chain}, match...)}
}

// fwArgs turns a rule and a verb into the argument list: tool, verb, chain,
// match, as iptables wants.
func fwArgs(r rule, verb string) []string {
	c := r.cmd
	// c = ip netns exec ns tool chain match...
	out := append([]string{}, c[:5]...)
	out = append(out, verb, c[5])
	return append(out, c[6:]...)
}

func flapRules(ns string, v6 bool) []rule {
	tools := []string{"iptables"}
	if v6 {
		tools = append(tools, "ip6tables")
	}
	var rs []rule
	for _, tool := range tools {
		rs = append(rs,
			fw(ns, tool, "OUTPUT", "-o", "eth0", "-m", "comment", "--comment", "netbench-flap", "-j", "DROP"),
			fw(ns, tool, "INPUT", "-i", "eth0", "-m", "comment", "--comment", "netbench-flap", "-j", "DROP"))
	}
	return rs
}

// Blackhole drops (on) or passes again (off) every packet between the two
// peer sides, in the uplink of side A, in both directions and for both
// address families; packets to and from the relay host pass.
func (t Topology) Blackhole(on bool) error {
	verb := "-D"
	if on {
		verb = "-I"
	}
	var errs []error
	for _, r := range blackholeRules(t.Spec) {
		errs = append(errs, sudo(io.Discard, fwArgs(r, verb)...))
	}
	return errors.Join(errs...)
}

func blackholeRules(s Spec) []rule {
	up := uplink(s.A)
	other := uplink(s.B)
	type fam struct{ tool, addr string }
	fams := []fam{{"iptables", ips[other]}}
	if s.V6 != "" {
		// Side B's own address or, behind a router, its whole home network,
		// and the router's Internet address.
		b := ip6s[s.B]
		if l, ok := lan6[other]; ok {
			b = l.net48
		}
		fams = append(fams, fam{"ip6tables", b})
		if other != s.B {
			fams = append(fams, fam{"ip6tables", ip6s[other]})
		}
	}
	var rs []rule
	for _, f := range fams {
		c := []string{"-m", "comment", "--comment", "netbench-blackhole", "-j", "DROP"}
		rs = append(rs,
			fw(up, f.tool, "OUTPUT", append([]string{"-d", f.addr}, c...)...),
			fw(up, f.tool, "INPUT", append([]string{"-s", f.addr}, c...)...),
			fw(up, f.tool, "FORWARD", append([]string{"-d", f.addr}, c...)...),
			fw(up, f.tool, "FORWARD", append([]string{"-s", f.addr}, c...)...))
	}
	return rs
}

// Counters returns the bytes sent and received on the uplink of the side a
// role is placed on.
func (t Topology) Counters(role string, n int) (tx, rx float64, err error) {
	ns, _ := t.Place(role, n)
	out, err := sudoOut("ip", "-n", ns, "-s", "-j", "link", "show", "dev", "eth0")
	if err != nil {
		return 0, 0, err
	}
	var links []struct {
		Stats struct {
			RX struct{ Bytes float64 } `json:"rx"`
			TX struct{ Bytes float64 } `json:"tx"`
		} `json:"stats64"`
	}
	if err := json.Unmarshal(out, &links); err != nil || len(links) == 0 {
		return 0, 0, fmt.Errorf("counters of %s: %v", ns, err)
	}
	return links[0].Stats.TX.Bytes, links[0].Stats.RX.Bytes, nil
}

func stateFile() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "netbench", "lab.json")
}

// Load returns the topology that is up, which must be name.
func Load(name string) (Topology, error) {
	b, err := os.ReadFile(stateFile())
	if err != nil {
		return Topology{}, fmt.Errorf("no lab is up (netbench lab up %s)", name)
	}
	var s Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return Topology{}, err
	}
	if s.Name != name {
		return Topology{}, fmt.Errorf("the lab that is up is %q, not %q", s.Name, name)
	}
	return Topology{s}, nil
}

// Current returns the topology that is up, whatever its name.
func Current() (Topology, error) {
	b, err := os.ReadFile(stateFile())
	if err != nil {
		return Topology{}, fmt.Errorf("no lab is up")
	}
	var s Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return Topology{}, err
	}
	return Topology{s}, nil
}

func find(name string) (Spec, error) {
	for _, s := range specs {
		if s.Name == name {
			return s, nil
		}
	}
	return Spec{}, fmt.Errorf("unknown topology %q (netbench lab topologies)", name)
}

func sudo(log io.Writer, args ...string) error {
	cmd := exec.Command("sudo", append([]string{"-n"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func sudoOut(args ...string) ([]byte, error) {
	return exec.Command("sudo", append([]string{"-n"}, args...)...).Output()
}

func ns(n string, args ...string) []string {
	return append([]string{"ip", "netns", "exec", n}, args...)
}

// buildSteps lists the commands that build a topology, in order.
func buildSteps(s Spec) [][]string {
	steps := [][]string{
		{"ip", "netns", "add", "nb-inet"},
		{"ip", "-n", "nb-inet", "link", "set", "lo", "up"},
		{"ip", "-n", "nb-inet", "link", "add", "inet0", "type", "bridge"},
		{"ip", "-n", "nb-inet", "link", "set", "inet0", "up"},
	}
	// Hosts on the simulated Internet.
	for i, h := range []string{"nb-relay", "nb-pub1", "nb-pub2", "nb-nat1", "nb-nat2"} {
		v := fmt.Sprintf("u%d", i)
		steps = append(steps,
			[]string{"ip", "netns", "add", h},
			[]string{"ip", "-n", h, "link", "set", "lo", "up"},
			[]string{"ip", "-n", "nb-inet", "link", "add", v, "type", "veth", "peer", "name", "eth0", "netns", h},
			[]string{"ip", "-n", "nb-inet", "link", "set", v, "master", "inet0", "up"},
			[]string{"ip", "-n", h, "addr", "add", ips[h] + "/24", "dev", "eth0"},
			[]string{"ip", "-n", h, "link", "set", "eth0", "up"},
		)
	}
	// Home networks behind the two routers.
	for i, pair := range [][2]string{{"nb-nat1", "nb-lan1"}, {"nb-nat2", "nb-lan2"}} {
		r, l := pair[0], pair[1]
		gw := fmt.Sprintf("192.168.%d.1", i+1)
		steps = append(steps,
			[]string{"ip", "netns", "add", l},
			[]string{"ip", "-n", l, "link", "set", "lo", "up"},
			[]string{"ip", "-n", r, "link", "add", "lan0", "type", "veth", "peer", "name", "eth0", "netns", l},
			[]string{"ip", "-n", r, "addr", "add", gw + "/24", "dev", "lan0"},
			[]string{"ip", "-n", r, "link", "set", "lan0", "up"},
			[]string{"ip", "-n", l, "addr", "add", ips[l] + "/24", "dev", "eth0"},
			[]string{"ip", "-n", l, "link", "set", "eth0", "up"},
			[]string{"ip", "-n", l, "route", "add", "default", "via", gw},
			ns(r, "sysctl", "-q", "-w", "net.ipv4.ip_forward=1"),
		)
	}
	for _, rn := range []struct{ router, kind string }{{"nb-nat1", s.NAT1}, {"nb-nat2", s.NAT2}} {
		rule := ns(rn.router, "iptables", "-t", "nat", "-A", "POSTROUTING", "-o", "eth0", "-j", "MASQUERADE")
		if rn.kind == "symmetric" {
			rule = append(rule, "--random-fully")
		}
		if rn.kind != "" {
			// The router's own firewall drops unsolicited packets from
			// the Internet, as a home router does. The drop comes before
			// the kernel confirms the connection-tracking entry, so a
			// peer's early hole-punching packet leaves no entry behind;
			// without this rule such an entry takes the external port
			// the router's own client is about to use, and the client's
			// reply leaves from another port.
			steps = append(steps, rule,
				ns(rn.router, "iptables", "-A", "INPUT", "-i", "eth0", "-m", "conntrack", "--ctstate", "NEW,INVALID", "-j", "DROP"))
		}
	}
	// Delay, loss and rate on the uplinks the topology uses (shape.go).
	steps = append(steps, linkSteps(s)...)
	if s.V6 != "" {
		steps = append(steps, v6Steps(s)...)
	}
	return steps
}

// v6Steps adds IPv6 to a dual-stack topology: addresses (without duplicate
// address detection, so they are usable at once), routes to the home
// networks through their routers, forwarding and the routers' stateful
// firewalls.
func v6Steps(s Spec) [][]string {
	var steps [][]string
	for _, h := range []string{"nb-relay", "nb-pub1", "nb-pub2", "nb-nat1", "nb-nat2"} {
		steps = append(steps, []string{"ip", "-n", h, "-6", "addr", "add", ip6s[h] + "/64", "dev", "eth0", "nodad"})
		for _, r := range []string{"nb-nat1", "nb-nat2"} {
			if r != h {
				steps = append(steps, []string{"ip", "-n", h, "-6", "route", "add", lan6[r].net48, "via", ip6s[r]})
			}
		}
	}
	for _, pair := range [][2]string{{"nb-nat1", "nb-lan1"}, {"nb-nat2", "nb-lan2"}} {
		r, l := pair[0], pair[1]
		steps = append(steps,
			[]string{"ip", "-n", r, "-6", "addr", "add", lan6[r].gw + "/64", "dev", "lan0", "nodad"},
			[]string{"ip", "-n", l, "-6", "addr", "add", ip6s[l] + "/64", "dev", "eth0", "nodad"},
			[]string{"ip", "-n", l, "-6", "route", "add", "default", "via", lan6[r].gw},
			ns(r, "sysctl", "-q", "-w", "net.ipv6.conf.all.forwarding=1"),
			// The home router admits from the Internet only replies and
			// the ICMPv6 errors path MTU discovery needs (RFC 6092).
			ns(r, "ip6tables", "-A", "FORWARD", "-i", "eth0", "-o", "lan0", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"),
			ns(r, "ip6tables", "-A", "FORWARD", "-i", "eth0", "-o", "lan0", "-p", "ipv6-icmp", "--icmpv6-type", "packet-too-big", "-j", "ACCEPT"),
			ns(r, "ip6tables", "-A", "FORWARD", "-i", "eth0", "-o", "lan0", "-j", "DROP"),
		)
		if s.V6 == "broken" {
			steps = append(steps, ns(r, "ip6tables", "-I", "FORWARD", "-i", "lan0", "-o", "eth0", "-j", "DROP"))
		}
	}
	return steps
}

// Up builds the lab for one topology (after removing any previous lab).
func Up(name string, log io.Writer) error { return UpWith(name, "", 0, log) }

// UpWith builds a topology with every uplink shaped to rate in each
// direction ("" for none). With a rate, it then measures the shaped rate
// (CheckRate, checkBytes per transfer; 0 for 16 MiB) and removes the lab
// again when the measurement is outside the bounds, since results on such
// links could not be compared.
func UpWith(name, rate string, checkBytes int64, log io.Writer) error {
	s, err := find(name)
	if err != nil {
		return err
	}
	if rate != "" {
		if _, err := RateBits(rate); err != nil {
			return err
		}
		s.Rate = strings.ToLower(rate)
		s.Desc += ", " + s.Rate + " per uplink and direction"
	}
	if err := Down(log); err != nil {
		return err
	}
	steps := buildSteps(s)
	for _, st := range steps {
		if err := sudo(log, st...); err != nil {
			_ = Down(io.Discard)
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(stateFile()), 0o755); err != nil {
		return err
	}
	// A STUN responder on the relay host (11.0.0.10:3478), for stacks that
	// learn their mapped address from STUN.
	self, err := os.Executable()
	if err != nil {
		_ = Down(io.Discard)
		return err
	}
	user := os.Getenv("USER")
	stun := exec.Command("sudo", "-n", "ip", "netns", "exec", "nb-relay", "sudo", "-n", "-u", user, "--", self, "lab", "stun", ips["nb-relay"]+":3478")
	stun.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := stun.Start(); err != nil {
		_ = Down(io.Discard)
		return fmt.Errorf("stun responder: %w", err)
	}
	s.STUNPID = stun.Process.Pid
	go func() { _ = stun.Wait() }()
	b, _ := json.Marshal(s)
	if err := os.WriteFile(stateFile(), b, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(log, "lab %s is up: %s\n", s.Name, s.Desc)
	if s.Rate == "" {
		return nil
	}
	if checkBytes <= 0 {
		checkBytes = 16 << 20
	}
	c, err := Topology{s}.CheckRate(checkBytes, log)
	if err == nil && !c.Pass {
		err = errors.New(c.Note)
	}
	if err != nil {
		_ = Down(log)
		return fmt.Errorf("lab %s: the shaped rate does not hold: %w", s.Name, err)
	}
	return SaveCheck(c)
}

// SaveCheck records a rate check in the state of the lab that is up.
func SaveCheck(c RateCheck) error {
	t, err := Current()
	if err != nil {
		return err
	}
	t.RateCheck = &c
	b, _ := json.Marshal(t.Spec)
	return os.WriteFile(stateFile(), b, 0o644)
}

// Down stops the lab's STUN responder (by its recorded PID) and removes
// every nb-* namespace (and with it every interface, rule and qdisc the lab
// made).
func Down(log io.Writer) error {
	if b, err := os.ReadFile(stateFile()); err == nil {
		var s Spec
		if json.Unmarshal(b, &s) == nil && s.STUNPID > 0 {
			_ = exec.Command("sudo", "-n", "kill", "-TERM", strconv.Itoa(s.STUNPID)).Run()
		}
	}
	out, err := exec.Command("ip", "netns", "list").Output()
	if err != nil {
		return err
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && strings.HasPrefix(f[0], "nb-") {
			names = append(names, f[0])
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if err := sudo(log, "ip", "netns", "del", n); err != nil {
			return err
		}
	}
	_ = os.Remove(stateFile())
	if len(names) > 0 {
		fmt.Fprintf(log, "lab removed: %s\n", strings.Join(names, " "))
	}
	return nil
}

// Status prints the topology that is up and the namespaces.
func Status(w io.Writer) error {
	if b, err := os.ReadFile(stateFile()); err == nil {
		var s Spec
		_ = json.Unmarshal(b, &s)
		fmt.Fprintf(w, "up: %s (%s)\n", s.Name, s.Desc)
	} else {
		fmt.Fprintln(w, "no lab is up")
	}
	out, _ := exec.Command("ip", "netns", "list").Output()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "nb-") {
			fmt.Fprintln(w, " ", line)
		}
	}
	return nil
}

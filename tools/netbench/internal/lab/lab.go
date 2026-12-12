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
// Every command runs through `sudo -n`. Only namespaces named nb-* are
// created, and only those are removed; the host's own interfaces, routes
// and firewall are not touched.
package lab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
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

// Up builds the lab for one topology (after removing any previous lab).
func Up(name string, log io.Writer) error {
	s, err := find(name)
	if err != nil {
		return err
	}
	if err := Down(log); err != nil {
		return err
	}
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
	// Delay and loss on the uplinks the topology uses.
	if s.Delay != "" || s.Loss != "" {
		for _, side := range []string{s.A, s.B, "nb-relay"} {
			up := side
			if strings.HasPrefix(side, "nb-lan") {
				up = "nb-nat" + strings.TrimPrefix(side, "nb-lan")
			}
			args := ns(up, "tc", "qdisc", "add", "dev", "eth0", "root", "netem")
			if s.Delay != "" {
				args = append(args, "delay", s.Delay)
			}
			if s.Loss != "" && side != "nb-relay" {
				args = append(args, "loss", s.Loss)
			}
			args = append(args, "limit", "10000")
			steps = append(steps, args)
		}
	}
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
	return nil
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

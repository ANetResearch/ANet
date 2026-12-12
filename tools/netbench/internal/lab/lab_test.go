package lab

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func joined(steps [][]string) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString(strings.Join(s, " "))
		b.WriteByte('\n')
	}
	return b.String()
}

func TestTopologies(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range specs {
		if seen[s.Name] {
			t.Fatalf("topology %s twice", s.Name)
		}
		seen[s.Name] = true
		if strings.HasPrefix(s.Name, "dual-") != (s.V6 != "") {
			t.Errorf("%s: IPv6 %q", s.Name, s.V6)
		}
	}
	for _, n := range []string{"dual-cone", "dual-sym", "dual-broken"} {
		if !seen[n] {
			t.Errorf("no topology %s", n)
		}
	}
}

func TestBuildSteps(t *testing.T) {
	v4, _ := find("cone-cone")
	if strings.Contains(joined(buildSteps(v4)), "-6") {
		t.Fatal("an IPv4 topology got IPv6 steps")
	}
	ds, _ := find("dual-sym")
	got := joined(buildSteps(ds))
	for _, want := range []string{
		"ip -n nb-lan1 -6 addr add 3fff:0:1:1::2/64 dev eth0 nodad",
		"ip -n nb-relay -6 route add 3fff:0:1::/48 via 3fff:0:0:1::31",
		"ip -n nb-lan2 -6 route add default via 3fff:0:2:1::1",
		"ip netns exec nb-nat1 ip6tables -A FORWARD -i eth0 -o lan0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"ip netns exec nb-nat2 ip6tables -A FORWARD -i eth0 -o lan0 -j DROP",
		"MASQUERADE --random-fully",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dual-sym lacks %q", want)
		}
	}
	if strings.Contains(got, "-i lan0 -o eth0 -j DROP") {
		t.Error("dual-sym drops IPv6 egress")
	}
	if strings.Contains(got, "route add 3fff:0:1::/48 via 3fff:0:0:1::31\n") && strings.Contains(got, "ip -n nb-nat1 -6 route add 3fff:0:1::/48") {
		t.Error("a router routes its own home network through itself")
	}
	db, _ := find("dual-broken")
	if !strings.Contains(joined(buildSteps(db)), "ip6tables -I FORWARD -i lan0 -o eth0 -j DROP") {
		t.Error("dual-broken keeps IPv6 egress")
	}
	// The steps must be the same on every call (no map order).
	if joined(buildSteps(ds)) != got {
		t.Error("buildSteps is not deterministic")
	}
}

func TestFirewallRules(t *testing.T) {
	r := fw("nb-pub1", "iptables", "OUTPUT", "-d", "11.0.0.32", "-j", "DROP")
	if got := strings.Join(fwArgs(r, "-I"), " "); got != "ip netns exec nb-pub1 iptables -I OUTPUT -d 11.0.0.32 -j DROP" {
		t.Fatalf("fwArgs: %q", got)
	}
	ps, _ := find("pub-sym")
	got := ""
	for _, r := range blackholeRules(ps) {
		got += strings.Join(fwArgs(r, "-I"), " ") + "\n"
	}
	if !strings.Contains(got, "nb-pub1 iptables -I FORWARD -s 11.0.0.32") || !strings.Contains(got, "nb-pub1 iptables -I OUTPUT -d 11.0.0.32") {
		t.Fatalf("pub-sym black hole:\n%s", got)
	}
	if strings.Contains(got, "11.0.0.10") || strings.Contains(got, "ip6tables") {
		t.Fatalf("the black hole touches the relay or IPv6 in an IPv4 topology:\n%s", got)
	}
	dc, _ := find("dual-cone")
	got = ""
	for _, r := range blackholeRules(dc) {
		got += strings.Join(fwArgs(r, "-I"), " ") + "\n"
	}
	for _, want := range []string{"nb-nat1 iptables -I OUTPUT -d 11.0.0.32", "nb-nat1 ip6tables -I FORWARD -d 3fff:0:2::/48", "nb-nat1 ip6tables -I INPUT -s 3fff:0:0:1::32"} {
		if !strings.Contains(got, want) {
			t.Errorf("dual-cone black hole lacks %q:\n%s", want, got)
		}
	}
	fl := ""
	for _, r := range flapRules("nb-lan1", true) {
		fl += strings.Join(fwArgs(r, "-I"), " ") + "\n"
	}
	if !strings.Contains(fl, "nb-lan1 iptables -I OUTPUT -o eth0") || !strings.Contains(fl, "nb-lan1 ip6tables -I INPUT -i eth0") || strings.Contains(fl, " lo ") {
		t.Fatalf("flap rules:\n%s", fl)
	}
	if uplink("nb-lan2") != "nb-nat2" || uplink("nb-pub1") != "nb-pub1" {
		t.Fatal("uplink")
	}
	tp := Topology{dc}
	if tp.IP6("peer", 1) != "3fff:0:2:1::2" || (Topology{ps}).IP6("peer", 0) != "" {
		t.Fatal("IP6")
	}
}

// TestLabDualStack builds dual-sym for real (sudo, the shared lab lock held
// by the caller): IPv6 crosses from a home network to the relay host, the
// firewall refuses a connection from the Internet into a home network, and
// the black hole and the flap apply and lift. NETBENCH_LAB_TEST=1 runs it.
func TestLabDualStack(t *testing.T) {
	if os.Getenv("NETBENCH_LAB_TEST") != "1" {
		t.Skip("set NETBENCH_LAB_TEST=1 (needs sudo and the lab lock)")
	}
	if err := Up("dual-sym", os.Stderr); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Down(os.Stderr) }()
	tp, err := Load("dual-sym")
	if err != nil {
		t.Fatal(err)
	}
	ping := func(from, to string) bool {
		return exec.Command("sudo", "-n", "ip", "netns", "exec", from, "ping", "-c", "1", "-W", "1", to).Run() == nil
	}
	if !ping("nb-lan1", "3fff:0:0:1::10") {
		t.Fatal("no IPv6 from home 1 to the relay host")
	}
	if !ping("nb-lan1", "11.0.0.10") {
		t.Fatal("no IPv4 from home 1 to the relay host")
	}
	if ping("nb-relay", "3fff:0:1:1::2") {
		t.Fatal("the firewall of home 1 admitted an unsolicited echo request")
	}
	if !ping("nb-lan1", "3fff:0:2:1::1") {
		t.Fatal("no IPv6 from home 1 to router 2")
	}
	if err := tp.Blackhole(true); err != nil {
		t.Fatal(err)
	}
	// Side B answers nothing unsolicited over IPv4 (its router's
	// firewall), so the IPv4 rules are checked by listing them; router 2's
	// home address answers over IPv6.
	marked := func(tool string) int {
		out, _ := exec.Command("sudo", "-n", "ip", "netns", "exec", "nb-nat1", tool, "-S").Output()
		return strings.Count(string(out), "netbench-blackhole")
	}
	if ping("nb-lan1", "3fff:0:2:1::1") {
		t.Fatal("the black hole let an IPv6 packet through")
	}
	if marked("iptables") != 4 || marked("ip6tables") != 8 {
		t.Fatalf("black hole rules: %d IPv4, %d IPv6", marked("iptables"), marked("ip6tables"))
	}
	if !ping("nb-lan1", "3fff:0:0:1::10") || !ping("nb-lan1", "11.0.0.10") {
		t.Fatal("the black hole cut the relay host")
	}
	if err := tp.Blackhole(false); err != nil {
		t.Fatal(err)
	}
	if !ping("nb-lan1", "3fff:0:2:1::1") || marked("iptables")+marked("ip6tables") != 0 {
		t.Fatal("the black hole was not lifted")
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- tp.Flap("peer", 0, 2*time.Second) }()
	time.Sleep(500 * time.Millisecond)
	if ping("nb-lan1", "11.0.0.10") {
		t.Fatal("the side still reaches the relay during the flap")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 2*time.Second || !ping("nb-lan1", "11.0.0.10") {
		t.Fatal("the flap did not end")
	}
}

package node

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func testSpec(home string) ServiceSpec {
	return ServiceSpec{Name: "anet-node-test", Home: home, Exe: "/opt/anet/bin/anet", Args: NodeArgs("default", SupervisorSystemd),
		WorkDir: "/work dir", Env: []string{"PATH=/usr/bin", "ANET_DATA_DIR=/elsewhere", "ANET_ID=other", "ANET_HOME=/old",
			"OPENAI_API_KEY=sk-test-secret", "NOTIFY_SOCKET=/run/x", "LANG=en_US.UTF-8", "ANET_LANG=zh"}}
}

// The systemd unit restarts after a failure only, never after ExitConfig; its command line carries
// names, not values; and only the fixed list of variables (and those an operator names in
// ANET_SERVICE_ENV) reach the unit, whose file systemd keeps with the values (security review F-1).
func TestSystemdRunArgs(t *testing.T) {
	args, runEnv := systemdRunArgs(testSpec("/h/.anet"))
	line := strings.Join(args, " ")
	for _, want := range []string{"--user", "--unit=anet-node-test", "--collect", "Restart=on-failure", "RestartPreventExitStatus=78",
		"StartLimitBurst=10", "TimeoutStopSec=45", "--working-directory=/work dir", "-E ANET_HOME", "-E PATH", "-E LANG", "-E ANET_LANG",
		"-- /opt/anet/bin/anet --id default daemon --all --supervised=systemd"} {
		if !strings.Contains(line, want) {
			t.Errorf("systemd-run lacks %q:\n%s", want, line)
		}
	}
	for _, bad := range []string{"Restart=always", "sk-test-secret", "=/elsewhere", "-E OPENAI_API_KEY", "-E ANET_DATA_DIR",
		"-E ANET_ID", "-E NOTIFY_SOCKET"} {
		if strings.Contains(line, bad) {
			t.Errorf("systemd-run command line has %q:\n%s", bad, line)
		}
	}
	// systemd-run runs with the caller's environment (it reaches the user manager through it) and
	// the home; the selectors of another identity are gone.
	if !slices.Contains(runEnv, "ANET_HOME=/h/.anet") || slices.Contains(runEnv, "ANET_HOME=/old") ||
		slices.Contains(runEnv, "ANET_DATA_DIR=/elsewhere") || slices.Contains(runEnv, "ANET_ID=other") {
		t.Errorf("systemd-run environment %v", runEnv)
	}
	// An operator may pass a named variable on purpose. ANET_SERVICE_ENV goes along with the names
	// it added (a name that is not set adds nothing), so that the node can name them (R-2).
	spec := testSpec("/h/.anet")
	spec.Env = append(spec.Env, ServiceEnvList+"=OPENAI_API_KEY, MISSING")
	args, runEnv = systemdRunArgs(spec)
	if line := strings.Join(args, " "); !strings.Contains(line, "-E OPENAI_API_KEY") || strings.Contains(line, "MISSING") || !strings.Contains(line, "-E "+ServiceEnvList) {
		t.Errorf("ANET_SERVICE_ENV: %s", line)
	}
	if !slices.Contains(runEnv, ServiceEnvList+"=OPENAI_API_KEY") || slices.Contains(runEnv, ServiceEnvList+"=OPENAI_API_KEY, MISSING") {
		t.Errorf("systemd-run environment for ANET_SERVICE_ENV: %v", runEnv)
	}
}

// R-2: the names ANET_SERVICE_ENV added reach a systemd or launchd node, names only; a node started
// directly or by the Windows task names none; a malformed name is not repeated.
func TestServiceEnvNames(t *testing.T) {
	env := serviceEnv([]string{"PATH=/bin", "OPENAI_API_KEY=sk-x", "B_KEY=y", ServiceEnvList + "=B_KEY,OPENAI_API_KEY,PATH,NOPE"}, "/h")
	if got := strings.Join(env, " "); got != "PATH=/bin OPENAI_API_KEY=sk-x B_KEY=y ANET_HOME=/h "+ServiceEnvList+"=B_KEY,OPENAI_API_KEY" {
		t.Fatalf("serviceEnv = %s", got)
	}
	get := func(v string) func(string) string {
		return func(k string) string {
			if k == ServiceEnvList {
				return v
			}
			return ""
		}
	}
	if got := ServiceEnvNames(SupervisorSystemd, get("B_KEY,OPENAI_API_KEY")); !slices.Equal(got, []string{"B_KEY", "OPENAI_API_KEY"}) {
		t.Fatalf("systemd: %v", got)
	}
	if got := ServiceEnvNames(SupervisorLaunchd, get("A, bad name,9X,C=1,_OK")); !slices.Equal(got, []string{"A", "_OK"}) {
		t.Fatalf("launchd: %v", got)
	}
	for _, sup := range []string{"", SupervisorSchtasks} {
		if got := ServiceEnvNames(sup, get("A")); got != nil {
			t.Fatalf("%q: %v", sup, got)
		}
	}
}

func TestServiceEnvIsTheFixedList(t *testing.T) {
	env := serviceEnv([]string{"PATH=/bin", "GH_TOKEN=x", "AWS_SECRET_ACCESS_KEY=y", "XDG_RUNTIME_DIR=/run/user/1", "ANET_HOME=/old",
		"ANET_DATA_DIR=/d", "TMPDIR=/t", "LISTEN_FDS=3", "ANET_LANG=zh"}, "/h")
	got := strings.Join(env, " ")
	if got != "PATH=/bin XDG_RUNTIME_DIR=/run/user/1 TMPDIR=/t ANET_LANG=zh ANET_HOME=/h" {
		t.Fatalf("serviceEnv = %s", got)
	}
}

// launchd: KeepAlive {SuccessfulExit = false} with a throttle (no restart after a normal end,
// second review N-12 item 1), a fixed list of variables on disk, the home in ANET_HOME.
func TestLaunchdPlist(t *testing.T) {
	p := string(launchdPlist(testSpec("/Users/x/.anet"), "/Users/x/.anet/node/launchd.log"))
	for _, want := range []string{
		"<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>",
		"<key>ThrottleInterval</key>\n\t<integer>10</integer>",
		"<string>org.anet0.anet-node-test</string>", "<key>ANET_HOME</key>\n\t\t<string>/Users/x/.anet</string>",
		"<key>ANET_LANG</key>", "<string>--supervised=systemd</string>", "<key>WorkingDirectory</key>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
	for _, bad := range []string{"sk-test-secret", "OPENAI_API_KEY", "/elsewhere", "NOTIFY_SOCKET", "<true/>\n\t<key>ThrottleInterval", "ANET_ID"} {
		if strings.Contains(p, bad) {
			t.Errorf("plist contains %q", bad)
		}
	}
	if err := xml.Unmarshal([]byte(p), new(struct{})); err != nil {
		t.Fatalf("plist is not XML: %v", err)
	}
	esc := string(launchdPlist(ServiceSpec{Name: "n", Home: "/h", Exe: "/a&b<c>", Env: nil}, "/l"))
	if !strings.Contains(esc, "/a&amp;b&lt;c&gt;") {
		t.Error("plist strings are not escaped")
	}
}

// Windows: the task's action is the restarting parent; arguments are quoted for CommandLineToArgvW;
// the file is UTF-16 as schtasks /XML expects.
func TestSchtasksXML(t *testing.T) {
	spec := testSpec(`C:\Users\a b\.anet`)
	spec.Exe = `C:\Program Files\ANet\anet.exe`
	spec.Args = append([]string{NodeHomeFlag, spec.Home}, NodeArgs("default", SupervisorSchtasks)...)
	x := string(schtasksXML(spec))
	for _, want := range []string{`<Command>C:\Program Files\ANet\anet.exe</Command>`,
		`<Arguments>--node-home &#34;C:\Users\a b\.anet&#34; --id default daemon --all --supervised=schtasks --restart-on-failure</Arguments>`,
		"<RestartOnFailure>", "<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>", "<Triggers />", "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>"} {
		if !strings.Contains(x, want) {
			t.Errorf("task XML lacks %q:\n%s", want, x)
		}
	}
	if strings.Contains(x, "sk-test-secret") {
		t.Error("the task carries the environment")
	}
	for in, want := range map[string]string{
		`plain`: `plain`, `a b`: `"a b"`, ``: `""`, `C:\dir with space\`: `"C:\dir with space\\"`,
		`say "hi"`: `"say \"hi\""`, `a\"b c`: `"a\\\"b c"`,
	} {
		if got := windowsQuote(in); got != want {
			t.Errorf("windowsQuote(%q) = %s; want %s", in, got, want)
		}
	}
	b := utf16File("<a>é</a>")
	if b[0] != 0xff || b[1] != 0xfe || len(b) != 2+2*8 {
		t.Fatalf("utf16File: % x", b)
	}
	u := make([]uint16, 0, 8)
	for i := 2; i < len(b); i += 2 {
		u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
	}
	if string(utf16.Decode(u)) != "<a>é</a>" {
		t.Fatal("utf16File round trip")
	}
}

// A standalone node never has a service (second review N-12 item 2); ANET_SUPERVISOR=none turns
// the service manager off; a home node gets its platform's.
func TestSelectServiceManager(t *testing.T) {
	t.Setenv(SupervisorEnv, "")
	if m := SelectServiceManager(Layout{Root: "/x", Standalone: true}); m != nil {
		t.Fatalf("standalone: %v", m.Kind())
	}
	want := map[string]string{"linux": SupervisorSystemd, "darwin": SupervisorLaunchd, "windows": SupervisorSchtasks}[runtime.GOOS]
	if m := SelectServiceManager(Layout{Root: "/x"}); want != "" && (m == nil || m.Kind() != want) {
		t.Fatalf("home on %s: %v", runtime.GOOS, m)
	}
	for _, v := range []string{"none", "off", "unknown"} {
		t.Setenv(SupervisorEnv, v)
		if m := SelectServiceManager(Layout{Root: "/x"}); m != nil {
			t.Errorf("ANET_SUPERVISOR=%s: %v", v, m.Kind())
		}
	}
	t.Setenv(SupervisorEnv, SupervisorLaunchd)
	if m := SelectServiceManager(Layout{Root: "/x"}); m == nil || m.Kind() != SupervisorLaunchd {
		t.Fatal("ANET_SUPERVISOR=launchd")
	}
}

func TestServiceName(t *testing.T) {
	acct := t.TempDir()
	if n := ServiceName(filepath.Join(acct, ".anet"), acct); n != "anet-node" {
		t.Fatalf("account home: %s", n)
	}
	a, b := ServiceName("/srv/a/.anet", acct), ServiceName("/srv/b/.anet", acct)
	if a == b || !strings.HasPrefix(a, "anet-node-") || len(a) != len("anet-node-")+16 {
		t.Fatalf("other homes: %s %s", a, b)
	}
	if ServiceName("/srv/a/.anet", acct) != a {
		t.Fatal("not stable")
	}
}

// systemd Start and Check through the command seam: a unit left failed is reset, an active one
// is not started twice.
func TestSystemdCheckAndStart(t *testing.T) {
	var calls [][]string
	show := "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nNRestarts=10\n"
	restore := runCmd
	t.Cleanup(func() { runCmd = restore })
	runCmd = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if slices.Contains(args, "show") {
			return []byte(show), nil
		}
		return nil, nil
	}
	st := systemdManager{}.Check("anet-node")
	if !st.Installed || st.Active || st.Restarts != 10 || st.Detail != "failed/failed" {
		t.Fatalf("check %+v", st)
	}
	show = "LoadState=loaded\nActiveState=activating\nSubState=auto-restart\nMainPID=0\nNRestarts=2\n"
	if st := (systemdManager{}).Check("anet-node"); !st.Active {
		t.Fatalf("auto-restart is active: %+v", st)
	}
	if err := (systemdManager{}).Start(ServiceSpec{Name: "anet-node"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if slices.Contains(c, "reset-failed") {
			t.Fatal("an active unit was reset")
		}
	}
}

// RunRestarting (the Windows task's action) starts the node again after a failure, never after
// status 0 or ExitConfig.
func TestRunRestarting(t *testing.T) {
	restoreThrottle := restartThrottle
	restartThrottle = 10 * time.Millisecond
	t.Cleanup(func() { restartThrottle = restoreThrottle })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for codes, want := range map[string]struct {
		runs int
		code int
	}{"ff0": {3, 0}, "c": {1, ExitConfig}, "0": {1, 0}, "fc": {2, ExitConfig}} {
		count := filepath.Join(t.TempDir(), "count")
		t.Setenv("NODE_TEST_HELPER", "exit-sequence")
		t.Setenv("NODE_TEST_COUNT", count)
		t.Setenv("NODE_TEST_CODES", codes)
		var restarts int
		got := RunRestarting(exe, []string{"-test.run=^$"}, func(string, ...any) { restarts++ })
		b, _ := os.ReadFile(count)
		if got != want.code || len(b) != want.runs || restarts != want.runs-1 {
			t.Errorf("%s: status %d after %d runs (%d restarts); want %d after %d", codes, got, len(b), restarts, want.code, want.runs)
		}
	}
}

// Remove (anet uninstall) takes the node off each service manager through its own command.
func TestServiceRemove(t *testing.T) {
	var calls []string
	restore := runCmd
	t.Cleanup(func() { runCmd = restore })
	runCmd = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return []byte("Status: Ready\n"), nil
	}
	home := t.TempDir()
	l := Layout{Root: home}
	if err := ensureDir(l); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(l.Dir(), "launchd.plist")
	if err := os.WriteFile(plist, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := ServiceSpec{Name: "anet-node-test", Home: home}
	for _, m := range []ServiceManager{systemdManager{}, launchdManager{}, schtasksManager{}} {
		if err := m.Remove(spec); err != nil {
			t.Errorf("%s: %v", m.Kind(), err)
		}
	}
	got := strings.Join(calls, "\n")
	for _, want := range []string{"systemctl --user reset-failed anet-node-test.service", "launchctl bootout gui/",
		`schtasks /Delete /F /TN \ANet\anet-node-test`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if _, err := os.Stat(plist); err == nil {
		t.Error("launchd.plist kept")
	}
	if err := (launchdManager{}).Remove(spec); err != nil {
		t.Errorf("a second remove: %v", err)
	}
}

// restartedBy is what each service manager does with a status of the node process, given the
// settings this package installs (checked against them below): systemd Restart=on-failure with
// RestartPreventExitStatus=78 restarts a non-zero status other than 78; launchd KeepAlive
// {SuccessfulExit = false} restarts every non-zero status; the Windows task runs RunRestarting.
func restartedBy(supervisor string, status int) bool {
	switch supervisor {
	case SupervisorSystemd:
		return status != 0 && status != ExitConfig
	case SupervisorLaunchd:
		return status != 0
	default:
		return restartsAfter(status)
	}
}

// The ends of the node and what each service manager does with them (3.5.1): restarted after a
// failure only. Clean ends (the last identity stopped by request or by itself, anet stop --all,
// SIGINT or SIGTERM) exit 0 (exit_test.go) and are never restarted; a configuration refusal is not
// restarted either; a failed last identity, a node-layer panic and a Go fatal error are.
func TestServiceManagersRestartAfterFailureOnly(t *testing.T) {
	args, _ := systemdRunArgs(testSpec("/h/.anet"))
	line := strings.Join(args, " ")
	if !strings.Contains(line, "-p Restart=on-failure") || !strings.Contains(line, "-p RestartPreventExitStatus=78") {
		t.Fatalf("systemd settings changed; restartedBy must follow:\n%s", line)
	}
	plist := string(launchdPlist(testSpec("/Users/x/.anet"), "/Users/x/.anet/node/launchd.log"))
	if !strings.Contains(plist, "<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>") {
		t.Fatalf("launchd settings changed; restartedBy must follow:\n%s", plist)
	}
	ends := []struct {
		name    string
		code    int
		restart bool
	}{
		{"clean end", ExitOK, false},
		{"configuration refused", ExitConfig, false},
		{"last identity failed", ExitFailed, true},
		{"node-layer panic", ExitPanic, true},
		{"Go fatal error", 2, true},
	}
	for _, sup := range []string{SupervisorSystemd, SupervisorLaunchd, SupervisorSchtasks} {
		for _, e := range ends {
			if got := restartedBy(sup, ServiceExitStatus(e.code, sup)); got != e.restart {
				t.Errorf("%s, %s (status %d): restarted %v, want %v", sup, e.name, ServiceExitStatus(e.code, sup), got, e.restart)
			}
		}
	}
}

package main

// The node process as ANet Inbox and ANet Local drive it (connectivity v2, 3.5, 8.1): `anet up` and
// `anet stop` with ANET_DATA_DIR set to the home root (ANet Inbox) or with the environment as it is
// (ANet Local), `anet status --json` and its members, and the identity's own control routes read
// from config.json and control_token.txt.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/node"
)

// controlCall is ANet Inbox's control call: config.json control_addr, control_token.txt, POST with
// a bearer token and a JSON body (anet-inbox internal/node/node.go Control).
func controlCall(t *testing.T, dataDir, method, path string, body any) (int, map[string]any) {
	t.Helper()
	dl := daemon.Layout{Root: dataDir}
	raw, err := os.ReadFile(dl.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		ControlAddr string `json:"control_addr"`
	}
	_ = json.Unmarshal(raw, &cfg)
	tok, err := os.ReadFile(dl.ControlTokenPath())
	if err != nil {
		t.Fatal(err)
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://"+cfg.ControlAddr+path, rd)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// answersWithin is ANet Inbox's restart wait: /status answers within d.
func answersWithin(t *testing.T, dataDir string, d time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if code, _ := controlCall(t, dataDir, http.MethodPost, "/status", map[string]any{}); code == 200 {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func TestNodeCLIInboxAndLocalFlows(t *testing.T) {
	if testing.Short() {
		t.Skip("starts anet nodes")
	}
	h := newCLIHome(t, "en")
	home := h.home // ANET_HOME of the run
	nl := node.Layout{Root: home}
	inbox := "ANET_DATA_DIR=" + home // ANet Inbox: the data directory is the home root
	t.Cleanup(func() {
		_, _, _ = runCLI(t, h, []string{"stop", "--all"}, inbox)
		node.WaitEnded(nl, 30*time.Second)
	})

	// ANet Inbox: anet up with ANET_DATA_DIR = the home root starts the home's node.
	out, errs, code := runCLI(t, h, []string{"up"}, inbox)
	if code != 0 {
		t.Fatalf("anet up: %d\n%s\n%s", code, out, errs)
	}
	if !node.Running(nl) {
		t.Fatal("no node runs for the home after anet up")
	}
	if _, err := os.Stat(filepath.Join(h.data, "node")); err == nil {
		t.Fatal("a node directory in the unrelated ANET_DATA_DIR of the test home")
	}
	// The identity's control routes, as ANet Inbox calls them.
	code, st := controlCall(t, home, http.MethodPost, "/status", map[string]any{})
	if code != 200 || st["aid"] == "" || st["version"] == nil {
		t.Fatalf("POST /status: %d %v", code, st)
	}
	for _, k := range []string{"name", "hub_url"} {
		if _, ok := st[k]; !ok {
			t.Errorf("POST /status lacks %s", k)
		}
	}
	if code, _ := controlCall(t, home, http.MethodPost, "/peers/list", map[string]any{}); code != 200 {
		t.Errorf("POST /peers/list: %d", code)
	}
	if code, _ := controlCall(t, home, http.MethodPost, "/inbound/policy", map[string]any{}); code != 200 {
		t.Errorf("POST /inbound/policy: %d", code)
	}
	// ANet Local: GET /status with the bearer token.
	if code, _ := controlCall(t, home, http.MethodGet, "/status", nil); code != 200 {
		t.Errorf("GET /status: %d", code)
	}

	// anet status --json: the members ANet Local reads, and node, hubs, peer.
	out, errs, code = runCLI(t, h, []string{"status", "--json"}, inbox)
	if code != 0 {
		t.Fatalf("status --json: %d %s", code, errs)
	}
	var sj map[string]any
	if err := json.Unmarshal([]byte(out), &sj); err != nil {
		t.Fatalf("status --json is not JSON: %v\n%s", err, out)
	}
	hub, _ := sj["hub"].(map[string]any)
	if sj["aid"] != st["aid"] || sj["version"] == nil || hub == nil || hub["state"] == nil || hub["message"] == nil {
		t.Fatalf("status --json members: %v", sj)
	}
	for _, k := range []string{"name", "hub_url"} {
		if _, ok := sj[k]; !ok {
			t.Errorf("status --json lacks %s", k)
		}
	}
	nd, _ := sj["node"].(map[string]any)
	if nd == nil || nd["pid"] == nil || nd["identities"] == nil {
		t.Errorf("status --json node member: %v", sj["node"])
	}
	if _, ok := sj["hubs"].([]any); !ok {
		t.Errorf("status --json hubs member: %v", sj["hubs"])
	}
	if p, _ := sj["peer"].(map[string]any); p == nil || p["state"] == nil {
		t.Errorf("status --json peer member: %v", sj["peer"])
	}

	// ANet Inbox's restart: anet stop, then anet up, /status within 20 s.
	if out, errs, code := runCLI(t, h, []string{"stop"}, inbox); code != 0 {
		t.Fatalf("anet stop: %d\n%s\n%s", code, out, errs)
	}
	if node.Running(nl) {
		t.Fatal("the node runs after anet stop of its only identity")
	}
	if out, errs, code := runCLI(t, h, []string{"up"}, inbox); code != 0 {
		t.Fatalf("anet up after stop: %d\n%s\n%s", code, out, errs)
	}
	if !answersWithin(t, home, 20*time.Second) {
		t.Fatal("/status did not answer within 20 s of anet up")
	}

	// ANet Local: up and stop with the environment as it is (ANET_HOME, no ANET_DATA_DIR).
	local := "ANET_DATA_DIR="
	if out, errs, code := runCLI(t, h, []string{"up"}, local); code != 0 {
		t.Fatalf("anet up (ANet Local): %d\n%s\n%s", code, out, errs)
	}
	out, _, code = runCLI(t, h, []string{"doctor", "--json"}, local)
	if code != 0 && code != 1 {
		t.Errorf("doctor --json: %d", code)
	}
	if !strings.Contains(out, `"checks"`) {
		t.Errorf("doctor --json lacks checks:\n%.400s", out)
	}

	// A second identity in the same node; the node control routes through the CLI.
	if out, errs, code := runCLI(t, h, []string{"--id", "default", "up", "beta"}, local); code != 0 {
		t.Fatalf("anet up beta: %d\n%s\n%s", code, out, errs)
	}
	out, _, code = runCLI(t, h, []string{"node", "status", "--json"}, local)
	var ns node.Status
	if code != 0 || json.Unmarshal([]byte(out), &ns) != nil || len(ns.Identities) != 2 {
		t.Fatalf("node status: %d\n%s", code, out)
	}
	pid := ns.PID
	for _, sub := range [][]string{{"node", "status"}, {"node", "hubs"}, {"node", "peer", "--json"}} {
		if out, errs, code := runCLI(t, h, sub, local); code != 0 || out == "" {
			t.Errorf("anet %v: %d %s", sub, code, errs)
		}
	}
	if _, _, code := runCLI(t, h, []string{"stop", "beta"}, local); code != 0 {
		t.Fatal("anet stop beta")
	}
	out, _, _ = runCLI(t, h, []string{"node", "status", "--json"}, local)
	_ = json.Unmarshal([]byte(out), &ns)
	if ns.PID != pid {
		t.Fatalf("the node changed after stop of one of two identities: %d then %d", pid, ns.PID)
	}
	if out, errs, code := runCLI(t, h, []string{"stop", "--all"}, local); code != 0 {
		t.Fatalf("anet stop --all: %d\n%s\n%s", code, out, errs)
	}
	if !node.WaitEnded(nl, 10*time.Second) {
		t.Fatal("the node runs after anet stop --all")
	}
	if b, _ := os.ReadFile(nl.LogPath()); !strings.Contains(string(b), "ended (status 0)") {
		t.Errorf("node.log:\n%s", b)
	}
}

// A standalone data directory (ANET_DATA_DIR outside the home) runs its own node, with no
// service unit (second review N-12 item 2).
func TestNodeCLIStandalone(t *testing.T) {
	if testing.Short() {
		t.Skip("starts an anet node")
	}
	h := newCLIHome(t, "en")
	nl := node.Layout{Root: h.data, Standalone: true}
	t.Cleanup(func() {
		_, _, _ = runCLI(t, h, []string{"stop"})
		node.WaitEnded(nl, 30*time.Second)
	})
	// Even when a service manager is asked for, a standalone node gets none.
	if out, errs, code := runCLI(t, h, []string{"up"}, "ANET_SUPERVISOR=none"); code != 0 {
		t.Fatalf("anet up: %d\n%s\n%s", code, out, errs)
	}
	if !node.Running(nl) || node.Running(node.Layout{Root: h.home}) {
		t.Fatal("the standalone node is not the data directory's")
	}
	c, err := node.Dial(nl, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Status()
	if err != nil || !st.Standalone || st.Supervisor != "" {
		t.Fatalf("%+v %v", st, err)
	}
	if _, _, code := runCLI(t, h, []string{"stop"}); code != 0 {
		t.Fatal("anet stop")
	}
	if !node.WaitEnded(nl, 20*time.Second) {
		t.Fatal("the standalone node runs after anet stop")
	}
}

// A Go fatal error of the node (which recover cannot stop) is followed by a restart by the service
// manager; the last identity stopping itself and `anet stop --all` are not (8.1; second review
// N-12 item 1; 3.5.1). It runs a node under a
// transient systemd user unit named after a temporary home, so it is opt-in: ANET_TEST_SYSTEMD=1.
// The unit is stopped by its exact name at the end; nothing else is touched.
func TestNodeFatalErrorRestartedBySystemd(t *testing.T) {
	if os.Getenv("ANET_TEST_SYSTEMD") != "1" {
		t.Skip("set ANET_TEST_SYSTEMD=1 to run a node under a transient systemd user unit")
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("no systemd-run")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "anet")
	build := exec.Command("go", "build", "-tags", "anet_testhooks", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	h := &cliHome{root: root, home: filepath.Join(root, "home"), data: filepath.Join(root, "home"), runtime: filepath.Join(root, "run"), lang: "en"}
	for _, d := range []string{h.home, h.runtime} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + h.home, "ANET_HOME=" + h.home, "XDG_RUNTIME_DIR=" + h.runtime,
		"XDG_CONFIG_HOME=" + filepath.Join(h.home, ".config"), "ANET_LANG=en", "ANET_SUPERVISOR=systemd"}
	// The user's systemd manager is reached through its own runtime directory; only systemctl and
	// systemd-run get it, the node keeps the temporary one.
	userRun := os.Getenv("XDG_RUNTIME_DIR")
	if userRun == "" {
		userRun = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	sysEnv := append(append([]string(nil), env...), "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(userRun, "bus"))
	nl := node.Layout{Root: h.home}
	unit := node.ServiceName(h.home, "") + ".service"
	systemctl := func(args ...string) string {
		cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
		cmd.Env = append(os.Environ()[:0:0], "PATH="+os.Getenv("PATH"), "XDG_RUNTIME_DIR="+userRun,
			"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(userRun, "bus"))
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	t.Cleanup(func() {
		systemctl("stop", unit)
		systemctl("reset-failed", unit)
	})
	anet := func(args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Env, cmd.Dir = sysEnv, root
		// systemd-run reaches the user's manager through XDG_RUNTIME_DIR; the node itself gets
		// the temporary runtime directory through ANET's -E list (the value of this process).
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	mainPID := func() int {
		for _, ln := range strings.Split(systemctl("show", unit, "-p", "MainPID"), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(ln), "MainPID="); ok {
				n, _ := strconv.Atoi(v)
				return n
			}
		}
		return 0
	}
	if out, code := anet("--id", "default", "up"); code != 0 {
		t.Fatalf("anet up: %d\n%s", code, out)
	}
	c, err := node.Dial(nl, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Status()
	if err != nil || st.Supervisor != node.SupervisorSystemd || st.PID != mainPID() || st.PID == 0 {
		t.Fatalf("node under systemd: %+v %v (unit MainPID %d)", st, err, mainPID())
	}
	first := st.PID
	// The fatal error.
	if err := os.WriteFile(filepath.Join(nl.Dir(), "test-fatal"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	var second int
	for time.Now().Before(deadline) {
		if c, err := node.Dial(nl, 5*time.Second); err == nil {
			if st, err := c.Status(); err == nil && st.PID != first {
				second = st.PID
				break
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if second == 0 {
		t.Fatalf("no restart after the fatal error:\n%s", systemctl("status", unit))
	}
	if b, _ := os.ReadFile(daemon.Layout{Root: h.home}.LogPath()); !bytes.Contains(b, []byte("fatal error: stack overflow")) && !bytes.Contains(b, []byte("goroutine stack exceeds")) {
		t.Logf("process log has no fatal error trace (journal holds it):\n%.2000s", b)
	}
	show := systemctl("show", unit, "-p", "NRestarts")
	if !strings.Contains(show, "NRestarts=1") {
		t.Errorf("unit restarts: %s", show)
	}
	// The last identity stops itself (POST /shutdown on its own control API, as ANet Inbox and ANet
	// Local stop it): a clean end, status 0, not restarted (it once exited 3 and was).
	if code, _ := controlCall(t, h.home, http.MethodPost, "/shutdown", map[string]any{}); code != 200 {
		t.Fatalf("identity /shutdown: %d", code)
	}
	time.Sleep(5 * time.Second) // RestartSec=2: a restart would have happened
	if node.Running(nl) {
		t.Fatalf("the node was started again after its last identity stopped itself:\n%s", systemctl("status", unit))
	}
	if out, code := anet("--id", "default", "up"); code != 0 {
		t.Fatalf("anet up again: %d\n%s", code, out)
	}
	// A clean stop is not restarted.
	if out, code := anet("--id", "default", "stop", "--all"); code != 0 {
		t.Fatalf("anet stop --all: %d\n%s", code, out)
	}
	time.Sleep(5 * time.Second) // RestartSec=2: a restart would have happened
	if node.Running(nl) {
		t.Fatalf("the node was started again after anet stop --all:\n%s", systemctl("status", unit))
	}
}

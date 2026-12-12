package node

// review_test.go: findings F-2, F-5, F-7 and F-8 of the security review of D1, each with the
// behaviour that settles it (F-4: migrate_review_test.go; F-6: admission_test.go).

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
)

// F-2: every identity writes to its own daemon.log in its own data directory; the default
// identity's log has nothing of the others, and the node's own log has no identity's daemon lines.
func TestIdentityLogsAreTheirOwn(t *testing.T) {
	l := testHome(t, "default", "alpha", "beta")
	tn := startTestNode(t, Options{Layout: l, All: true})
	logs := map[string]string{}
	for _, name := range []string{"default", "alpha", "beta"} {
		b, err := os.ReadFile(daemon.Layout{Root: l.IdentityDir(name)}.LogPath())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		logs[name] = string(b)
	}
	for name, s := range logs {
		if !strings.Contains(s, "anet: "+name+" runs in the anet node") {
			t.Errorf("%s: its daemon.log does not say it runs in the node:\n%s", name, s)
		}
		// A line the daemon itself writes (modules.go), through its own logger.
		if !strings.Contains(s, "modules compiled in") {
			t.Errorf("%s: its daemon's own lines are not in its daemon.log:\n%s", name, s)
		}
		for other := range logs {
			if other != name && strings.Contains(s, "anet: "+other+" runs") {
				t.Errorf("%s's daemon.log has a line of %s", name, other)
			}
		}
	}
	if strings.Count(logs["default"], "modules compiled in") != 1 {
		t.Errorf("the default identity's daemon.log has the module lines of other identities:\n%s", logs["default"])
	}
	nodeLog, _ := os.ReadFile(l.LogPath())
	if strings.Contains(string(nodeLog), "modules compiled in") || strings.Contains(string(nodeLog), "runs in the anet node") {
		t.Errorf("node.log has identity lines:\n%s", nodeLog)
	}
	if filepath.Dir(l.LogPath()) != l.Dir() {
		t.Fatalf("node.log is not in the node directory: %s", l.LogPath())
	}
	_ = tn
}

// F-5: from the moment the node holds node.lock, node.json names its own control listener: the
// address of the previous run is replaced before the migration (which may wait 20 s per identity).
func TestNodeJSONIsCurrentDuringMigration(t *testing.T) {
	l := testHome(t, "default")
	if err := ensureDir(l); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigDefault(l); err != nil {
		t.Fatal(err)
	}
	// The previous run's address now belongs to another process: the node binds another port.
	var taken net.Listener
	for p := 39790; p > controlPortFloor+5 && taken == nil; p-- {
		taken, _ = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
	}
	if taken == nil {
		t.Skip("no free port near the control port range")
	}
	defer taken.Close()
	old := taken.Addr().String()
	if err := writeBack(l, old, 0); err != nil {
		t.Fatal(err)
	}
	var during atomic.Value
	beforeMigrate = func(n *Node) {
		cfg, _, err := LoadConfig(l)
		if err == nil && Running(l) {
			during.Store(cfg.ControlAddr + " " + n.ControlAddr())
		}
	}
	t.Cleanup(func() { beforeMigrate = nil }) // runs after the node's cleanup (LIFO)
	tn := startTestNode(t, Options{Layout: l})
	got, _ := during.Load().(string)
	file, listener, _ := strings.Cut(got, " ")
	if got == "" || file != listener || file == old || listener != tn.ControlAddr() {
		t.Fatalf("node.json during the migration: %q (the node listens on %s)", got, tn.ControlAddr())
	}
}

// F-7: a panic in the start-up checks of one identity is that identity's: it fails, the node does
// not exit, the others run, and it starts once the cause is gone.
func TestPanicInStartChecksIsTheIdentitys(t *testing.T) {
	l := testHome(t, "default", "alpha")
	var boom atomic.Bool
	boom.Store(true)
	identityStartHook = func(name string) {
		if name == "alpha" && boom.Load() {
			panic("damaged file of alpha")
		}
	}
	t.Cleanup(func() { identityStartHook = nil })
	tn := startTestNode(t, Options{Layout: l, All: true})
	id := tn.waitState(t, "alpha", StateFailed)
	if len(id.Panics) != 1 || id.Panics[0].Goroutine != "identity.start" || id.Panics[0].Value != "damaged file of alpha" ||
		!strings.Contains(id.Reason, "panicked while it started") {
		t.Fatalf("alpha: %+v", id)
	}
	if s := tn.states(); s["default"] != StateRunning {
		t.Fatalf("states %v", s)
	}
	select {
	case code := <-tn.exits:
		t.Fatalf("the node exited (%d) for a panic in an identity's start", code)
	default:
	}
	boom.Store(false)
	c, err := Dial(l, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := c.Start("alpha"); err != nil || id.State != StateRunning {
		t.Fatalf("start after the cause is gone: %+v %v", id, err)
	}
}

// F-8: a start whose control API does not answer in time stops the daemon it made: its data lock is
// free when the start has failed, and nothing of it runs on under the state failed.
func TestTimedOutStartIsStopped(t *testing.T) {
	l := testHome(t, "default")
	dl := daemon.Layout{Root: l.IdentityDir("default")}
	done := make(chan runResult, 1)
	go func() {
		code, err := Run(t.Context(), Options{Layout: l, Requested: []string{"default"}, identityReadyWait: time.Nanosecond,
			identityCloseTimeout: 20 * time.Second, exit: func(int) {}})
		done <- runResult{code, err}
	}()
	var r runResult
	select {
	case r = <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("the node did not end")
	}
	if r.code != ExitFailed {
		t.Fatalf("node ended with %d %v; want %d (its only identity did not start)", r.code, r.err, ExitFailed)
	}
	if daemon.DataLockHeld(dl) {
		t.Fatal("the daemon of the timed-out start still holds its data lock")
	}
	b, _ := os.ReadFile(l.LogPath())
	if !strings.Contains(string(b), "the start was stopped") {
		t.Fatalf("node.log:\n%s", b)
	}
}

// R-2 of the re-check: a node under a service manager writes the names ANET_SERVICE_ENV gave it to
// node.log and its status, never a value.
func TestServiceEnvNamesInLogAndStatus(t *testing.T) {
	t.Setenv(ServiceEnvList, "B_KEY,OPENAI_API_KEY")
	t.Setenv("OPENAI_API_KEY", "sk-test-value")
	l := testHome(t, "default")
	tn := startTestNode(t, Options{Layout: l, Supervisor: SupervisorSystemd})
	if got := tn.Status().ServiceEnv; strings.Join(got, ",") != "B_KEY,OPENAI_API_KEY" {
		t.Fatalf("status service_env %v", got)
	}
	b, _ := os.ReadFile(l.LogPath())
	if !strings.Contains(string(b), "variables named in "+ServiceEnvList+": B_KEY, OPENAI_API_KEY") || strings.Contains(string(b), "sk-test-value") {
		t.Fatalf("node.log:\n%s", b)
	}
}

package node

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/localpeer"
	"github.com/ANetResearch/ANet/internal/safego"
)

// testHome is an anet home in a temporary directory with the identities names initialized
// ("default" is the home root).
func testHome(t *testing.T, names ...string) Layout {
	t.Helper()
	l := Layout{Root: filepath.Join(t.TempDir(), ".anet")}
	for _, name := range names {
		dl := daemon.Layout{Root: l.IdentityDir(name)}
		if _, _, err := daemon.EnsureLayoutInit(dl); err != nil {
			t.Fatal(err)
		}
		testControlPort(t, dl)
	}
	return l
}

// testControlPort gives the identity a control port the kernel chose instead of the first free
// one above 39811: every test process that initializes identities starts at 39811, so under a
// full-suite run another package's daemon can take a port between an old daemon's stop and the
// node's start, and the daemon then replaces its control token as it must (A2A-DESIGN §7 item 10),
// which a test that checks the token reads as a change by the migration.
func testControlPort(t *testing.T, dl daemon.Layout) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	b, err := os.ReadFile(dl.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["control_addr"] = addr
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dl.ConfigPath(), out, 0o600); err != nil {
		t.Fatal(err)
	}
}

type runResult struct {
	code int
	err  error
}

// testNode runs a node of opts in this process and returns it once it is ready. exits receives
// what the node layer would have exited with.
type testNode struct {
	*Node
	done   chan runResult
	exits  chan int
	cancel context.CancelFunc
}

func startTestNode(t *testing.T, opts Options) *testNode {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tn := &testNode{done: make(chan runResult, 1), exits: make(chan int, 4), cancel: cancel}
	ready := make(chan *Node, 1)
	opts.Ready = func(n *Node) { ready <- n }
	opts.exit = func(code int) { tn.exits <- code }
	if opts.identityCloseTimeout == 0 {
		opts.identityCloseTimeout = 20 * time.Second
	}
	go func() {
		code, err := Run(ctx, opts)
		tn.done <- runResult{code, err}
	}()
	select {
	case tn.Node = <-ready:
	case r := <-tn.done:
		cancel()
		t.Fatalf("the node ended before it was ready: %d %v", r.code, r.err)
	case <-time.After(90 * time.Second):
		cancel()
		t.Fatal("the node was not ready within 90 s")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-tn.done:
		case <-time.After(60 * time.Second):
			t.Error("the node did not end within 60 s of its cleanup")
		}
	})
	return tn
}

// wait returns the node's result, at most d later.
func (tn *testNode) wait(t *testing.T, d time.Duration) runResult {
	t.Helper()
	select {
	case r := <-tn.done:
		tn.done <- r // for the cleanup
		return r
	case <-time.After(d):
		t.Fatalf("the node did not end within %s", d)
	}
	return runResult{}
}

func (tn *testNode) states() map[string]string {
	m := map[string]string{}
	for _, id := range tn.Status().Identities {
		m[id.Name] = id.State
	}
	return m
}

func (tn *testNode) waitState(t *testing.T, name, want string) IdentityStatus {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		for _, id := range tn.Status().Identities {
			if id.Name == name && id.State == want {
				return id
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not reach %s: %v", name, want, tn.states())
	return IdentityStatus{}
}

func (tn *testNode) hostedCtx(t *testing.T, name string) context.Context {
	t.Helper()
	tn.mu.Lock()
	h := tn.ids[name]
	tn.mu.Unlock()
	if h == nil {
		t.Fatalf("%s is not hosted", name)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ctx
}

// identityStatusDoc is POST /status on the identity's own control API, as ANet Inbox sends it.
func identityStatusDoc(t *testing.T, dl daemon.Layout) map[string]any {
	t.Helper()
	addr := daemon.LocalControlAddr(dl)
	tok, err := os.ReadFile(dl.ControlTokenPath())
	if addr == "" || err != nil {
		t.Fatalf("no control address or token for %s: %v", dl.Root, err)
	}
	token := strings.TrimSpace(string(tok))
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/status", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := localpeer.Client(token, 10*time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("/status: %d %s", resp.StatusCode, b)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// One node hosts three identities; each keeps its own control API, address, token and data lock;
// /status of each names the node and the other identities (3.5.5); the node's control address is
// written back to node.json and is what a client uses.
func TestNodeHostsThreeIdentities(t *testing.T) {
	l := testHome(t, "default", "alpha", "beta")
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}, All: true})
	if s := tn.states(); len(s) != 3 || s["default"] != StateRunning || s["alpha"] != StateRunning || s["beta"] != StateRunning {
		t.Fatalf("states %v", s)
	}
	addrs := map[string]bool{}
	for _, id := range tn.Status().Identities {
		dl := daemon.Layout{Root: id.DataDir}
		if !daemon.DataLockHeld(dl) {
			t.Errorf("%s: data lock not held", id.Name)
		}
		addrs[id.ControlAddr] = true
		doc := identityStatusDoc(t, dl)
		if doc["aid"] != id.AID || doc["aid"] == "" {
			t.Errorf("%s: /status aid %v, node says %s", id.Name, doc["aid"], id.AID)
		}
		nodeDoc, _ := doc["node"].(map[string]any)
		ids, _ := nodeDoc["identities"].([]any)
		if nodeDoc == nil || len(ids) != 3 || nodeDoc["pid"] != float64(os.Getpid()) {
			t.Errorf("%s: /status node member %v", id.Name, doc["node"])
		}
		if _, ok := doc["peer"].(map[string]any); !ok {
			t.Errorf("%s: no peer member", id.Name)
		}
		if _, ok := doc["hubs"].([]any); !ok {
			t.Errorf("%s: no hubs member: %v", id.Name, doc["hubs"])
		}
		for _, k := range []string{"version", "hub"} {
			if _, ok := doc[k]; !ok {
				t.Errorf("%s: /status lost member %s", id.Name, k)
			}
		}
	}
	if len(addrs) != 3 {
		t.Errorf("control addresses %v", addrs)
	}
	cfg, ok, err := LoadConfig(l)
	if err != nil || !ok || cfg.ControlAddr != tn.ControlAddr() || cfg.Peer.Port < 49152 {
		t.Fatalf("node.json after start: %+v %v", cfg, err)
	}
	c, err := Dial(l, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Status()
	if err != nil || st.PID != os.Getpid() || len(st.Identities) != 3 || st.Standalone {
		t.Fatalf("client status %+v %v", st, err)
	}
	for _, id := range st.Identities {
		if len(id.Panics) != 0 {
			t.Errorf("%s: panics %v", id.Name, id.Panics)
		}
	}
	// Stopping one leaves the others; it can start again.
	if _, exiting, err := c.Stop("alpha"); err != nil || exiting {
		t.Fatalf("stop alpha: %v %v", exiting, err)
	}
	if s := tn.states(); s["alpha"] != StateStopped || s["beta"] != StateRunning || s["default"] != StateRunning {
		t.Fatalf("after stop: %v", s)
	}
	if daemon.DataLockHeld(daemon.Layout{Root: l.IdentityDir("alpha")}) {
		t.Fatal("the stopped identity's data lock is still held")
	}
	if id, err := c.Start("alpha"); err != nil || id.State != StateRunning {
		t.Fatalf("start alpha again: %+v %v", id, err)
	}
	// An identity that does not exist is refused with a sentence and not created; the node
	// continues.
	if _, err := c.Start("ghost"); err == nil || !strings.Contains(err.Error(), "anet id new ghost") {
		t.Fatalf("a start of an identity without data: %v", err)
	}
	if _, err := os.Stat(l.IdentityDir("ghost")); err == nil {
		t.Fatal("the control API created an identity")
	}
	if err := c.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if r := tn.wait(t, 60*time.Second); r.code != ExitOK || r.err != nil {
		t.Fatalf("shutdown ended with %d %v", r.code, r.err)
	}
	if Running(l) {
		t.Fatal("node.lock held after the end")
	}
	for _, name := range []string{"default", "alpha", "beta"} {
		if daemon.DataLockHeld(daemon.Layout{Root: l.IdentityDir(name)}) {
			t.Errorf("%s: data lock held after the node ended", name)
		}
	}
}

// A panic in a goroutine of one identity stops that identity alone and is recorded in node status;
// the node and the other identities continue, and the identity can be started again (SR-14).
func TestPanickingIdentityStopsAlone(t *testing.T) {
	l := testHome(t, "default", "alpha", "beta")
	tn := startTestNode(t, Options{Layout: l, All: true})
	safego.Go(tn.hostedCtx(t, "alpha"), "test.boom", func() { panic("test panic in alpha") })
	id := tn.waitState(t, "alpha", StateFailed)
	if !strings.Contains(id.Reason, "test panic in alpha") || len(id.Panics) != 1 || id.Panics[0].Goroutine != "test.boom" {
		t.Fatalf("failed identity %+v", id)
	}
	if s := tn.states(); s["default"] != StateRunning || s["beta"] != StateRunning {
		t.Fatalf("others after the panic: %v", s)
	}
	select {
	case code := <-tn.exits:
		t.Fatalf("the node exited (%d) for an identity's panic", code)
	default:
	}
	// The others still answer on their control APIs; the node's API answers.
	_ = identityStatusDoc(t, daemon.Layout{Root: l.IdentityDir("beta")})
	c, err := Dial(l, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range st.Identities {
		if x.Name == "alpha" && (len(x.Panics) != 1 || x.Panics[0].Stack != "") {
			t.Errorf("node status shows %+v (a stack must not leave the node log)", x.Panics)
		}
	}
	log, _ := os.ReadFile(l.LogPath())
	if !strings.Contains(string(log), "panic in identity alpha") {
		t.Error("node.log does not record the panic")
	}
	idlog, _ := os.ReadFile(daemon.Layout{Root: l.IdentityDir("alpha")}.LogPath())
	if !strings.Contains(string(idlog), "panic") {
		t.Error("the identity's daemon.log does not record the panic")
	}
	if id, err := c.Start("alpha"); err != nil || id.State != StateRunning {
		t.Fatalf("restart after the panic: %+v %v", id, err)
	}
	// A clean stop of the restarted identity is a stop, not a failure: the earlier panic is still
	// shown, but it belongs to the earlier run.
	if _, _, err := c.Stop("alpha"); err != nil {
		t.Fatal(err)
	}
	if id := tn.waitState(t, "alpha", StateStopped); len(id.Panics) != 1 {
		t.Fatalf("after a clean stop: %+v", id)
	}
}

// A panic in a goroutine of the node layer (no identity owns it) ends the process with ExitPanic:
// it may have left a lock of the shared layer held (second review N-12 item 3).
func TestNodeLayerPanicExits(t *testing.T) {
	l := testHome(t, "default")
	tn := startTestNode(t, Options{Layout: l, All: true})
	safego.Go(tn.ctx, "node.test", func() { panic("test panic in the node layer") })
	select {
	case code := <-tn.exits:
		if code != ExitPanic {
			t.Fatalf("exit %d; want %d", code, ExitPanic)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the node layer's panic did not end the node")
	}
	log, _ := os.ReadFile(l.LogPath())
	if !strings.Contains(string(log), "PANIC in the node layer") || !strings.Contains(string(log), "node.test") {
		t.Fatalf("node.log: %s", log)
	}
	// A panic in a request of the node's control API is the node layer's as well.
	h := tn.Handler()
	func() {
		defer func() { _ = recover() }()
		safego.Run(tn.ctx, "node.control-request", func() { panic("in a request") })
	}()
	_ = h
	select {
	case code := <-tn.exits:
		if code != ExitPanic {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request's panic did not end the node")
	}
}

// The node ends with its last identity: status 0 when it was stopped on request, ExitFailed when
// a failure ended it (the service manager then starts the node again).
func TestNodeEndsWithItsLastIdentity(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		l := testHome(t, "default")
		tn := startTestNode(t, Options{Layout: l, All: true})
		c, err := Dial(l, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, exiting, err := c.Stop("default"); err != nil || !exiting {
			t.Fatalf("stop: exiting %v %v", exiting, err)
		}
		if r := tn.wait(t, 30*time.Second); r.code != ExitOK {
			t.Fatalf("code %d", r.code)
		}
		if !WaitEnded(l, 5*time.Second) {
			t.Fatal("node.lock still held")
		}
	})
	t.Run("failed", func(t *testing.T) {
		l := testHome(t, "default")
		tn := startTestNode(t, Options{Layout: l, All: true})
		safego.Go(tn.hostedCtx(t, "default"), "test.boom", func() { panic("last identity") })
		if r := tn.wait(t, 30*time.Second); r.code != ExitFailed {
			t.Fatalf("code %d; want %d", r.code, ExitFailed)
		}
	})
	t.Run("nothing to run", func(t *testing.T) {
		l := testHome(t)
		code, _ := Run(context.Background(), Options{Layout: l, All: true, Requested: []string{"default"}, exit: func(int) {}})
		if code != ExitConfig {
			t.Fatalf("a home without identities: %d; want %d (no restart)", code, ExitConfig)
		}
	})
	t.Run("config refusal", func(t *testing.T) {
		l := testHome(t, "default")
		if err := os.WriteFile(daemon.Layout{Root: l.Root}.ConfigPath(), []byte(`{"control_addr":"127.0.0.1:0","pricing":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _ := Run(context.Background(), Options{Layout: l, All: true, exit: func(int) {}})
		if code != ExitConfig {
			t.Fatalf("an identity refused for its config: %d; want %d", code, ExitConfig)
		}
	})
}

// A second node for the same home is refused while the first runs (node.lock).
func TestSecondNodeRefused(t *testing.T) {
	l := testHome(t, "default")
	_ = startTestNode(t, Options{Layout: l, All: true})
	if _, err := Run(context.Background(), Options{Layout: l, All: true}); err != ErrRunning {
		t.Fatalf("second node: %v", err)
	}
}

// A standalone node hosts exactly its data directory's identity.
func TestStandaloneNode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "raw")
	if _, _, err := daemon.EnsureLayoutInit(daemon.Layout{Root: dir}); err != nil {
		t.Fatal(err)
	}
	l := Layout{Root: dir, Standalone: true}
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"default"}})
	if _, err := os.Stat(filepath.Join(dir, "node", "node.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.StartIdentity("alpha"); err == nil {
		t.Fatal("a standalone node started a named identity")
	}
	if !tn.Status().Standalone || tn.states()["default"] != StateRunning {
		t.Fatalf("%+v", tn.Status())
	}
}

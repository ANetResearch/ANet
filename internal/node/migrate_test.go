package node

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
)

// addP2PKeys writes the removed modules.p2p keys into the identity's config.json, keeping what is there.
func addP2PKeys(t *testing.T, dl daemon.Layout, withTimeout bool) {
	t.Helper()
	if !p2pLinked {
		return
	}
	b, err := os.ReadFile(dl.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOrdered(b)
	if err != nil {
		t.Fatal(err)
	}
	// dial_timeout_ms was already refused by 0.3.9 (it can only be in the config of an identity that
	// did not start); the other three are what 0.3.9 accepted.
	p2p := json.RawMessage(`{"socket": "/run/anetpeer-test.sock", "advertise": "127.0.0.1:7000", "lan": false}`)
	if withTimeout {
		p2p = json.RawMessage(`{"socket": "/run/anetpeer-test.sock", "advertise": "127.0.0.1:7000", "lan": false, "dial_timeout_ms": 500}`)
	}
	if mods := doc.get("modules"); mods != nil && mods.obj != nil {
		err = mods.set("p2p", p2p)
	} else {
		err = doc.set("modules", map[string]any{"p2p": p2p})
	}
	if err != nil {
		t.Fatal(err)
	}
	out, err := doc.encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dl.ConfigPath(), out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// oldDaemon is an identity run the way anet 0.3.9 ran it: one daemon per identity, holding its data
// lock and serving its control API until POST /shutdown.
type oldDaemon struct {
	ended chan struct{}
}

func runOldDaemon(t *testing.T, dl daemon.Layout) *oldDaemon {
	t.Helper()
	d, err := daemon.New(dl)
	if err != nil {
		t.Fatal(err)
	}
	od := &oldDaemon{ended: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_ = d.ServeControl(ctx)
		_ = d.Close()
		close(od.ended)
	}()
	t.Cleanup(func() {
		cancel()
		<-od.ended
	})
	deadline := time.Now().Add(20 * time.Second)
	for !identityAnswers(dl) {
		if time.Now().After(deadline) {
			t.Fatal("the old daemon did not answer")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return od
}

// Migration from three 0.3.9 identities, two running and one stopped, to one node (3.5.6, 8.1):
// the running daemons are asked to stop and the node runs them; the stopped one starts because it
// was requested; every config.json loses the removed p2p keys and keeps a copy; the node directory
// is made; no identity data changes.
func TestMigrationFromThreeIdentities(t *testing.T) {
	l := testHome(t, "default", "alpha", "beta")
	keys := map[string][]byte{}
	// The keys are written after the 0.3.9 daemons started: the daemon of this build, which plays
	// them, refuses modules.p2p settings at start (0.4.0), and the migration reads the file.
	oldDefault := runOldDaemon(t, daemon.Layout{Root: l.IdentityDir("default")})
	oldAlpha := runOldDaemon(t, daemon.Layout{Root: l.IdentityDir("alpha")})
	for _, name := range []string{"default", "alpha", "beta"} {
		dl := daemon.Layout{Root: l.IdentityDir(name)}
		addP2PKeys(t, dl, name == "beta")
	}
	for _, name := range []string{"default", "alpha", "beta"} {
		keys[name] = identityFiles(t, daemon.Layout{Root: l.IdentityDir(name)})
	}
	tn := startTestNode(t, Options{Layout: l, Requested: []string{"beta"}})
	// The node starts an identity once the old daemon released its data lock; the old daemon's
	// goroutine closes ended just after (Close returns), so it is given a moment.
	for _, od := range []*oldDaemon{oldDefault, oldAlpha} {
		select {
		case <-od.ended:
		case <-time.After(10 * time.Second):
			t.Fatal("an old daemon still runs after the node started")
		}
	}
	if s := tn.states(); len(s) != 3 || s["default"] != StateRunning || s["alpha"] != StateRunning || s["beta"] != StateRunning {
		t.Fatalf("after migration: %v", s)
	}
	for _, name := range []string{"default", "alpha", "beta"} {
		dl := daemon.Layout{Root: l.IdentityDir(name)}
		cfg, _ := os.ReadFile(dl.ConfigPath())
		if bytes.Contains(cfg, []byte("dial_timeout_ms")) || bytes.Contains(cfg, []byte("advertise")) || bytes.Contains(cfg, []byte("socket")) {
			t.Errorf("%s: config.json keeps the removed keys:\n%s", name, cfg)
		}
		if v03, err := os.ReadFile(dl.ConfigPath() + ".v03"); p2pLinked && (err != nil || !bytes.Contains(v03, []byte("advertise"))) {
			t.Errorf("%s: config.json.v03: %v", name, err)
		}
		if !sameIdentityFiles(t, dl, keys[name]) {
			t.Errorf("%s: identity data changed by the migration", name)
		}
	}
	for _, p := range []string{l.ConfigPath(), l.TokenPath(), l.PeerKeyPath(), l.LockPath(), l.LogPath()} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("node directory: %v", err)
		}
	}
	log, _ := os.ReadFile(l.LogPath())
	for _, want := range []string{"the daemon that was running default stopped", "the daemon that was running alpha stopped"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("node.log lacks %q:\n%s", want, log)
		}
	}
	// A second start migrates nothing more: same files, no second copy.
	if err := tnShutdown(t, tn); err != nil {
		t.Fatal(err)
	}
	v03, _ := os.ReadFile(daemon.Layout{Root: l.IdentityDir("alpha")}.ConfigPath() + ".v03")
	tn2 := startTestNode(t, Options{Layout: l, All: true})
	if s := tn2.states(); len(s) != 3 {
		t.Fatalf("second start: %v", s)
	}
	again, _ := os.ReadFile(daemon.Layout{Root: l.IdentityDir("alpha")}.ConfigPath() + ".v03")
	if p2pLinked && (len(v03) == 0 || !bytes.Equal(v03, again)) {
		t.Fatal("config.json.v03 rewritten")
	}
}

func tnShutdown(t *testing.T, tn *testNode) error {
	t.Helper()
	c, err := Dial(tn.l, 10*time.Second)
	if err != nil {
		return err
	}
	if err := c.Shutdown(); err != nil {
		return err
	}
	tn.wait(t, 60*time.Second)
	return nil
}

// identityFileNames are files the migration must not touch: the KEL (with the identity's keys)
// and the control token that ANet Inbox and ANet Local read. (enc_keys.cbor and mbox.key change
// at a daemon's start by their own epoch rules, migration or not.)
var identityFileNames = []string{"identity.kel", "control_token.txt"}

// identityFiles is the identity's KEL and control token as one byte string, of the files that
// exist now.
func identityFiles(t *testing.T, dl daemon.Layout) []byte {
	t.Helper()
	var all []byte
	for _, f := range identityFileNames {
		if b, err := os.ReadFile(filepath.Join(dl.Root, f)); err == nil {
			all = append(append(all, f...), b...)
		}
	}
	if len(all) == 0 {
		t.Fatalf("no identity files under %s", dl.Root)
	}
	return all
}

// sameIdentityFiles reports that the files in before are unchanged.
func sameIdentityFiles(t *testing.T, dl daemon.Layout, before []byte) bool {
	t.Helper()
	var now []byte
	for _, f := range identityFileNames {
		if !bytes.Contains(before, []byte(f)) {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(dl.Root, f))
		now = append(append(now, f...), b...)
	}
	return bytes.Equal(now, before)
}

// The migration with the anet 0.3.9 binary itself (8.1, D1 acceptance): ANET_TEST_V039_BIN names
// an anet 0.3.9 executable built from the 0.3.9 release; `anet up` of that binary runs two of three
// identities of a temporary home, and the node takes them over.
func TestMigrationFromAnet039Binary(t *testing.T) {
	bin := os.Getenv("ANET_TEST_V039_BIN")
	if bin == "" {
		t.Skip("set ANET_TEST_V039_BIN to an anet 0.3.9 executable")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	run := filepath.Join(root, "run")
	for _, d := range []string{home, run} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	anetHome := filepath.Join(home, ".anet")
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "ANET_HOME=" + anetHome, "XDG_RUNTIME_DIR=" + run,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "XDG_CACHE_HOME=" + filepath.Join(home, ".cache"), "ANET_LANG=en"}
	old := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env, cmd.Dir = env, root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("anet 0.3.9 %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		cmd := exec.Command(bin, "--id", "default", "stop", "--all")
		cmd.Env, cmd.Dir = env, root
		_ = cmd.Run()
	})
	old("--id", "default", "up")
	old("--id", "default", "id", "new", "alpha")
	old("--id", "default", "id", "new", "beta")
	old("--id", "default", "stop", "beta")
	l := Layout{Root: anetHome}
	for _, name := range []string{"default", "alpha", "beta"} {
		addP2PKeysOffline(t, daemon.Layout{Root: l.IdentityDir(name)})
	}
	if !daemon.DataLockHeld(daemon.Layout{Root: l.IdentityDir("alpha")}) || daemon.DataLockHeld(daemon.Layout{Root: l.IdentityDir("beta")}) {
		t.Fatal("anet 0.3.9 did not leave default and alpha running and beta stopped")
	}
	tn := startTestNode(t, Options{Layout: l, All: true})
	if s := tn.states(); len(s) != 3 || s["default"] != StateRunning || s["alpha"] != StateRunning || s["beta"] != StateRunning {
		t.Fatalf("after migration from anet 0.3.9: %v", s)
	}
	for _, name := range []string{"default", "alpha", "beta"} {
		dl := daemon.Layout{Root: l.IdentityDir(name)}
		_ = identityStatusDoc(t, dl)
		if _, err := os.Stat(dl.ConfigPath() + ".v03"); p2pLinked && err != nil {
			t.Errorf("%s: no config.json.v03", name)
		}
	}
	log, _ := os.ReadFile(l.LogPath())
	if strings.Count(string(log), "the daemon that was running") != 2 {
		t.Errorf("node.log:\n%s", log)
	}
}

// addP2PKeysOffline adds the removed p2p keys to an identity's config.json while its 0.3.9 daemon
// may run (it reads config.json at start only).
func addP2PKeysOffline(t *testing.T, dl daemon.Layout) { addP2PKeys(t, dl, false) }

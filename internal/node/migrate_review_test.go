package node

// migrate_review_test.go: finding F-4 of the security review of D1.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/daemon"
)

// writeP2PKeys gives dl's config.json the 0.3.x modules.p2p keys that 0.4.0 drops (whether or not
// the p2p module is linked: the migration edits the JSON).
func writeP2PKeys(t *testing.T, dl daemon.Layout) []byte {
	t.Helper()
	b, err := os.ReadFile(dl.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOrdered(b)
	if err != nil {
		t.Fatal(err)
	}
	p2p := json.RawMessage(`{"socket": "/run/anetpeer-test.sock", "advertise": "127.0.0.1:7000", "lan": false}`)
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
	return out
}

// F-4: an identity whose data lock is held by a process that does not stop keeps its config.json
// as it is (and gets no config.json.v03); the next identity is migrated as before.
func TestMigrationLeavesTheConfigOfAnUnstoppedDaemon(t *testing.T) {
	l := testHome(t, "default", "alpha")
	held := daemon.Layout{Root: l.IdentityDir("alpha")}
	free := daemon.Layout{Root: l.IdentityDir("default")}
	heldBefore := writeP2PKeys(t, held)
	writeP2PKeys(t, free)
	// No control API answers for alpha: the stop fails, the lock stays held.
	_ = os.Remove(held.ControlTokenPath())
	lock, err := daemon.AcquireDataLock(held)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	var lines []string
	running := migrateIdentities(l, func(f string, a ...any) { lines = append(lines, f) })
	if len(running) != 0 {
		t.Fatalf("reported as stopped: %v", running)
	}
	after, _ := os.ReadFile(held.ConfigPath())
	if !bytes.Equal(after, heldBefore) {
		t.Fatalf("config.json of an identity held by a running process was rewritten:\n%s", after)
	}
	if _, err := os.Stat(held.ConfigPath() + ".v03"); err == nil {
		t.Fatal("a config.json.v03 was written for the held identity")
	}
	if b, _ := os.ReadFile(free.ConfigPath()); hasRemovedP2PKeys(b) {
		t.Fatalf("the free identity was not migrated:\n%s", b)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "config.json is not changed") {
		t.Fatalf("log lines %q", lines)
	}
}

// F-4: a config.json that is a symbolic link is not replaced by a regular file.
func TestMigrationLeavesASymlinkedConfig(t *testing.T) {
	l := testHome(t, "default")
	dl := daemon.Layout{Root: l.IdentityDir("default")}
	before := writeP2PKeys(t, dl)
	target := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(target, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dl.ConfigPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dl.ConfigPath()); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if changed, err := dropRemovedP2PKeys(dl); changed || err == nil {
		t.Fatalf("a symbolic link was migrated: %v %v", changed, err)
	}
	fi, err := os.Lstat(dl.ConfigPath())
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config.json is no longer a symbolic link: %v", err)
	}
	if b, _ := os.ReadFile(target); !bytes.Equal(b, before) {
		t.Fatal("the link's target changed")
	}
}

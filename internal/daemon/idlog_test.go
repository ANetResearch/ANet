package daemon

import (
	"log"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/idlog"
	"github.com/ANetResearch/ANetCore/identity"
)

// Options.Logger is the identity's log (security review F-2): the daemon writes its own lines to
// it, and the context its modules are started with carries it (internal/idlog), so that in a node
// no identity's lines reach the process's standard logger. Without it, the standard logger.
func TestDaemonWritesToItsIdentityLogger(t *testing.T) {
	root := t.TempDir()
	writeTestConfig(t, root, map[string]any{"control_addr": "127.0.0.1:0",
		"modules": map[string]any{"lifecycle_rec": map[string]any{"id": "idlog"}}})
	self, err := identity.InceptAgent(uint64(time.Now().UnixMilli()))
	if err != nil {
		t.Fatal(err)
	}
	if err := saveIdentity(NewLayout(root), self); err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	lg := log.New(&buf, "", 0)
	d, err := NewWithOptions(NewLayout(root), Options{Logger: lg})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.logger() != lg || idlog.From(d.ctx) != lg {
		t.Fatal("the daemon does not use the logger it was given")
	}
	// The key ring's lines (an overwrite that failed names a key file) are the identity's too.
	d.mu.Lock()
	ring := d.enc
	d.mu.Unlock()
	if ring == nil || ring.logger() != lg {
		t.Fatal("the key ring does not use the identity's logger")
	}
	if !strings.Contains(buf.String(), "modules compiled in") {
		t.Fatalf("the daemon's own lines are not in its logger: %q", buf.String())
	}
	v, ok := recModules.Load("idlog")
	if !ok {
		t.Fatal("the test module did not start")
	}
	m := v.(*recModule)
	m.mu.Lock()
	sctx := m.startCtx
	m.mu.Unlock()
	if idlog.From(sctx) != lg {
		t.Fatal("the module's start context does not carry the identity's logger")
	}
	var none *Daemon
	if none.logger() != log.Default() {
		t.Fatal("no daemon, no logger: the standard logger")
	}
}

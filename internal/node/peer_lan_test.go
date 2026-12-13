package node

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// setP2P gives dl's config.json the 0.3.x object modules.p2p.
func setP2P(t *testing.T, dl daemon.Layout, p2p string) {
	t.Helper()
	b, err := os.ReadFile(dl.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOrdered(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.set("modules", map[string]any{"p2p": json.RawMessage(p2p)}); err != nil {
		t.Fatal(err)
	}
	out, _ := doc.encode()
	if err := os.WriteFile(dl.ConfigPath(), out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func nodePeerLANIn(t *testing.T, l Layout) bool {
	t.Helper()
	cfg, ok, err := LoadConfig(l)
	if err != nil || !ok {
		t.Fatalf("node.json: ok %v err %v", ok, err)
	}
	return cfg.Peer.LAN
}

// 3.5.6 step 2 with the SI-5 move: an identity's modules.p2p.lan true becomes node.json peer.lan
// true before config.json loses the key; idempotent; without a node.json config.json is left.
func TestMigrationMovesP2PLANToPeerLAN(t *testing.T) {
	l := testHome(t, "default", "alpha")
	alpha := daemon.Layout{Root: l.IdentityDir("alpha")}
	setP2P(t, alpha, `{"socket": "/run/anetpeer.sock", "lan": true}`)
	// No node.json yet: nothing is lost, config.json keeps the key for the next start.
	var lines []string
	logf := func(f string, a ...any) { lines = append(lines, f) }
	migrateIdentities(l, logf)
	if !p2pLANOn(alpha) {
		t.Fatal("config.json lost modules.p2p.lan without node.json peer.lan")
	}
	if !strings.Contains(strings.Join(lines, "\n"), "could not be set") {
		t.Fatalf("log %q", lines)
	}
	if err := os.MkdirAll(l.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigDefault(l); err != nil {
		t.Fatal(err)
	}
	if nodePeerLANIn(t, l) {
		t.Fatal("default node.json has peer.lan true")
	}
	lines = nil
	migrateIdentities(l, logf)
	if !nodePeerLANIn(t, l) {
		t.Fatal("node.json peer.lan not set")
	}
	if b, _ := os.ReadFile(alpha.ConfigPath()); hasRemovedP2PKeys(b) || strings.Contains(string(b), "p2p") {
		t.Fatalf("config.json keeps modules.p2p:\n%s", b)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "peer.lan is now true") {
		t.Fatalf("log %q", lines)
	}
	// The written node.json still parses with every other member as before.
	cfg, _, _ := LoadConfig(l)
	if cfg.ControlAddr != DefaultConfig().ControlAddr || !cfg.Peer.Enabled {
		t.Fatalf("node.json changed otherwise: %+v", cfg)
	}
	lines = nil
	migrateIdentities(l, logf)
	if len(lines) != 0 {
		t.Fatalf("second run logged %q", lines)
	}
	// lan false moves nothing.
	def := daemon.Layout{Root: l.IdentityDir("default")}
	setP2P(t, def, `{"socket": "/s", "lan": false}`)
	b, _ := os.ReadFile(l.ConfigPath())
	_ = os.WriteFile(l.ConfigPath(), []byte(strings.Replace(string(b), `"lan": true`, `"lan": false`, 1)), 0o600)
	migrateIdentities(l, logf)
	if nodePeerLANIn(t, l) {
		t.Fatal("modules.p2p.lan false set peer.lan")
	}
}

// The SI-5 value peer.lan (daemon.ReadPolicy, anet doctor) is node.json peer.lan of the identity's
// node.
func TestSI5PeerLANReadsNodeJSON(t *testing.T) {
	l := testHome(t, "default", "alpha")
	t.Setenv("ANET_HOME", l.Root)
	if err := os.MkdirAll(l.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "alpha"} {
		st, err := daemon.ReadPolicy(daemon.Layout{Root: l.IdentityDir(name)})
		if err != nil || st.PeerLAN {
			t.Fatalf("%s without node.json: %v %v", name, st.PeerLAN, err)
		}
	}
	if err := os.WriteFile(l.ConfigPath(), []byte(`{"peer":{"lan":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "alpha"} {
		st, _ := daemon.ReadPolicy(daemon.Layout{Root: l.IdentityDir(name)})
		values, changed := st.SI5()
		if values["peer.lan"] != true || len(changed) != 1 || changed[0] != "peer.lan" {
			t.Fatalf("%s: peer.lan %v, changed %v", name, values["peer.lan"], changed)
		}
	}
	// A refused node.json reads as false.
	_ = os.WriteFile(l.ConfigPath(), []byte(`{"peer":{"lan":true,"x":1}}`), 0o600)
	if st, _ := daemon.ReadPolicy(daemon.Layout{Root: l.IdentityDir("alpha")}); st.PeerLAN {
		t.Fatal("refused node.json read as peer.lan true")
	}
}

// lanStack records the configuration the endpoint starts with.
type lanStack struct {
	stubPeerStack
	cfg nodesvc.PeerConfig
}

func (s *lanStack) Start(ctx context.Context, cfg nodesvc.PeerConfig) error {
	s.cfg = cfg
	return s.stubPeerStack.Start(ctx, cfg)
}

// The first start of the node moves modules.p2p.lan and starts the endpoint with LAN on.
func TestNodeStartsEndpointWithMovedLAN(t *testing.T) {
	l := testHome(t, "default")
	setP2P(t, daemon.Layout{Root: l.IdentityDir("default")}, `{"socket": "/s", "lan": true}`)
	st := &lanStack{stubPeerStack: stubPeerStack{started: make(chan struct{})}}
	startTestNode(t, Options{Layout: l, Requested: []string{"default"}, Peer: st})
	<-st.started
	if !st.cfg.LAN {
		t.Fatal("the endpoint started without LAN after the move")
	}
	if !nodePeerLANIn(t, l) {
		t.Fatal("node.json peer.lan not written")
	}
}

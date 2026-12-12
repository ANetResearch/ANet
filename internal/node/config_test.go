package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/daemon"
)

func TestConfigDefaults(t *testing.T) {
	l := Layout{Root: t.TempDir()}
	cfg, ok, err := LoadConfig(l)
	if err != nil || ok {
		t.Fatalf("missing node.json: %v %v", ok, err)
	}
	if cfg.ControlAddr != "127.0.0.1:39810" || !cfg.Identities.All || !cfg.Push.Enabled || !cfg.Peer.Enabled ||
		!cfg.Peer.IPv6 || cfg.Peer.LAN || cfg.Peer.PortMap || cfg.Peer.PeerRelay || cfg.Peer.Port != 0 ||
		cfg.Peer.RelayMaxEnvelope != 8<<20 || cfg.Format != "anet-node/1" {
		t.Fatalf("defaults %+v", cfg)
	}
	// The file the node writes is the document of 3.5.3, and reads back as the defaults.
	if err := ensureDir(l); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigDefault(l); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(l.ConfigPath())
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil || doc["identities"] != "all" {
		t.Fatalf("written: %s", b)
	}
	got, ok, err := LoadConfig(l)
	if err != nil || !ok || got.ControlAddr != cfg.ControlAddr || got.Peer != cfg.Peer {
		t.Fatalf("read back %+v %v %v", got, ok, err)
	}
}

func TestConfigRefusesUnknownKeysOneSentenceEach(t *testing.T) {
	_, err := ParseConfig("node.json", []byte(`{"format":"anet-node/1","isolate":true,"peer":{"enabled":true,"nat":1},"hubs":{"prefer":[],"seed":"x"}}`))
	var cr *ConfigRefusal
	if !errors.As(err, &cr) || len(cr.Sentences) != 3 {
		t.Fatalf("refusal %v", err)
	}
	for _, want := range []string{`"isolate"`, `"peer.nat"`, `"hubs.seed"`} {
		if !strings.Contains(strings.Join(cr.Sentences, " "), want) {
			t.Errorf("no sentence names %s: %v", want, cr.Sentences)
		}
	}
	for name, doc := range map[string]string{
		"not an object":       `[1]`,
		"bad json":            `{"format":`,
		"wrong format":        `{"format":"anet-node/2"}`,
		"lan address":         `{"control_addr":"0.0.0.0:39810"}`,
		"host name":           `{"control_addr":"node.example:39810"}`,
		"no port":             `{"control_addr":"127.0.0.1"}`,
		"identities word":     `{"identities":"some"}`,
		"identities bad name": `{"identities":["ok","../x"]}`,
		"identities twice":    `{"identities":["a","a"]}`,
		"prefer http":         `{"hubs":{"prefer":["http://hub.example"]}}`,
		"exclude path":        `{"hubs":{"exclude":["https://hub.example/api"]}}`,
		"port type":           `{"peer":{"port":"1"}}`,
		"port range":          `{"peer":{"port":70000}}`,
		"envelope zero":       `{"peer":{"relay_max_envelope":0}}`,
		"envelope too big":    `{"peer":{"relay_max_envelope":200000000}}`,
		"push not object":     `{"push":true}`,
		"duplicate key":       `{"format":"anet-node/1","format":"anet-node/1"}`,
	} {
		if _, err := ParseConfig("node.json", []byte(doc)); !errors.As(err, &cr) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	cfg, err := ParseConfig("node.json", []byte(`{"identities":["default","coder"],"peer":{"enabled":false}}`))
	if err != nil || cfg.Identities.All || !cfg.Identities.Includes("coder") || cfg.Identities.Includes("other") || cfg.Peer.Enabled || !cfg.Peer.IPv6 {
		t.Fatalf("partial file: %+v %v", cfg, err)
	}
}

// writeBack changes control_addr and peer.port and nothing else: order, other members and their
// spelling stay as the operator wrote them.
func TestConfigWriteBackKeepsTheRest(t *testing.T) {
	l := Layout{Root: t.TempDir()}
	if err := ensureDir(l); err != nil {
		t.Fatal(err)
	}
	orig := `{
  "peer": {"enabled": false, "relay_max_envelope": 1048576, "port": 0},
  "format": "anet-node/1",
  "control_addr": "127.0.0.1:39810",
  "hubs": {"prefer": ["https://hub2.example"], "exclude": []}
}`
	if err := os.WriteFile(l.ConfigPath(), []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeBack(l, "127.0.0.1:39805", 50123); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(l.ConfigPath())
	s := string(b)
	if strings.Index(s, `"peer"`) > strings.Index(s, `"format"`) || !strings.Contains(s, `"relay_max_envelope": 1048576`) ||
		!strings.Contains(s, `"control_addr": "127.0.0.1:39805"`) || !strings.Contains(s, `"port": 50123`) ||
		!strings.Contains(s, `"https://hub2.example"`) {
		t.Fatalf("written back:\n%s", s)
	}
	cfg, ok, err := LoadConfig(l)
	if err != nil || !ok || cfg.ControlAddr != "127.0.0.1:39805" || cfg.Peer.Port != 50123 || cfg.Peer.Enabled {
		t.Fatalf("%+v %v", cfg, err)
	}
	if fi, _ := os.Stat(l.ConfigPath()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

// Migration step 2 (3.5.6): only the four removed modules.p2p keys go; config.json keeps everything
// else, the sections ANet Local and ANet Inbox edit included; the old file is kept once as
// config.json.v03.
func TestDropRemovedP2PKeys(t *testing.T) {
	dl := daemon.Layout{Root: t.TempDir()}
	orig := `{
  "control_addr": "127.0.0.1:39811",
  "hub_url": "https://hub.example",
  "modules": {
    "service": {"capabilities": [{"id": "echo", "url": "unix:/tmp/s.sock?x=1&y=<2>"}]},
    "p2p": {"socket": "/run/anetpeer.sock", "advertise": "1.2.3.4:7000", "lan": true, "dial_timeout_ms": 500, "keep": 1.50}
  },
  "inbound": {"public_capabilities": ["echo"]},
  "big": 12345678901234567890
}`
	if err := os.WriteFile(dl.ConfigPath(), []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := dropRemovedP2PKeys(dl)
	if err != nil || !changed {
		t.Fatalf("changed %v err %v", changed, err)
	}
	b, _ := os.ReadFile(dl.ConfigPath())
	s := string(b)
	for _, gone := range []string{"socket", "advertise", `"lan"`, "dial_timeout_ms"} {
		if strings.Contains(s, gone) {
			t.Errorf("%s still in config.json:\n%s", gone, s)
		}
	}
	for _, kept := range []string{`"keep": 1.50`, `12345678901234567890`, `"unix:/tmp/s.sock?x=1&y=<2>"`, `"public_capabilities"`, `"hub_url": "https://hub.example"`} {
		if !strings.Contains(s, kept) {
			t.Errorf("%s lost:\n%s", kept, s)
		}
	}
	if strings.Index(s, `"control_addr"`) > strings.Index(s, `"modules"`) || strings.Index(s, `"modules"`) > strings.Index(s, `"inbound"`) {
		t.Errorf("order changed:\n%s", s)
	}
	if v, err := os.ReadFile(dl.ConfigPath() + ".v03"); err != nil || string(v) != orig {
		t.Fatalf("config.json.v03: %v", err)
	}
	// A modules.p2p that held only removed keys goes with them.
	only := daemon.Layout{Root: t.TempDir()}
	_ = os.WriteFile(only.ConfigPath(), []byte(`{"modules":{"service":{},"p2p":{"socket":"/s","lan":false}}}`), 0o600)
	if changed, err := dropRemovedP2PKeys(only); !changed || err != nil {
		t.Fatalf("only removed keys: %v %v", changed, err)
	}
	if b, _ := os.ReadFile(only.ConfigPath()); strings.Contains(string(b), "p2p") || !strings.Contains(string(b), `"service"`) {
		t.Fatalf("only removed keys:\n%s", b)
	}
	// Idempotent; the first copy is kept.
	if changed, err := dropRemovedP2PKeys(dl); changed || err != nil {
		t.Fatalf("second run: %v %v", changed, err)
	}
	// A file without the keys, a missing file and a file that is not JSON are left alone.
	other := daemon.Layout{Root: t.TempDir()}
	_ = os.WriteFile(other.ConfigPath(), []byte(`{"modules":{"p2p":{"enabled":true}}}`), 0o600)
	if changed, err := dropRemovedP2PKeys(other); changed || err != nil {
		t.Fatalf("no keys: %v %v", changed, err)
	}
	if _, err := os.Stat(other.ConfigPath() + ".v03"); err == nil {
		t.Fatal("a copy without a change")
	}
	bad := daemon.Layout{Root: t.TempDir()}
	_ = os.WriteFile(bad.ConfigPath(), []byte(`{"modules":`), 0o600)
	if changed, err := dropRemovedP2PKeys(bad); changed || err != nil {
		t.Fatalf("not JSON: %v %v", changed, err)
	}
	if changed, err := dropRemovedP2PKeys(daemon.Layout{Root: filepath.Join(t.TempDir(), "none")}); changed || err != nil {
		t.Fatalf("missing: %v %v", changed, err)
	}
}

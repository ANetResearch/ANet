package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ANetResearch/ANetCore/coredet/coredettest"

	"github.com/ANetResearch/ANet/internal/daemon"
)

// PEERKEY-1 (connectivity v2, Appendix A): {1: 1, 2: SHA-256("anet-golden/v017/PEERCRED-1/endpoint"),
// 3: 1767225600000}, 48 bytes.
const peerKey1Hex = "a30101025820fcf0802e6deb684a697cd3fc8fa6d84479c13e768cb4b7a0d637f21f75963d35031b0000019b76daa800"

func TestPeerKeyVector(t *testing.T) {
	seed := sha256.Sum256([]byte("anet-golden/v017/PEERCRED-1/endpoint"))
	got, err := encodePeerKey(seed[:], 1767225600000)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got) != peerKey1Hex || len(got) != 48 {
		t.Fatalf("PEERKEY-1:\n got %x\nwant %s", got, peerKey1Hex)
	}
	want, _ := hex.DecodeString(peerKey1Hex)
	k, created, err := decodePeerKey(want)
	if err != nil || created != 1767225600000 || !bytes.Equal(k.Seed(), seed[:]) {
		t.Fatalf("decode: %v %d", err, created)
	}
	for name, b := range map[string][]byte{
		"version 2":       mustHex(t, strings.Replace(peerKey1Hex, "a30101", "a30102", 1)),
		"short seed":      mustHex(t, "a3010102581f"+strings.Repeat("00", 31)+"031b0000019b76daa800"),
		"extra key":       mustHex(t, "a4"+peerKey1Hex[2:]+"0400"),
		"not canonical":   mustHex(t, "a30101025820"+hex.EncodeToString(seed[:])+"031b0000000000000001"), // 1 in 8 bytes
		"empty":           nil,
		"trailing byte":   append(append([]byte(nil), want...), 0),
		"undefined value": mustHex(t, "a30101025820"+hex.EncodeToString(seed[:])+"03f7"),
	} {
		if _, _, err := decodePeerKey(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestEveryStrictDecoderRefusesNullAndUndefined (core CORE-E4, revision 7): every type this package
// decodes with coredet.UnmarshalStrict refuses f6 (null) and 81 f7 (a list holding undefined).
func TestEveryStrictDecoderRefusesNullAndUndefined(t *testing.T) {
	probs, err := coredettest.Check(".", map[string]func() any{
		"decodePeerKey &f": func() any { return new(peerKeyFile) },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range probs {
		t.Error(p)
	}
}

func TestNodeDirectoryFiles(t *testing.T) {
	l := Layout{Root: t.TempDir()}
	if err := ensureDir(l); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigDefault(l); err != nil {
		t.Fatal(err)
	}
	if err := ensureToken(l); err != nil {
		t.Fatal(err)
	}
	k1, err := ensurePeerKey(l)
	if err != nil {
		t.Fatal(err)
	}
	tok1, _ := ReadToken(l)
	// Idempotent: a second run keeps the token and the key (3.5.6, resumed after a crash).
	if err := ensureToken(l); err != nil {
		t.Fatal(err)
	}
	k2, err := ensurePeerKey(l)
	if err != nil || !k1.Equal(k2) {
		t.Fatalf("the peer key changed: %v", err)
	}
	if tok2, _ := ReadToken(l); tok2 != tok1 || len(tok1) != 48 {
		t.Fatalf("token %q then %q", tok1, tok2)
	}
	for _, p := range []string{l.ConfigPath(), l.TokenPath(), l.PeerKeyPath()} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v; want 0600", filepath.Base(p), fi.Mode(), err)
		}
	}
	if fi, _ := os.Stat(l.Dir()); fi.Mode().Perm() != 0o700 {
		t.Errorf("node directory mode %v", fi.Mode())
	}
	if len(k1) != ed25519.PrivateKeySize {
		t.Fatal("key size")
	}
	// A damaged key file is reported, not replaced (it is the node's device key).
	_ = os.WriteFile(l.PeerKeyPath(), []byte{0xa0}, 0o600)
	if _, err := ensurePeerKey(l); err == nil {
		t.Fatal("a damaged peer.key was accepted")
	}
	_ = os.Remove(l.TokenPath())
	if _, err := ReadToken(l); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadToken without a file: %v", err)
	}
}

func TestForDataDir(t *testing.T) {
	home := os.Getenv("ANET_HOME")
	for dir, want := range map[string]struct {
		root       string
		standalone bool
		name       string
	}{
		home:                                  {home, false, "default"},
		home + "/":                            {home, false, "default"},
		filepath.Join(home, "ids", "alpha"):   {home, false, "alpha"},
		filepath.Join(home, "ids", "default"): {filepath.Join(home, "ids", "default"), true, "default"},
		filepath.Join(home, "elsewhere"):      {filepath.Join(home, "elsewhere"), true, "default"},
		"/var/lib/anet-test":                  {"/var/lib/anet-test", true, "default"},
	} {
		l, name := ForDataDir(dir)
		if l.Standalone != want.standalone || name != want.name || (!l.Standalone && l.Root != want.root) {
			t.Errorf("ForDataDir(%s) = %+v %q; want %+v", dir, l, name, want)
		}
	}
	// A symbolic link to the home is the home (ANet Inbox compares resolved paths too).
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "anet-link")
	if err := os.Symlink(home, link); err != nil {
		t.Skip(err)
	}
	if l, name := ForDataDir(link); l.Standalone || name != "default" {
		t.Errorf("a link to the home is %+v %q", l, name)
	}
	// A standalone layout hosts one identity, in its root.
	sl := Layout{Root: "/x", Standalone: true}
	if c := sl.Candidates(); len(c) != 1 || c[0].Dir != "/x" {
		t.Errorf("standalone candidates %v", c)
	}
	_ = daemon.Layout{}
}

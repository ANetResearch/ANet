package peerlink

// localfile_test.go: paths.cbor and admit.cbor against their ANetCore registry entries
// (PeerPathFile, PeerPath, PeerAdmitFile, PeerAdmission; wire/registry.json v0.17.3; tokenplan.cbor's
// PeerTokenPlanFile is checked in tokenplan_test.go) and the read
// rules of connectivity v2 4.3.2 "Node files" and 4.4.2 step 5: sorted unique entries on write,
// rtt_ms always written and optional on read, a damaged file reads as empty, a damaged entry is
// ignored, a duplicate takes the later entry, mode 0600.

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/ANetResearch/ANetCore/seal"
	"github.com/ANetResearch/ANetCore/wire"
	"github.com/fxamacker/cbor/v2"
)

// checkRegistered checks the CoreDet bytes b against registry object name: closed keys, required
// keys present, values of the registered type and size, arrays of <X> item by item; and, for the
// listed key whose items name an entry key, strictly increasing order of that key.
func checkRegistered(t *testing.T, r *wire.Registry, name string, b []byte) {
	t.Helper()
	if err := checkObject(r, name, b); err != nil {
		t.Fatal(err)
	}
}

func checkObject(r *wire.Registry, name string, b []byte) error {
	o := r.Object(name)
	if o == nil {
		return fmt.Errorf("object %s is not registered", name)
	}
	var m map[uint64]cbor.RawMessage
	if err := coredet.UnmarshalStrict(b, &m); err != nil || m == nil {
		return fmt.Errorf("%s: not a CoreDet map: %v", name, err)
	}
	for _, k := range o.ActiveKeys() {
		if _, ok := m[uint64(k.N)]; !ok && k.Req == "must" {
			return fmt.Errorf("%s: required key %d (%s) missing", name, k.N, k.Name)
		}
	}
	for n, raw := range m {
		k := o.Key(int(n))
		if k == nil || k.Status != wire.StatusActive {
			return fmt.Errorf("%s: key %d is outside the closed key space", name, n)
		}
		switch {
		case k.Type == "uint":
			var v uint64
			if coredet.UnmarshalStrict(raw, &v) != nil {
				return fmt.Errorf("%s.%s: not a uint", name, k.Name)
			}
		case k.Type == "tstr":
			var v string
			if coredet.UnmarshalStrict(raw, &v) != nil || v == "" {
				return fmt.Errorf("%s.%s: not a non-empty tstr", name, k.Name)
			}
		case k.Type == "bstr":
			var v []byte
			if coredet.UnmarshalStrict(raw, &v) != nil || (k.Size != 0 && len(v) != k.Size) {
				return fmt.Errorf("%s.%s: not a bstr of size %d", name, k.Name, k.Size)
			}
		case strings.HasPrefix(k.Type, "[<") && strings.HasSuffix(k.Type, ">]"):
			var items []cbor.RawMessage
			if coredet.UnmarshalStrict(raw, &items) != nil {
				return fmt.Errorf("%s.%s: not an array", name, k.Name)
			}
			var prev []byte
			for i, it := range items {
				if err := checkObject(r, k.Type[2:len(k.Type)-2], it); err != nil {
					return fmt.Errorf("%s.%s[%d]: %w", name, k.Name, i, err)
				}
				// Entries in strictly increasing bytewise order of their key 1.
				var e map[uint64]cbor.RawMessage
				_ = coredet.UnmarshalStrict(it, &e)
				if prev != nil && bytes.Compare(prev, e[1]) >= 0 {
					return fmt.Errorf("%s.%s[%d]: not in strictly increasing order", name, k.Name, i)
				}
				prev = e[1]
			}
		default:
			return fmt.Errorf("%s.%s: type %q not handled", name, k.Name, k.Type)
		}
	}
	return nil
}

func TestPathFileMatchesRegistry(t *testing.T) {
	r, err := wire.Load()
	if err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1767225600000)
	c := newPathCache("", now)
	a := netip.MustParseAddrPort("8.8.8.8:4000")
	for _, b := range []byte{9, 3, 7} {
		c.note(EndpointID{b}, a, 0, now) // rtt 0 is still written
	}
	c.note(EndpointID{3}, netip.MustParseAddrPort("[2400::1]:9"), 12*time.Millisecond, now)
	b, err := c.encode(now)
	if err != nil {
		t.Fatal(err)
	}
	checkRegistered(t, r, "PeerPathFile", b)
	var f struct {
		V     uint64                       `cbor:"1,keyasint"`
		Paths []map[uint64]cbor.RawMessage `cbor:"2,keyasint"`
	}
	if err := coredet.UnmarshalStrict(b, &f); err != nil || len(f.Paths) != 3 {
		t.Fatalf("%v %d entries", err, len(f.Paths))
	}
	for _, e := range f.Paths {
		if _, ok := e[4]; !ok {
			t.Fatal("rtt_ms not written")
		}
	}
}

func TestAdmitFileMatchesRegistry(t *testing.T) {
	r, err := wire.Load()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := NewTokenClient(TokenConfig{Dir: dir})
	c.load()
	ep := make([]byte, ed25519.PublicKeySize)
	c.admit[aidC] = &admission{Endpoint: ep, Exp: 3600000, TS: 1}
	c.admit[aidA] = &admission{Endpoint: ep, Exp: 7200000, TS: 2}
	c.saveAdmitLocked()
	b, err := os.ReadFile(filepath.Join(dir, "admit.cbor"))
	if err != nil {
		t.Fatal(err)
	}
	checkRegistered(t, r, "PeerAdmitFile", b)
	fi, _ := os.Stat(filepath.Join(dir, "admit.cbor"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if got := decodeAdmitFile(b); len(got) != 2 || got[aidA].Exp != 7200000 {
		t.Fatalf("read back %v", got)
	}
}

// entryBytes encodes a raw path or admit file from hand-built entries.
func fileBytes(t *testing.T, entries ...any) []byte {
	t.Helper()
	b, err := coredet.Marshal(map[uint64]any{1: uint64(1), 2: entries})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The read rules: rtt_ms optional, a damaged entry ignored, a duplicate takes the later entry, a
// damaged file reads as empty.
func TestNodeFileReadRules(t *testing.T) {
	now := time.UnixMilli(1767225600000)
	at := uint64(now.UnixMilli())
	dir := t.TempDir()
	path := filepath.Join(dir, "paths.cbor")
	idA, idB := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	a1, _ := seal.EncodeDirect(netip.MustParseAddrPort("8.8.8.8:1"))
	a2, _ := seal.EncodeDirect(netip.MustParseAddrPort("8.8.8.8:2"))
	raw := fileBytes(t,
		map[uint64]any{1: idA, 2: a1, 3: at},               // no rtt_ms: taken
		map[uint64]any{1: idB, 2: []byte{1, 2}, 3: at},     // damaged address: ignored
		map[uint64]any{1: idB, 2: a1, 3: at, 9: uint64(1)}, // key outside the closed space: ignored
		map[uint64]any{1: idA, 2: a2, 3: at, 4: uint64(5)}, // duplicate: the later entry wins
	)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c := newPathCache(path, now)
	if len(c.m) != 1 {
		t.Fatalf("%d entries, want 1", len(c.m))
	}
	var id EndpointID
	copy(id[:], idA)
	if got, ok := c.fresh(id, now); !ok || got.Port() != 2 {
		t.Fatalf("duplicate: got %v %v, want the later entry", got, ok)
	}
	for _, damaged := range [][]byte{{0xff}, fileBytes(t)[:3], {0xa1, 0x01, 0x02}} {
		_ = os.WriteFile(path, damaged, 0o600)
		if len(newPathCache(path, now).m) != 0 {
			t.Fatalf("damaged file %x read as non-empty", damaged)
		}
	}

	ep := make([]byte, 32)
	adm := fileBytes(t,
		map[uint64]any{1: aidA, 2: ep, 3: uint64(10), 4: uint64(1)},
		map[uint64]any{1: aidB, 2: ep[:31], 3: uint64(10), 4: uint64(1)}, // damaged endpoint: ignored
		map[uint64]any{1: aidC, 2: ep, 3: uint64(10)},                    // ts missing: ignored
		map[uint64]any{1: aidA, 2: ep, 3: uint64(20), 4: uint64(2)},      // duplicate: the later entry
	)
	got := decodeAdmitFile(adm)
	if len(got) != 1 || got[aidA].Exp != 20 {
		t.Fatalf("admit read rules: %v", got)
	}
	if len(decodeAdmitFile([]byte{0x80})) != 0 || len(decodeAdmitFile(nil)) != 0 {
		t.Fatal("a damaged admit file is not empty")
	}
}

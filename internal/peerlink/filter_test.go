package peerlink

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestAddressRules(t *testing.T) {
	cases := []struct {
		addr    string
		ok, lan bool // allowed without peer.lan, allowed with it
	}{
		{"8.8.8.8:1", true, true},
		{"39.107.76.243:7842", true, true},
		{"0.1.2.3:1", false, false},
		{"127.0.0.1:1", false, false},
		{"169.254.1.1:1", false, false},
		{"192.0.0.9:1", false, false},
		{"192.0.2.1:1", false, false},
		{"198.18.0.1:1", false, false},
		{"198.19.255.1:1", false, false},
		{"198.51.100.1:1", false, false},
		{"203.0.113.7:41641", false, false},
		{"224.0.0.1:1", false, false},
		{"240.0.0.1:1", false, false},
		{"255.255.255.255:1", false, false},
		{"10.1.2.3:1", false, true},
		{"172.16.0.1:1", false, true},
		{"192.168.1.1:1", false, true},
		{"100.64.0.1:1", false, true},
		{"[2400:3200::1]:1", true, true},
		{"[2001:db8::7]:41641", false, false},
		{"[2001::1]:1", false, false},
		{"[2002::1]:1", false, false},
		{"[64:ff9b::808:808]:1", false, false},
		{"[64:ff9b:1::1]:1", false, false},
		{"[fc00::1]:1", false, true},
		{"[fd12::1]:1", false, true},
		{"[fe80::1]:1", false, false},
		{"[fec0::1]:1", false, false},
		{"[ff02::1]:1", false, false},
		{"[::1]:1", false, false},
		{"[::]:1", false, false},
		{"[3000::1]:1", true, true},
		{"[4000::1]:1", false, false},      // outside 2000::/3
		{"[::ffff:8.8.8.8]:1", true, true}, // unmapped and judged as IPv4
		{"[::ffff:10.0.0.1]:1", false, true},
		{"8.8.8.8:0", false, false},
	}
	for _, c := range cases {
		ap := netip.MustParseAddrPort(c.addr)
		if got := (addrRule{}).allowed(ap); got != c.ok {
			t.Errorf("%s: allowed %v, want %v", c.addr, got, c.ok)
		}
		if got := (addrRule{lan: true}).allowed(ap); got != c.lan {
			t.Errorf("%s with peer.lan: allowed %v, want %v", c.addr, got, c.lan)
		}
	}
	// Loopback passes only with the test option.
	if !(addrRule{loopback: true}).allowed(netip.MustParseAddrPort("127.0.0.1:5")) {
		t.Fatal("loopback option")
	}
}

func TestAdvertisedOrder(t *testing.T) {
	in := []netip.AddrPort{
		netip.MustParseAddrPort("8.8.8.8:1"),
		netip.MustParseAddrPort("10.0.0.1:1"),
		netip.MustParseAddrPort("[2400::1]:1"),
		netip.MustParseAddrPort("[::ffff:8.8.8.8]:1"), // duplicate once unmapped
		netip.MustParseAddrPort("1.1.1.1:1"),
		netip.MustParseAddrPort("[2400::2]:1"),
		netip.MustParseAddrPort("9.9.9.9:1"),
		netip.MustParseAddrPort("[fe80::1]:1"),
	}
	got := (addrRule{}).advertised(in)
	want := []string{"[2400::1]:1", "[2400::2]:1", "8.8.8.8:1", "1.1.1.1:1"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("%v, want %v", got, want)
		}
	}
}

func TestPathCache(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "paths.cbor")
	now := time.UnixMilli(1767225600000)
	c := newPathCache(path, now)
	id := EndpointID{1}
	a := netip.MustParseAddrPort("8.8.8.8:4000")
	c.note(id, a, 30*time.Millisecond, now)
	if got, ok := c.fresh(id, now.Add(9*time.Minute)); !ok || got != a {
		t.Fatal("fresh entry")
	}
	if _, ok := c.fresh(id, now.Add(11*time.Minute)); ok {
		t.Fatal("an entry older than 10 minutes is not added to a dial")
	}
	if err := c.flush(now); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	re := newPathCache(path, now.Add(time.Minute))
	if got, ok := re.fresh(id, now.Add(time.Minute)); !ok || got != a {
		t.Fatal("not reloaded")
	}
	// Entries older than 24 h are dropped at load.
	old := newPathCache(path, now.Add(25*time.Hour))
	if len(old.m) != 0 {
		t.Fatal("stale entry loaded")
	}
	// At most PathCacheMax entries.
	for i := range PathCacheMax + 10 {
		var e EndpointID
		e[0], e[1] = byte(i), byte(i>>8)
		c.note(e, a, 0, now.Add(time.Duration(i)*time.Millisecond))
	}
	if len(c.m) != PathCacheMax {
		t.Fatalf("%d entries", len(c.m))
	}
	// A damaged file is no cache.
	_ = os.WriteFile(path, []byte{0xff, 0x00}, 0o600)
	if len(newPathCache(path, now).m) != 0 {
		t.Fatal("damaged cache loaded")
	}
}

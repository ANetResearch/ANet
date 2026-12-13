package peerlink

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/netip"
	"reflect"
	"testing"

	"github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/netaddr"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// The addresses a socket is reachable on (4.1.5 items 1 and 2): the one it is bound to, or every
// interface address at its port, IPv4 only for an IPv4 socket.
func TestBoundAddrs(t *testing.T) {
	ap := netip.MustParseAddrPort
	host := []netip.Addr{netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("2600:1::5"),
		netip.MustParseAddr("::ffff:192.168.1.9")}
	for _, c := range []struct {
		local netip.AddrPort
		want  []netip.AddrPort
	}{
		{ap("0.0.0.0:7000"), []netip.AddrPort{ap("10.1.2.3:7000"), ap("192.168.1.9:7000")}},
		{ap("[::]:7000"), []netip.AddrPort{ap("10.1.2.3:7000"), ap("[2600:1::5]:7000"), ap("192.168.1.9:7000")}},
		{ap("10.9.9.9:7000"), []netip.AddrPort{ap("10.9.9.9:7000")}},
		{ap("0.0.0.0:0"), nil},
		{netip.AddrPort{}, nil},
	} {
		if got := boundAddrs(c.local, host); !reflect.DeepEqual(got, c.want) {
			t.Errorf("boundAddrs(%v) = %v, want %v", c.local, got, c.want)
		}
	}
}

// A node on an unspecified socket advertises its interface addresses that pass the address rules:
// a private one only with peer.lan, never a documentation, loopback or link-local one.
func TestLocalAdvertisesBoundAddrs(t *testing.T) {
	host := func() []netip.Addr {
		var out []netip.Addr
		for _, a := range []string{"127.0.0.1", "10.1.2.3", "192.0.2.7", "fe80::1", "2600:1::5"} {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}

	start := func(lan bool) *Stack {
		_, k, _ := ed25519.GenerateKey(rand.Reader)
		s := New(withHostAddrs(host))
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		err := s.Start(ctx, nodesvc.PeerConfig{Key: k, LAN: lan,
			AdmittedConn: func(EndpointID) bool { return false },
			AdmittedPair: func(EndpointID, string) bool { return false },
			Inbound: func(context.Context, EndpointID, string, []byte) ([]byte, error) {
				return nil, errors.New("no")
			},
			SpoolDir: func(string) string { return t.TempDir() },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s := start(true)
	l, ok := s.Local()
	port := s.endpoint().LocalAddr().Port()
	want := []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("10.1.2.3"), port)}
	if !ok || !reflect.DeepEqual(l.Direct, want) {
		t.Fatalf("peer.lan: Local() = %v, %v; want direct %v", l, ok, want)
	}
	if l, ok := start(false).Local(); ok || len(l.Direct) != 0 {
		t.Fatalf("without peer.lan: Local() = %v, %v; want no direct address", l, ok)
	}
}

// The path kind follows go-iroh's selected path (review of c1cb86cf): a selected validated IP path
// is direct, wherever it started; a selected relayed path, or none selected, is the relay, also for
// a connection whose initial path was direct and that fell back to the relay.
func TestSelectedDirectFollowsTheSelectedPath(t *testing.T) {
	ip := netip.MustParseAddrPort("8.8.8.8:4000")
	direct := iroh.PathInfo{ID: 0, Validated: true, HasAddr: true, Addr: netaddr.IPAddr{Addr: ip}}
	ru, err := netaddr.ParseRelayURL("https://relay.test/")
	if err != nil {
		t.Fatal(err)
	}
	relayed := iroh.PathInfo{ID: 1, Validated: true, HasAddr: true, Relayed: true, Addr: netaddr.RelayAddr{URL: ru}}
	sel := func(p iroh.PathInfo) iroh.PathInfo { p.Selected = true; return p }
	for _, c := range []struct {
		name  string
		paths []iroh.PathInfo
		want  bool
	}{
		{"initial direct path selected", []iroh.PathInfo{sel(direct), relayed}, true},
		{"fell back to the relay", []iroh.PathInfo{direct, sel(relayed)}, false},
		{"nothing selected", []iroh.PathInfo{direct, relayed}, false},
		{"selected but not validated", []iroh.PathInfo{sel(iroh.PathInfo{ID: 0, HasAddr: true, Addr: netaddr.IPAddr{Addr: ip}})}, false},
	} {
		got, ok := selectedDirect(c.paths)
		if ok != c.want || (ok && got != ip) {
			t.Errorf("%s: %v %v, want direct %v", c.name, got, ok, c.want)
		}
	}
}

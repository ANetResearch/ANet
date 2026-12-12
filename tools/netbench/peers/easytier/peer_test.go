package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain lets the loopback test start this test binary as the bench peer
// (loopback_test.go): with PEER_EASYTIER_AS_ADAPTER=1 it runs main.
func TestMain(m *testing.M) {
	if os.Getenv("PEER_EASYTIER_AS_ADAPTER") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestAddrRoundTrip(t *testing.T) {
	vip := netip.MustParseAddr("10.150.3.2")
	for _, urls := range [][]string{nil, {"udp://127.0.0.1:4000", "tcp://127.0.0.1:4000"}} {
		s := formatAddr(vip, 40123, urls)
		got, err := parseAddr(s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if got.vip != vip || got.port != 40123 || strings.Join(got.urls, ",") != strings.Join(urls, ",") {
			t.Fatalf("%s came back as %+v", s, got)
		}
	}
	for _, bad := range []string{"", "10.0.0.1:80", "easytier:10.0.0.1", "easytier:10.0.0.1:0", "easytier:[::1]:80", "easytier:host:80"} {
		if _, err := parseAddr(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestVirtualIPFromSeed(t *testing.T) {
	a, _ := newIdentity(strings.Repeat("11", 32))
	b, _ := newIdentity(strings.Repeat("11", 32))
	c, _ := newIdentity(strings.Repeat("22", 32))
	if a.publicKey != b.publicKey || a.name != b.name || a.publicKey == c.publicKey {
		t.Fatal("identity is not a function of the seed")
	}
	va, err := virtualIP("", "", a.seed)
	if err != nil {
		t.Fatal(err)
	}
	vb, _ := virtualIP("", "", b.seed)
	vc, _ := virtualIP("", "", c.seed)
	if va != vb || va == vc {
		t.Fatalf("virtual IPs %v %v %v", va, vb, vc)
	}
	network := netip.MustParsePrefix(defaultVNet)
	for _, v := range []netip.Prefix{va, vc} {
		if !network.Contains(v.Addr()) || v.Bits() != network.Bits() || v.Addr() == network.Addr() {
			t.Fatalf("%v is not a host address of %v", v, network)
		}
	}
	small, err := virtualIP("", "192.168.7.0/30", c.seed)
	if err != nil || (small.Addr().String() != "192.168.7.1" && small.Addr().String() != "192.168.7.2") {
		t.Fatalf("host address of a /30: %v %v", small, err)
	}
	if v, _ := virtualIP("10.144.0.9", "", nil); v.String() != "10.144.0.9/12" {
		t.Fatalf("opts.vip without a prefix: %v", v)
	}
	if v, _ := virtualIP("10.1.2.3/24", "", nil); v.String() != "10.1.2.3/24" {
		t.Fatalf("opts.vip with a prefix: %v", v)
	}
	if _, err := newIdentity("abcd"); err == nil {
		t.Fatal("a short key_seed was accepted")
	}
}

func TestOptionsHelpers(t *testing.T) {
	for raw, want := range map[string]string{
		``:                    "--stun-servers",
		`null`:                "--stun-servers",
		`"none"`:              "--stun-servers",
		`"default"`:           "",
		`"stun.example:3478"`: "--stun-servers stun.example:3478",
		`["a:1","b:2"]`:       "--stun-servers a:1 b:2",
	} {
		got, err := stunArgs(json.RawMessage(raw))
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("stun %s: %q %v", raw, got, err)
		}
	}
	relay := "udp://127.0.0.1:1,tcp://127.0.0.1:1"
	if u, _ := pickRelayURL(relay, "tcp"); u != "tcp://127.0.0.1:1" {
		t.Errorf("tcp relay URL: %s", u)
	}
	if u, _ := pickRelayURL("tcp://h:1", "udp"); u != "tcp://h:1" {
		t.Errorf("fallback relay URL: %s", u)
	}
	if withhold("network_secret = x") == "network_secret = x" || withhold("route ok") != "route ok" {
		t.Error("withhold")
	}
}

// The E, S and H services, spoken directly to the service listener.
func TestStreamServices(t *testing.T) {
	p := newPeer(io.Discard, levelError)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go p.serveStreams(l)
	dial := func(kind byte) net.Conn {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(10 * time.Second))
		c.Write([]byte{kind})
		return c
	}

	e := dial(svcEcho)
	defer e.Close()
	for _, size := range []int{0, 1, 64, 200000} {
		frame := make([]byte, 4+size)
		binary.BigEndian.PutUint32(frame, uint32(size))
		fill(frame[4:])
		back := make([]byte, len(frame))
		if err := echoRound(e, frame, back); err != nil {
			t.Fatalf("echo %d: %v", size, err)
		}
		if string(back) != string(frame) {
			t.Fatalf("echo %d came back changed", size)
		}
	}

	s := dial(svcSink)
	defer s.Close()
	var hdr [8]byte
	binary.BigEndian.PutUint64(hdr[:], 3<<20)
	s.Write(hdr[:])
	buf := make([]byte, 1<<20)
	for range 3 {
		s.Write(buf)
	}
	if _, err := io.ReadFull(s, hdr[:]); err != nil || binary.BigEndian.Uint64(hdr[:]) != 3<<20 {
		t.Fatalf("sink count %d, %v", binary.BigEndian.Uint64(hdr[:]), err)
	}
	if n, err := s.Read(hdr[:]); n != 0 || err == nil {
		t.Fatal("sink did not close after its count")
	}

	h := dial(svcHold)
	waitFor(t, func() bool { return p.inbound.Load() >= 2 }) // echo and hold
	h.Close()
	e.Close()
	waitFor(t, func() bool { return p.inbound.Load() == 0 })
}

// socksDial against a minimal SOCKS5 server that connects to a listener.
func TestSocksDial(t *testing.T) {
	echo, _ := net.Listen("tcp", "127.0.0.1:0")
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	proxy, _ := net.Listen("tcp", "127.0.0.1:0")
	defer proxy.Close()
	got := make(chan string, 1)
	go func() {
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b := make([]byte, 10)
		io.ReadFull(c, b[:3])
		c.Write([]byte{5, 0})
		io.ReadFull(c, b[:10])
		got <- netip.AddrFrom4([4]byte(b[4:8])).String() + ":" + strconv.Itoa(int(b[8])<<8|int(b[9]))
		up, err := net.Dial("tcp", echo.Addr().String())
		if err != nil {
			return
		}
		defer up.Close()
		c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 1})
		go io.Copy(up, c)
		io.Copy(c, up)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := socksDial(ctx, proxy.Addr().String(), netip.MustParseAddr("10.150.3.2"), 40123)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if a := <-got; a != "10.150.3.2:40123" {
		t.Fatalf("CONNECT to %s", a)
	}
	c.Write([]byte("ping"))
	b := make([]byte, 4)
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Fatalf("through the proxy: %q %v", b, err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

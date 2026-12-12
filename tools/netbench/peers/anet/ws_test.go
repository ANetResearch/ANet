package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// frame encodes one WebSocket frame; masked frames carry a zero mask.
func frame(op byte, payload []byte, masked bool) []byte {
	b := []byte{0x80 | op}
	m := byte(0)
	if masked {
		m = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		b = append(b, m|byte(n))
	case n < 1<<16:
		b = append(b, m|126, byte(n>>8), byte(n))
	default:
		b = append(b, m|127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	if masked {
		b = append(b, 0, 0, 0, 0)
	}
	return append(b, payload...)
}

func TestWSFrames(t *testing.T) {
	var stream []byte
	stream = append(stream, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"...)
	stream = append(stream, frame(0x9, []byte("p"), false)...)
	stream = append(stream, frame(0x2, make([]byte, 300), false)...)
	stream = append(stream, frame(0xA, nil, false)...)
	stream = append(stream, frame(0x2, make([]byte, 70000), false)...)
	stream = append(stream, frame(0x9, nil, false)...)
	for _, chunk := range []int{1, 7, 1 << 20} {
		var ping, pong, other atomic.Int64
		f := newWSFrames(true, &ping, &pong, &other)
		for b := stream; len(b) > 0; {
			n := min(chunk, len(b))
			f.feed(b[:n])
			b = b[n:]
		}
		if ping.Load() != 2 || pong.Load() != 1 || other.Load() != 2 {
			t.Fatalf("chunk %d: ping %d pong %d other %d", chunk, ping.Load(), pong.Load(), other.Load())
		}
	}
	var ping, pong, other atomic.Int64
	f := newWSFrames(false, &ping, &pong, &other)
	f.feed(append(frame(0x9, []byte("abc"), true), frame(0x1, []byte("hi"), true)...))
	if ping.Load() != 1 || other.Load() != 1 {
		t.Fatalf("masked: ping %d other %d", ping.Load(), other.Load())
	}
}

// TestProxyWebSocket runs an upgrade through the front: the hub sends a
// ping, the client answers with a pong, and hub_stats counts both while the
// connection is open, and the connection as closed afterwards.
func TestProxyWebSocket(t *testing.T) {
	done := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = rw.Write(frame(0x9, []byte("hb"), false))
		_ = rw.Flush()
		hdr := make([]byte, 6) // the client's masked, empty pong
		if _, err := io.ReadFull(rw, hdr); err != nil {
			t.Error(err)
		}
		<-done
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	px := newProxy(u, http.NotFoundHandler(), quietLog())
	front := httptest.NewServer(px)
	defer front.Close()
	px.stats(true)

	c, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("GET /v4/push HTTP/1.1\r\nHost: hub\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"))
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	ping := make([]byte, 4)
	if _, err := io.ReadFull(br, ping); err != nil || ping[0] != 0x89 {
		t.Fatalf("ping %x %v", ping, err)
	}
	_, _ = c.Write(frame(0xA, nil, true))
	var ws map[string]int64
	for i := 0; i < 100; i++ {
		ws = px.stats(false)["websocket"].(map[string]int64)
		if ws["pong_in"] == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ws["open"] != 1 || ws["upgrades"] != 1 || ws["ping_out"] != 1 || ws["pong_in"] != 1 || ws["bytes_in"] != 6 || ws["bytes_out"] < 4 {
		t.Fatalf("live counts %v", ws)
	}
	close(done)
	_ = c.Close()
	for i := 0; i < 100 && px.stats(false)["websocket"].(map[string]int64)["open"] != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	ws = px.stats(true)["websocket"].(map[string]int64)
	if ws["open"] != 0 {
		t.Fatalf("after close %v", ws)
	}
	if ws = px.stats(false)["websocket"].(map[string]int64); ws["ping_out"] != 0 || ws["upgrades"] != 0 {
		t.Fatalf("after reset %v", ws)
	}
}

func TestPathOf(t *testing.T) {
	cases := []struct {
		before, after map[string]float64
		path, by      string
	}{
		{map[string]float64{}, map[string]float64{"dack-confirmed-hub": 1}, "hub", "hub"},
		{map[string]float64{"dack-confirmed-implicit": 2}, map[string]float64{"dack-confirmed-implicit": 3}, "hub", "implicit"},
		{map[string]float64{}, map[string]float64{"dack-confirmed-p2p": 1}, "direct", "p2p"},
		{map[string]float64{"node:peer-bytes-relay-tx": 5}, map[string]float64{"dack-confirmed-p2p": 1, "node:peer-bytes-relay-tx": 900}, "relay", "p2p"},
		{map[string]float64{"node:peer-bytes-direct-rx": 5}, map[string]float64{"dack-confirmed-p2p": 1, "node:peer-bytes-direct-rx": 9}, "direct", "p2p"},
		// No node counters before (a failed read): their appearance is no movement.
		{map[string]float64{}, map[string]float64{"dack-confirmed-hub": 1, "node:peer-bytes-relay-tx": 9}, "hub", "hub"},
	}
	for i, c := range cases {
		if p, by := pathOf(c.after, c.before); p != c.path || by != c.by {
			t.Errorf("case %d: %s %s, want %s %s", i, p, by, c.path, c.by)
		}
	}
}

// TestPeerStatus runs the peer status against a stand-in for anet: one that
// answers `node peer --json` (0.4.0) and one that has no such command (0.3.x,
// after which the command is not tried again).
func TestPeerStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	dir := t.TempDir()
	good := filepath.Join(dir, "anet-good")
	if err := os.WriteFile(good, []byte("#!/bin/sh\n[ \"$1 $2 $3\" = \"node peer --json\" ] || exit 2\n"+
		"echo '{\"counters\":{\"peer-relay-retired\":2,\"note\":\"x\"}}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "anet-old")
	if err := os.WriteFile(old, []byte("#!/bin/sh\necho unknown command >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	d := &daemon{bin: good, home: dir, data: dir, xdg: dir}
	st, ok := d.peerStatus(ctx)
	if !ok || nodeCounters(st)["peer-relay-retired"] != 2 || len(nodeCounters(st)) != 1 {
		t.Fatalf("good: %v %v", st, ok)
	}
	d = &daemon{bin: old, home: dir, data: dir, xdg: dir}
	if _, ok := d.peerStatus(ctx); ok || !d.noPeer.Load() {
		t.Fatal("old: status reported")
	}
	d.bin = good // not tried again
	if _, ok := d.peerStatus(ctx); ok {
		t.Fatal("old: tried again")
	}
}

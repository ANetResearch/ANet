package scripts

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hubpool/counttap.py (the idle-hub target of hubpool-bench.sh) forwards every byte and counts
// each HTTP request on a kept-alive connection by route, skipping bodies by Content-Length, and a
// WebSocket upgrade as one request, one WebSocket and its later bytes.
func TestCountTapCountsRequestsAndWebSockets(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			c, rw, _ := w.(http.Hijacker).Hijack()
			defer c.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			buf := make([]byte, 5)
			_, _ = rw.Read(buf)
			_, _ = rw.Write(buf) // echo
			_ = rw.Flush()
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	stats := filepath.Join(t.TempDir(), "tap.json")
	cmd := exec.Command("python3", "hubpool/counttap.py", "--listen", addr, "--upstream", strings.TrimPrefix(srv.URL, "http://"), "--stats", stats)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() }()
	var c net.Conn
	for i := 0; i < 100; i++ {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	for _, path := range []string{"/relay/poll?x=1", "/relay/ack", "/relay/poll"} {
		body := `{"a":1}`
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: h\r\nContent-Length: %d\r\n\r\n%s", path, len(body), body)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	c.Close()
	ws, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(ws, "GET /v4/push HTTP/1.1\r\nHost: h\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	wbr := bufio.NewReader(ws)
	resp, err := http.ReadResponse(wbr, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v", err)
	}
	fmt.Fprint(ws, "hello")
	echo := make([]byte, 5)
	if _, err := wbr.Read(echo); err != nil || string(echo) != "hello" {
		t.Fatalf("echo %q %v", echo, err)
	}
	ws.Close()
	var got struct {
		Requests    int            `json:"requests"`
		ByRoute     map[string]int `json:"by_route"`
		WebSockets  int            `json:"websockets"`
		WSBytesUp   int            `json:"ws_bytes_up"`
		WSBytesDown int            `json:"ws_bytes_down"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(stats)
		_ = json.Unmarshal(b, &got)
		if got.WebSockets == 1 && got.WSBytesDown >= 5 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got.Requests != 4 || got.ByRoute["POST /relay/poll"] != 2 || got.ByRoute["POST /relay/ack"] != 1 ||
		got.ByRoute["GET /v4/push"] != 1 || got.WebSockets != 1 || got.WSBytesUp < 5 || got.WSBytesDown < 5 {
		t.Fatalf("counts %+v", got)
	}
}

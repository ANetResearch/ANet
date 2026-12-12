package node

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/localpeer"
)

// openTestNode prepares a node in a temporary home without starting identities.
func openTestNode(t *testing.T) *Node {
	t.Helper()
	l := Layout{Root: t.TempDir()}
	n, err := open(Options{Layout: l, exit: func(int) { t.Error("the node layer exited") }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.release)
	return n
}

func TestControlAPIHardening(t *testing.T) {
	n := openTestNode(t)
	srv := httptest.NewServer(n.Handler())
	t.Cleanup(srv.Close)
	n.ctlAddr = srv.Listener.Addr().String()
	tok, err := ReadToken(n.l)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, hdr map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		for k, v := range hdr {
			if k == "Host" {
				req.Host = v
				continue
			}
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	auth := map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range auth {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	if code, body := do("POST", "/node/status", "{}", auth); code != 200 || !strings.Contains(body, `"identities":[]`) {
		t.Fatalf("status: %d %s", code, body)
	}
	_, port, _ := net.SplitHostPort(n.ctlAddr)
	for name, c := range map[string]struct {
		method, path, body string
		hdr                map[string]string
		want               int
	}{
		"no token":            {"POST", "/node/status", "{}", map[string]string{"Content-Type": "application/json"}, 401},
		"wrong token":         {"POST", "/node/status", "{}", with(map[string]string{"Authorization": "Bearer " + strings.Repeat("0", len(tok))}), 401},
		"token without type":  {"POST", "/node/status", "{}", with(map[string]string{"Authorization": tok}), 401},
		"rebinding host":      {"POST", "/node/status", "{}", with(map[string]string{"Host": "evil.example:" + port}), 421},
		"other port host":     {"POST", "/node/status", "{}", with(map[string]string{"Host": "127.0.0.1:1"}), 421},
		"browser origin":      {"POST", "/node/status", "{}", with(map[string]string{"Origin": "http://127.0.0.1:" + port}), 403},
		"null origin":         {"POST", "/node/status", "{}", with(map[string]string{"Origin": "null"}), 403},
		"fetch cross-site":    {"POST", "/node/status", "{}", with(map[string]string{"Sec-Fetch-Site": "cross-site"}), 403},
		"get":                 {"GET", "/node/status", "", auth, 405},
		"form body":           {"POST", "/node/status", "a=b", with(map[string]string{"Content-Type": "application/x-www-form-urlencoded"}), 415},
		"text body":           {"POST", "/node/shutdown", "{}", with(map[string]string{"Content-Type": "text/plain"}), 415},
		"unknown member":      {"POST", "/node/status", `{"x":1}`, auth, 400},
		"trailing data":       {"POST", "/node/status", `{} {}`, auth, 400},
		"array body":          {"POST", "/node/status", `[]`, auth, 400},
		"oversize":            {"POST", "/node/identities/start", `{"name":"` + strings.Repeat("a", 5000) + `"}`, auth, 400},
		"start without name":  {"POST", "/node/identities/start", `{}`, auth, 400},
		"start bad name":      {"POST", "/node/identities/start", `{"name":"../etc"}`, auth, 400},
		"stop bad name":       {"POST", "/node/identities/stop", `{"name":"a/b"}`, auth, 400},
		"hubs wrong type":     {"POST", "/node/hubs", `{"refresh":"yes"}`, auth, 400},
		"unknown route":       {"POST", "/node/exec", `{}`, auth, 404},
		"identity route":      {"POST", "/status", `{}`, auth, 404},
		"no token ping route": {"POST", "/ping", `{}`, map[string]string{}, 401},
	} {
		if code, body := do(c.method, c.path, c.body, c.hdr); code != c.want {
			t.Errorf("%s: %d %s; want %d", name, code, body, c.want)
		}
	}
	// The token is read for every request: a replaced token is in force at once, the old one
	// refused; without a token file nothing is served.
	if err := writePrivate(n.l.TokenPath(), []byte("feedface\n")); err != nil {
		t.Fatal(err)
	}
	if code, _ := do("POST", "/node/status", "{}", auth); code != 401 {
		t.Errorf("old token after replacement: %d", code)
	}
	if code, _ := do("POST", "/node/status", "{}", with(map[string]string{"Authorization": "Bearer feedface"})); code != 200 {
		t.Errorf("new token: %d", code)
	}
	_ = os.Remove(n.l.TokenPath())
	if code, _ := do("POST", "/node/status", "{}", with(map[string]string{"Authorization": "Bearer feedface"})); code != 503 {
		t.Errorf("no token file: %d", code)
	}
	if code, _ := do("POST", "/node/status", "{}", with(map[string]string{"Authorization": "Bearer "})); code != 503 {
		t.Errorf("empty bearer, no token file: %d", code)
	}
}

// GET /ping answers the listener challenge of internal/localpeer and says nothing about the node's
// identities; the proof is bound to the token.
func TestControlPing(t *testing.T) {
	n := openTestNode(t)
	srv := httptest.NewServer(n.Handler())
	t.Cleanup(srv.Close)
	n.ctlAddr = srv.Listener.Addr().String()
	tok, _ := ReadToken(n.l)
	nonce := bytes.Repeat([]byte{7}, 16)
	resp, err := http.Get(srv.URL + "/ping?" + localpeer.ProofParam + "=" + hex.EncodeToString(nonce))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	ap := netip.MustParseAddrPort(n.ctlAddr)
	if out["proof"] != localpeer.Proof(tok, nonce, ap) || len(out) != 3 {
		t.Fatalf("ping: %v", out)
	}
	// The localpeer client verifies this listener and then sends the token (Dial and Do).
	c := &Client{Layout: n.l, base: srv.URL, token: tok, timeout: 30 * time.Second}
	if _, err := c.Status(); err != nil {
		t.Fatalf("client: %v", err)
	}
}

// A client sends the token only while node.lock is held (second review N-12 item 4): node.json
// survives a crash, and the address it names may then be another process's.
func TestClientSendsNoTokenWhenTheLockIsFree(t *testing.T) {
	l := Layout{Root: t.TempDir()}
	if err := ensureDir(l); err != nil {
		t.Fatal(err)
	}
	if err := ensureToken(l); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var conns atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			_ = c.Close()
		}
	}()
	if err := writeConfigDefault(l); err != nil {
		t.Fatal(err)
	}
	if err := writeBack(l, ln.Addr().String(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(l, time.Second); err != ErrNotRunning {
		t.Fatalf("Dial with the lock free: %v", err)
	}
	if _, err := WaitAnswering(l, 300*time.Millisecond, nil); err == nil {
		t.Fatal("WaitAnswering with the lock free")
	}
	time.Sleep(50 * time.Millisecond)
	if n := conns.Load(); n != 0 {
		t.Fatalf("%d connections to the address of a node that is not running", n)
	}
	// Without node.json (a node that runs has written it) there is no address either.
	lock, err := daemon.AcquireLockFile(l.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	_ = os.Remove(l.ConfigPath())
	if _, err := Dial(l, time.Second); err != ErrNotRunning {
		t.Fatalf("Dial without node.json: %v", err)
	}
	if conns.Load() != 0 {
		t.Fatal("a connection without node.json")
	}
}

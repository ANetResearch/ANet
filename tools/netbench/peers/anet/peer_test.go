package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const testAID = "bafyreiblmns2zgxnyc6csvbq6v7ssbom4wsvyf7h2t3ypitjr4m3axfiuu"

func TestAddrRoundTrip(t *testing.T) {
	h := hubAddr{URL: "http://11.0.0.10:4000", AID: testAID}
	got, err := decodeHub(encodeHub(h))
	if err != nil || got != h {
		t.Fatalf("hub addr: %v %+v", err, got)
	}
	p := peerAddr{AID: testAID, IDs: []string{testAID}, Hub: h.URL, HubAID: testAID}
	gp, err := decodePeer(encodePeer(p))
	if err != nil || gp.AID != p.AID || gp.Hub != p.Hub || len(gp.IDs) != 1 {
		t.Fatalf("peer addr: %v %+v", err, gp)
	}
	bad := []string{
		"",
		encodePeer(p),     // a peer addr where a hub addr is expected
		hubPrefix + "!!!", // not base64url
		encodeToken(hubPrefix, map[string]any{"url": h.URL, "aid": testAID, "x": 1}), // unknown key
		encodeToken(hubPrefix, hubAddr{URL: "ftp://x", AID: testAID}),
		encodeToken(hubPrefix, hubAddr{URL: "http://u:p@x", AID: testAID}),
		encodeToken(hubPrefix, hubAddr{URL: h.URL, AID: "Not An AID"}),
	}
	for _, s := range bad {
		if _, err := decodeHub(s); err == nil {
			t.Errorf("decodeHub(%q) accepted", s)
		}
	}
	if _, err := decodePeer(encodeToken(peerPrefix, peerAddr{AID: testAID, Hub: h.URL, HubAID: "x"})); err == nil {
		t.Error("a peer addr with a bad hub AID was accepted")
	}
	if _, err := decodePeer(encodeToken(peerPrefix, peerAddr{AID: testAID, IDs: []string{"#"}, Hub: h.URL, HubAID: testAID})); err == nil {
		t.Error("a peer addr with a bad identity AID was accepted")
	}
}

func TestRouteOf(t *testing.T) {
	for _, c := range []struct{ m, p, want string }{
		{"POST", "/relay/poll", "POST /relay/poll"},
		{"GET", "/agents/" + testAID + "/keys", "GET /agents/{id}/keys"},
		{"GET", "/agents/0123456789abcdef0123/kel", "GET /agents/{id}/kel"},
		{"POST", "/agents/kel:push", "POST /agents/kel:push"},
		{"GET", "/hub/kels", "GET /hub/kels"},
	} {
		if got := routeOf(c.m, c.p); got != c.want {
			t.Errorf("routeOf(%s %s) = %q, want %q", c.m, c.p, got, c.want)
		}
	}
}

func TestProxyCountsAndLogs(t *testing.T) {
	var mu sync.Mutex
	var realIPs []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		realIPs = append(realIPs, r.Header.Get("X-Real-IP"))
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("hello"))
	}))
	u, _ := url.Parse(up.URL)
	adminCalls := 0
	px := newProxy(u, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { adminCalls++ }), quietLog())
	front := httptest.NewServer(px)
	defer front.Close()
	t0 := time.Now().UnixMicro()
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest("POST", front.URL+"/relay/poll", strings.NewReader("abc"))
		req.Header.Set("X-Real-IP", "1.2.3.4") // a client's own header must not pass
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	resp, err := http.Post(front.URL+"/relay/send", "application/cbor", strings.NewReader(strings.Repeat("x", 100000)))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	resp, err = http.Post(front.URL+"/_netbench/admit", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if adminCalls != 1 {
		t.Fatalf("admin route called %d times", adminCalls)
	}
	st := px.stats(true)
	if st["requests"].(int64) != 4 {
		t.Fatalf("requests = %v, want 4 (the admin route is not counted)", st["requests"])
	}
	routes := st["routes"].(map[string]routeCount)
	if routes["POST /relay/poll"].N != 3 || routes["POST /relay/send"].N != 1 {
		t.Fatalf("routes %+v", routes)
	}
	if routes["POST /relay/poll"].Out < 15 || routes["POST /relay/poll"].In < 9 {
		t.Fatalf("bytes not counted: %+v", routes["POST /relay/poll"])
	}
	mu.Lock()
	for _, ip := range realIPs {
		if ip != "127.0.0.1" {
			t.Fatalf("X-Real-IP %q, want the connection's address", ip)
		}
	}
	mu.Unlock()
	if st2 := px.stats(false); st2["requests"].(int64) != 0 {
		t.Fatalf("reset did not clear the counts: %v", st2["requests"])
	}
	ev := px.eventsSince(t0, "POST /relay/send", 0)
	if len(ev) != 1 || ev[0].Status != 200 || ev[0].T1 < ev[0].T0 {
		t.Fatalf("events %+v", ev)
	}
	// The request body counts: it is the envelope of POST /relay/send.
	if ev[0].In < 100000 || routes["POST /relay/send"].In < 100000 {
		t.Fatalf("request body not counted: event %d, route %d", ev[0].In, routes["POST /relay/send"].In)
	}
	if ev := px.eventsSince(time.Now().Add(time.Hour).UnixMicro(), "", 0); len(ev) != 0 {
		t.Fatalf("events in the future: %+v", ev)
	}
	up.Close()
	resp, err = http.Post(front.URL+"/relay/poll", "application/cbor", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("hub down: status %d, want 502", resp.StatusCode)
	}
}

func TestProxyEventRing(t *testing.T) {
	px := newProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}, http.NotFoundHandler(), quietLog())
	for i := 0; i < maxEvents+10; i++ {
		px.record(event{T0: int64(i), T1: int64(i), Route: "GET /x"})
	}
	ev := px.eventsSince(0, "", 0)
	if len(ev) != maxEvents || ev[0].T1 != 10 || ev[len(ev)-1].T1 != maxEvents+9 {
		t.Fatalf("ring: %d events, first %d, last %d", len(ev), ev[0].T1, ev[len(ev)-1].T1)
	}
	if ev := px.eventsSince(0, "", 5); len(ev) != 5 {
		t.Fatalf("limit: %d", len(ev))
	}
}

func shortDir(t *testing.T) string {
	// Unix socket paths are limited to about 107 bytes; t.TempDir can be longer.
	d, err := os.MkdirTemp("", "pa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func TestBackend(t *testing.T) {
	dir := shortDir(t)
	var hellos []string
	be, err := newBackend(dir, quietLog(), func(idx int, caller string) error {
		hellos = append(hellos, fmt.Sprintf("%d:%s", idx, caller))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer be.close()
	tok, err := os.ReadFile(be.tokenFile())
	if err != nil || strings.TrimSpace(string(tok)) != be.token {
		t.Fatalf("token file: %v", err)
	}
	if fi, _ := os.Stat(be.tokenFile()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v", fi.Mode())
	}
	if !strings.HasPrefix(be.url(2, "echo"), "unix://"+be.sock+":/i/2/echo") {
		t.Fatalf("url %q", be.url(2, "echo"))
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", be.sock)
	}}}
	call := func(path, token, caller, body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", "http://backend"+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("X-ANet-Call", "ix_1")
		if caller != "" {
			req.Header.Set("X-ANet-Caller", caller)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	if code, _ := call("/i/0/echo", "wrong", "", "{}"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	data := base64.StdEncoding.EncodeToString([]byte("0123456789"))
	t0 := time.Now().UnixMicro()
	if code, m := call("/i/0/echo", be.token, testAID, `{"data":"`+data+`"}`); code != 200 || m["data"] != data || m["bytes"] != 10.0 {
		t.Fatalf("echo: %d %v", code, m)
	}
	if code, m := call("/i/0/sink", be.token, testAID, `{"data":"`+data+`"}`); code != 200 || m["bytes"] != 10.0 {
		t.Fatalf("sink: %d %v", code, m)
	}
	// A call with a file: the service module's form.
	file := base64.StdEncoding.EncodeToString(make([]byte, 4096))
	if code, m := call("/i/0/sink", be.token, testAID, `{"args":{},"files":[{"name":"payload.bin","mime":"application/octet-stream","data_b64":"`+file+`"}]}`); code != 200 || m["bytes"] != 4096.0 || m["file_bytes"] != 4096.0 {
		t.Fatalf("sink with a file: %d %v", code, m)
	}
	if code, _ := call("/i/0/sink", be.token, testAID, `{"args":{},"files":[{"data_b64":"!!"}]}`); code != http.StatusBadRequest {
		t.Fatalf("a bad file: %d", code)
	}
	if code, m := call("/i/0/sink", be.token, testAID, `{}`); code != 200 || m["bytes"] != 0.0 {
		t.Fatalf("empty sink: %d %v", code, m)
	}
	if code, _ := call("/i/0/sink", be.token, testAID, `{"data":"%%%"}`); code != http.StatusBadRequest {
		t.Fatalf("bad data: %d", code)
	}
	if code, _ := call("/i/1/hello", be.token, "", `{}`); code != http.StatusForbidden {
		t.Fatalf("hello without a caller: %d", code)
	}
	if code, _ := call("/i/1/hello", be.token, testAID, `{}`); code != 200 || len(hellos) != 1 || hellos[0] != "1:"+testAID {
		t.Fatalf("hello: %d %v", code, hellos)
	}
	start := time.Now()
	if code, _ := call("/i/0/note", be.token, testAID, `{"delay_ms": 150}`); code != 200 || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("note: %d after %v", code, time.Since(start))
	}
	if code, _ := call("/i/0/nope", be.token, testAID, `{}`); code != http.StatusNotFound {
		t.Fatalf("unknown capability: %d", code)
	}
	rx := be.since(t0)
	if len(rx) < 6 || rx[0].IX != "ix_1" || rx[0].Cap != "echo" || rx[0].Bytes != 10 || rx[0].Caller != testAID {
		t.Fatalf("rx log %+v", rx)
	}
	if len(be.since(time.Now().Add(time.Hour).UnixMicro())) != 0 {
		t.Fatal("rx log in the future")
	}
}

func TestConfig(t *testing.T) {
	be := &backend{sock: "/s/b.sock"}
	cfg := baseConfig("127.0.0.1:1", 0, be)
	merge(cfg, map[string]any{"modules": map[string]any{"p2p": map[string]any{"socket": "/x"}}, "name": "n"})
	mods := cfg["modules"].(map[string]any)
	if mods["service"] == nil || mods["p2p"] == nil || cfg["name"] != "n" {
		t.Fatalf("merge lost a key: %v", cfg)
	}
	if !wantsP2P(cfg) {
		t.Fatal("modules.p2p is a peer-to-peer configuration")
	}
	if wantsP2P(baseConfig("127.0.0.1:1", 0, be)) {
		t.Fatal("the base configuration has no peer-to-peer path")
	}
	if !wantsP2P(map[string]any{"peer": map[string]any{"enabled": true}}) || wantsP2P(map[string]any{"peer": map[string]any{"enabled": false}}) {
		t.Fatal("peer.enabled")
	}
	for _, raw := range []string{`{"identities": 65}`, `{"layout": "node"}`, `{"layout": "x"}`, `{"node_config": [1]}`} {
		if _, err := parseOptions(json.RawMessage(raw)); err == nil {
			t.Errorf("options %s accepted", raw)
		}
	}
	if o, err := parseOptions(json.RawMessage(`{"identities": 4, "stun": "x"}`)); err != nil || o.Identities != 4 {
		t.Fatalf("options: %v %+v", err, o)
	}
}

func TestBuildTags(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	_ = buildTags(self) // a test binary: whatever tags it has, it must not fail
	if buildTags(filepath.Join(t.TempDir(), "none")) != "" {
		t.Fatal("tags of a missing file")
	}
	if !hasTag("a, netbench", "netbench") || hasTag("netbenchx", "netbench") || hasTag("", "netbench") {
		t.Fatal("hasTag")
	}
}

func TestCallOutEvents(t *testing.T) {
	c := callOut{Confirmed: math.NaN(), Completed: math.NaN()}
	c.event("delivery", []byte(`{"delivery":"pending","wait":"home_unreachable"}`), 10)
	if c.Wait != "home_unreachable" || !math.IsNaN(c.Confirmed) || c.done("confirmed") {
		t.Fatalf("pending: %+v", c)
	}
	c.event("delivery", []byte(`{"delivery":"confirmed"}`), 20)
	if c.Confirmed != 20 || !c.done("confirmed") || c.done("both") {
		t.Fatalf("confirmed: %+v", c)
	}
	c.event("task", []byte(`{"status":{"state":"TASK_STATE_COMPLETED"},"metadata":{"anet.delivery":"confirmed"},
		"artifacts":[{"parts":[{"data":{"metrics":{"bytes":7},"status":"OK"}}]}]}`), 30)
	if c.Completed != 30 || c.Metrics["bytes"] != 7 || !c.done("both") || c.final() != nil {
		t.Fatalf("completed: %+v", c)
	}
	f := callOut{Confirmed: math.NaN(), Completed: math.NaN()}
	f.event("task", []byte(`{"status":{"state":"TASK_STATE_REJECTED"},"metadata":{"anet.reason":"not_allowed"}}`), 5)
	if err := f.final(); err == nil || !strings.Contains(err.Error(), "not_allowed") {
		t.Fatalf("rejected: %v", err)
	}
	g := callOut{Confirmed: math.NaN(), Completed: math.NaN()}
	g.event("task", []byte(`{"status":{"state":"TASK_STATE_SUBMITTED"},"metadata":{"anet.delivery":"confirmed"}}`), 3)
	if g.Confirmed != 3 || g.State != "" {
		t.Fatalf("snapshot: %+v", g)
	}
	r := c.result()
	if r["confirmed_ms"] != 20.0 || f.result()["completed_ms"] != nil {
		t.Fatalf("result: %v", r)
	}
}

// fakeDaemon answers /delegate and /tasks/events the way anet does.
func fakeDaemon(t *testing.T, events string, delegateStatus int) *daemon {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/delegate":
			w.WriteHeader(delegateStatus)
			_, _ = w.Write([]byte(`{"interaction_id":"ix_9","status":"queued"}`))
		case "/tasks/send":
			// The message must carry the capability call and the file
			// as a raw part.
			var req struct {
				To      string `json:"to"`
				Message struct {
					Role  string `json:"role"`
					ID    string `json:"messageId"`
					Parts []struct {
						Data     map[string]any `json:"data"`
						Raw      []byte         `json:"raw"`
						Filename string         `json:"filename"`
						Media    string         `json:"mediaType"`
					} `json:"parts"`
				} `json:"message"`
				Immediate bool `json:"return_immediately"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.To != testAID || !req.Immediate ||
				req.Message.Role != "ROLE_USER" || req.Message.ID == "" || len(req.Message.Parts) != 2 ||
				req.Message.Parts[0].Data["skill"] != "bench.sink" || len(req.Message.Parts[1].Raw) != 5 ||
				req.Message.Parts[1].Media != "application/octet-stream" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(delegateStatus)
			_, _ = w.Write([]byte(`{"id":"ix_10","contextId":"c","status":{"state":"TASK_STATE_SUBMITTED"}}`))
		case "/tasks/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(events))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "control_token.txt"), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &daemon{log: quietLog(), ctl: srv.URL, data: dir, hc: srv.Client()}
}

func TestDaemonCall(t *testing.T) {
	ev := ": keep-alive\n\nevent: task\ndata: {\"status\":{\"state\":\"TASK_STATE_SUBMITTED\"},\"metadata\":{\"anet.delivery\":\"pending\"}}\n\n" +
		"event: delivery\ndata: {\"delivery\":\"confirmed\",\"wait\":\"\"}\n\n" +
		"event: task\ndata: {\"status\":{\"state\":\"TASK_STATE_COMPLETED\"},\"metadata\":{},\"artifacts\":[{\"parts\":[{\"data\":{\"metrics\":{\"bytes\":3}}}]}]}\n\n"
	d := fakeDaemon(t, ev, 200)
	out, err := d.call(context.Background(), testAID, "bench.sink", map[string]any{"data": "AAAA"}, "both")
	if err != nil || out.IX != "ix_9" || math.IsNaN(out.Confirmed) || math.IsNaN(out.Completed) || out.Metrics["bytes"] != 3 {
		t.Fatalf("call: %v %+v", err, out)
	}
	out, err = d.call(context.Background(), testAID, "bench.echo", nil, "confirmed")
	if err != nil || math.IsNaN(out.Confirmed) || !math.IsNaN(out.Completed) {
		t.Fatalf("until confirmed: %v %+v", err, out)
	}
	// A stream that ends before the condition holds is an error.
	d2 := fakeDaemon(t, "event: task\ndata: {\"status\":{\"state\":\"TASK_STATE_WORKING\"}}\n\n", 200)
	if _, err := d2.call(context.Background(), testAID, "bench.echo", nil, "completed"); err == nil {
		t.Fatal("an unfinished stream was taken for a result")
	}
	d3 := fakeDaemon(t, "", 409)
	if _, err := d3.call(context.Background(), testAID, "bench.echo", nil, "completed"); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("a refused delegation: %v", err)
	}
}

func TestDaemonCallFile(t *testing.T) {
	ev := "event: delivery\ndata: {\"delivery\":\"confirmed\",\"wait\":\"\"}\n\n"
	d := fakeDaemon(t, ev, 200)
	out, err := d.callFile(context.Background(), testAID, "bench.sink", nil, []byte("12345"), "payload.bin", "confirmed")
	if err != nil || out.IX != "ix_10" || math.IsNaN(out.Submit) || math.IsNaN(out.Confirmed) {
		t.Fatalf("callFile: %v %+v", err, out)
	}
	if _, err := fakeDaemon(t, ev, 400).callFile(context.Background(), testAID, "bench.sink", nil, []byte("12345"), "p", "confirmed"); err == nil {
		t.Fatal("a refused send was taken")
	}
}

func TestAllowList(t *testing.T) {
	d := &daemon{data: t.TempDir()}
	if err := os.WriteFile(filepath.Join(d.data, "peers.allow"), []byte("bafyreiexistingentry0000"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := d.allow(testAID); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(d.data, "peers.allow"))
	if string(b) != "bafyreiexistingentry0000\n"+testAID+"\n" {
		t.Fatalf("peers.allow = %q", b)
	}
	if err := d.allow("not an aid"); err == nil {
		t.Fatal("a malformed AID was written")
	}
}

// protoClient drives a server through pipes.
type protoClient struct {
	t   *testing.T
	in  *io.PipeWriter
	out *bufio.Scanner
	mu  sync.Mutex
	id  int
}

func newProtoClient(t *testing.T) (*protoClient, chan int) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &server{out: outW, log: quietLog()}
	done := make(chan int, 1)
	go func() { done <- s.serve(inR); _ = outW.Close() }()
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	return &protoClient{t: t, in: inW, out: sc}, done
}

func (c *protoClient) call(op string, args map[string]any) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id++
	m := map[string]any{"id": c.id, "op": op}
	for k, v := range args {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
	for c.out.Scan() {
		var r map[string]any
		if err := json.Unmarshal(c.out.Bytes(), &r); err != nil {
			c.t.Fatalf("output is not JSON: %q", c.out.Text())
		}
		if r["id"] == float64(c.id) {
			return r
		}
	}
	c.t.Fatalf("%s: no answer", op)
	return nil
}

func TestProtocolErrors(t *testing.T) {
	c, done := newProtoClient(t)
	if r := c.call("dial", map[string]any{"addr": "x"}); r["ok"] != false || r["error"] != "not started" {
		t.Fatalf("before start: %v", r)
	}
	if r := c.call("stats", nil); r["ok"] != true {
		t.Fatalf("stats before start: %v", r)
	}
	if r := c.call("start", map[string]any{"role": "peer"}); r["ok"] != false || r["error"] != "needs_relay" {
		t.Fatalf("a peer without a relay: %v", r)
	}
	if r := c.call("start", map[string]any{"role": "peer", "relay": "anet-hub1:xx"}); r["ok"] != false {
		t.Fatalf("a bad relay addr: %v", r)
	}
	if r := c.call("start", map[string]any{"role": "x"}); r["ok"] != false {
		t.Fatalf("unknown role: %v", r)
	}
	if r := c.call("start", map[string]any{"role": "relay", "opts": map[string]any{"hub_bin": "/nonexistent/anet-hub"}}); r["ok"] != false ||
		!strings.Contains(r["error"].(string), "anet-hub") {
		t.Fatalf("missing hub binary: %v", r)
	}
	if _, err := c.in.Write([]byte("[1]\n")); err != nil {
		t.Fatal(err)
	}
	if !c.out.Scan() || !strings.Contains(c.out.Text(), `"ok":false`) {
		t.Fatalf("a line that is not an object: %q", c.out.Text())
	}
	if r := c.call("stop", nil); r["ok"] != true {
		t.Fatalf("stop: %v", r)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not exit after stop")
	}
}

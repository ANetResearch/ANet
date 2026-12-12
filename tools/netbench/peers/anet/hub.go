package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// hubRole is the relay role: one anet-hub on 127.0.0.1 with its own data
// directory, behind the counting proxy on the lab address.
type hubRole struct {
	log  *slog.Logger
	bin  string
	args []string
	work string
	data string
	keep bool

	port     int    // the hub's own port on 127.0.0.1
	listen   string // the proxy's address (ip:port)
	url      string // the base URL peers use
	aid      string
	px       *proxy
	upstream *url.URL

	mu   sync.Mutex
	proc *child
	ln   net.Listener
	srv  *http.Server
}

func startRelay(req *request, o options, log *slog.Logger) (role, result, error) {
	bin, err := o.binary(o.HubBin, "anet-hub")
	if err != nil {
		return nil, nil, err
	}
	work, err := o.mkWork("anh")
	if err != nil {
		return nil, nil, err
	}
	h := &hubRole{log: log, bin: bin, args: o.HubArgs, work: work, data: filepath.Join(work, "hub"), keep: o.Keep}
	fail := func(err error) (role, result, error) {
		h.shutdown()
		return nil, nil, err
	}
	if err := os.MkdirAll(h.data, 0o700); err != nil {
		return fail(err)
	}
	if h.port, err = freePort("127.0.0.1"); err != nil {
		return fail(err)
	}
	h.upstream = &url.URL{Scheme: "http", Host: joinHostPort("127.0.0.1", h.port)}
	h.px = newProxy(h.upstream, http.HandlerFunc(h.admin), log)
	ip := req.ListenIP
	if ip == "" {
		ip = "0.0.0.0"
	}
	port := 0
	if req.Port != nil {
		port = int(*req.Port)
	}
	if err := h.openListener(joinHostPort(ip, port)); err != nil {
		return fail(err)
	}
	_, p, _ := splitHostPort(h.ln.Addr().String())
	h.listen = joinHostPort(ip, p)
	h.url = "http://" + joinHostPort(advertised(ip), p)
	if err := h.startHub(); err != nil {
		return fail(err)
	}
	if h.aid, err = h.identity(); err != nil {
		return fail(err)
	}
	log.Info("hub up", "url", h.url, "aid", h.aid, "pid", h.proc.pid)
	return h, result{"peer_id": h.aid, "addr": encodeHub(hubAddr{URL: h.url, AID: h.aid}), "build_tags": buildTags(h.bin)}, nil
}

func (h *hubRole) openListener(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h.px, ReadHeaderTimeout: 30 * time.Second, ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelDebug)}
	h.mu.Lock()
	h.ln, h.srv = ln, srv
	h.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// startHub runs anet-hub on the data directory and waits until it answers.
func (h *hubRole) startHub() error {
	args := append([]string{"--addr", h.upstream.Host, "--data", h.data}, h.args...)
	c, err := startChild("anet-hub", h.bin, args, cleanEnv("HOME="+h.work), h.work, filepath.Join(h.work, "hub.log"))
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.proc = c
	h.mu.Unlock()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if c.exited() {
			return fmt.Errorf("anet-hub exited: %s", c.tail())
		}
		resp, err := http.Get(h.upstream.String() + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.stop(5 * time.Second)
	return fmt.Errorf("anet-hub did not answer within 30 s: %s", c.tail())
}

func (h *hubRole) identity() (string, error) {
	resp, err := http.Get(h.upstream.String() + "/hub/identity")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var v struct {
		AID string `json:"aid"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil || !validAID(v.AID) {
		return "", fmt.Errorf("hub identity: %v", err)
	}
	return v.AID, nil
}

// admin serves the bench's own routes on the proxy (never forwarded):
//
//	POST /_netbench/admit {"aid": "..."}   puts an AID on the hub's admission
//	                                       list (anet-hub admit), so that it
//	                                       registers without proof of work,
//	                                       quota or probation
func (h *hubRole) admin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/_netbench/admit" {
		http.NotFound(w, r)
		return
	}
	var v struct {
		AID string `json:"aid"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&v); err != nil || !validAID(v.AID) {
		http.Error(w, `{"error":"aid"}`, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin, "admit", "--data", h.data, v.AID)
	cmd.Env = cleanEnv("HOME=" + h.work)
	cmd.Dir = h.work
	if out, err := cmd.CombinedOutput(); err != nil {
		h.log.Warn("admit failed", "aid", v.AID, "err", err, "out", strings.TrimSpace(string(out)))
		http.Error(w, `{"error":"admit"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
}

func (h *hubRole) current() *child {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.proc
}

func (h *hubRole) dispatch(req *request) (result, error) {
	switch req.Op {
	case "hub_stats":
		return h.px.stats(req.Reset), nil
	case "hub_events":
		limit := 0
		if req.Limit != nil {
			limit = int(*req.Limit)
		}
		var since int64
		if req.SinceUS != nil {
			since = int64(*req.SinceUS)
		}
		ev := h.px.eventsSince(since, req.Route, limit)
		if ev == nil {
			ev = []event{}
		}
		return result{"events": ev}, nil
	case "hub_stop":
		return h.stopHub(req.Mode)
	case "hub_start":
		return h.restartHub()
	case "hub_federate":
		return h.federate(req.Peers)
	case "dial", "path", "wait_direct", "rtt", "send", "hold", "close":
		return nil, errors.New("unsupported for role relay")
	}
	return nil, fmt.Errorf("unknown op %q", req.Op)
}

// stopHub stops the hub process by its recorded PID. Mode "process" (the
// default) leaves the front answering 502, as nginx does in front of a hub
// that is down; mode "host" also closes the front, so that connections are
// refused.
func (h *hubRole) stopHub(mode string) (result, error) {
	switch mode {
	case "", "process", "host":
	default:
		return nil, fmt.Errorf("hub_stop: mode %q (process or host)", mode)
	}
	c := h.current()
	if c == nil || c.exited() {
		return nil, errors.New("hub_stop: the hub is not running")
	}
	t0 := time.Now()
	pid := c.pid
	c.stop(10 * time.Second)
	if mode == "host" {
		h.mu.Lock()
		srv := h.srv
		h.srv, h.ln = nil, nil
		h.mu.Unlock()
		if srv != nil {
			_ = srv.Close()
		}
	}
	return result{"pid": pid, "t_us": t0.UnixMicro(), "ms": ms(time.Since(t0))}, nil
}

func (h *hubRole) restartHub() (result, error) {
	if c := h.current(); c != nil && !c.exited() {
		return nil, errors.New("hub_start: the hub is running")
	}
	t0 := time.Now()
	h.mu.Lock()
	needFront := h.srv == nil
	h.mu.Unlock()
	if needFront {
		if err := h.openListener(h.listen); err != nil {
			return nil, err
		}
	}
	if err := h.startHub(); err != nil {
		return nil, err
	}
	return result{"pid": h.current().pid, "t_us": t0.UnixMicro(), "ms": ms(time.Since(t0))}, nil
}

// federate writes federation.json with the given relays as delivery peers
// and restarts the hub so that it reads it (anet-hub reads the file at
// start). Discovery and witnessing stay off: the bench needs forwarding.
func (h *hubRole) federate(peers []string) (result, error) {
	type fedPeer struct {
		AID      string `json:"aid"`
		Endpoint string `json:"endpoint"`
	}
	cfg := struct {
		Delivery  string    `json:"delivery"`
		Discovery string    `json:"discovery"`
		Witness   string    `json:"witness"`
		Home      string    `json:"home"`
		Peers     []fedPeer `json:"peers"`
	}{Delivery: "allowlist", Discovery: "off", Witness: "off", Home: h.url}
	for _, s := range peers {
		a, err := decodeHub(s)
		if err != nil {
			return nil, err
		}
		if a.AID == h.aid {
			continue
		}
		cfg.Peers = append(cfg.Peers, fedPeer{AID: a.AID, Endpoint: a.URL})
	}
	b, _ := json.MarshalIndent(cfg, "", " ")
	if err := os.WriteFile(filepath.Join(h.data, "federation.json"), append(b, '\n'), 0o600); err != nil {
		return nil, err
	}
	if c := h.current(); c != nil && !c.exited() {
		c.stop(10 * time.Second)
	}
	if _, err := h.restartHub(); err != nil {
		return nil, err
	}
	return result{"peers": len(cfg.Peers)}, nil
}

func (h *hubRole) stats() result {
	rss := int64(0)
	if c := h.current(); c != nil && !c.exited() {
		rss = rssKBOf(c.pid)
	}
	return result{"rss_kb": rss, "conns": h.px.open.Load(), "streams": 0,
		"wire": map[string]any{"tx": h.px.out.Load(), "rx": h.px.in.Load()}}
}

func (h *hubRole) shutdown() {
	h.mu.Lock()
	srv, c := h.srv, h.proc
	h.srv, h.ln = nil, nil
	h.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if c != nil {
		c.stop(10 * time.Second)
	}
	if !h.keep && h.work != "" {
		_ = os.RemoveAll(h.work)
	}
}

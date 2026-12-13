package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// daemon is one anet daemon (0.3.x: one process per identity) with its own
// HOME, data directory and control port, driven through its control API.
type daemon struct {
	log  *slog.Logger
	idx  int
	bin  string
	home string // HOME of the daemon; the data directory is home/.anet
	data string
	xdg  string // private XDG_RUNTIME_DIR, so no user-wide daemon pointer is written
	ctl  string // base URL of the control API
	aid  string
	hc   *http.Client

	tokenMu sync.Mutex
	token   string

	proc    *child
	allowMu sync.Mutex

	noPeer, peerSeen atomic.Bool // `anet node peer` missing / seen working
}

// baseConfig is the config.json every bench identity starts with: its
// control port, the bench capabilities on this peer's backend, and the
// default closed inbound policy with only bench.hello public (anyone may
// introduce itself; everything else needs the allow list).
// sinkFileMax bounds bench.sink's attachment: the node's own bound.
const sinkFileMax = 64 << 20

func baseConfig(ctlAddr string, idx int, be *backend) map[string]any {
	var caps []any
	for _, c := range benchCaps {
		caps = append(caps, map[string]any{"id": "bench." + c, "url": be.url(idx, c), "timeout_ms": 700000})
	}
	return map[string]any{
		"control_addr": ctlAddr,
		"modules": map[string]any{
			"service": map[string]any{"capabilities": caps, "token_file": be.tokenFile()},
		},
		"inbound": map[string]any{
			"policy": "closed",
			"public_capabilities": []any{
				map[string]any{"id": "bench.hello"},
				// bench.sink takes the payload of the throughput
				// acceptance as a binary attachment (8.4, rev 5), which a
				// capability call carries only when the capability is
				// published with a files admission (then every call
				// carries exactly that many files). allow_only keeps it to
				// the identities the contact exchange put on the allow
				// list. The base64 variant goes to bench.sink64, which is
				// not public.
				map[string]any{"id": "bench.sink", "allow_only": true,
					"per_caller_per_min": 600, "per_caller_inflight": 4, "max_inflight": 16,
					"files": map[string]any{"count": 1, "max_bytes": sinkFileMax, "types": []any{"application/octet-stream"}}},
			},
		},
	}
}

// merge copies src into dst; objects merge key by key, anything else
// replaces.
func merge(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				merge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

func newDaemon(log *slog.Logger, bin, work string, idx int, be *backend, extra map[string]any) (*daemon, error) {
	home := filepath.Join(work, fmt.Sprintf("i%d", idx))
	d := &daemon{log: log.With("identity", idx), idx: idx, bin: bin, home: home, data: filepath.Join(home, ".anet"),
		xdg: filepath.Join(work, "xdg"), hc: &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 16}}}
	for _, dir := range []string{d.data, d.xdg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	port, err := freePort("127.0.0.1")
	if err != nil {
		return nil, err
	}
	addr := joinHostPort("127.0.0.1", port)
	d.ctl = "http://" + addr
	cfg := baseConfig(addr, idx, be)
	merge(cfg, extra)
	b, _ := json.MarshalIndent(cfg, "", " ")
	if err := os.WriteFile(filepath.Join(d.data, "config.json"), append(b, '\n'), 0o600); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *daemon) env() []string {
	return cleanEnv("HOME="+d.home, "XDG_RUNTIME_DIR="+d.xdg)
}

// start runs `anet daemon` and waits until its control API answers and its
// identity exists.
func (d *daemon) start(ctx context.Context) error {
	c, err := startChild(fmt.Sprintf("anet[%d]", d.idx), d.bin, []string{"daemon"}, d.env(), d.home, filepath.Join(d.home, "daemon.out"))
	if err != nil {
		return err
	}
	d.proc = c
	for {
		if c.exited() {
			return fmt.Errorf("anet daemon exited: %s", c.tail())
		}
		if b, err := os.ReadFile(filepath.Join(d.data, "control_token.txt")); err == nil && len(bytes.TrimSpace(b)) > 0 {
			d.setToken(string(bytes.TrimSpace(b)))
			var st struct {
				AID string `json:"aid"`
			}
			if _, err := d.post(ctx, "/status", map[string]any{}, &st); err == nil && validAID(st.AID) {
				d.aid = st.AID
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("anet daemon did not answer: %w (%s)", ctx.Err(), c.tail())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (d *daemon) setToken(t string) {
	d.tokenMu.Lock()
	d.token = t
	d.tokenMu.Unlock()
}

func (d *daemon) bearer() string {
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()
	// The daemon may rewrite the token; read it again when it changed.
	if b, err := os.ReadFile(filepath.Join(d.data, "control_token.txt")); err == nil {
		if t := string(bytes.TrimSpace(b)); t != "" {
			d.token = t
		}
	}
	return d.token
}

// post sends one control request and decodes the JSON answer into out (when
// not nil). A non-2xx answer is an error carrying the body.
func (d *daemon) post(ctx context.Context, path string, in, out any) (int, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	return d.postRaw(ctx, path, b, out)
}

// postRaw posts a JSON body that is already encoded.
func (d *daemon) postRaw(ctx context.Context, path string, b []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.ctl+path, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+d.bearer())
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("%s: HTTP %d: %s", path, resp.StatusCode, excerpt(body))
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

func excerpt(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// status reads /status (which, unlike the task and inbox routes, does not
// make the daemon poll its hub).
func (d *daemon) status(ctx context.Context) (map[string]any, error) {
	var st map[string]any
	_, err := d.post(ctx, "/status", map[string]any{}, &st)
	return st, err
}

// register puts the identity on the hub's admission list through the bench
// front (/_netbench/admit; a hub without the front registers it after its
// proof of work instead), runs `anet hub-register` and waits until the
// daemon reports the hub registration.
func (d *daemon) register(ctx context.Context, hub hubAddr, name string) error {
	body, _ := json.Marshal(map[string]string{"aid": d.aid})
	if req, err := http.NewRequestWithContext(ctx, http.MethodPost, hub.URL+"/_netbench/admit", bytes.NewReader(body)); err == nil {
		req.Header.Set("Content-Type", "application/json")
		if resp, err := d.hc.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				d.log.Warn("the hub front did not admit the identity; registering with proof of work", "status", resp.StatusCode)
			}
		}
	}
	cmd := exec.CommandContext(ctx, d.bin, "hub-register", hub.URL, "--name", name)
	cmd.Env = append(d.env(), "ANET_DATA_DIR="+d.data)
	cmd.Dir = d.home
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("anet hub-register: %v: %s", err, excerpt(out))
	}
	for {
		st, err := d.status(ctx)
		if err == nil {
			if h, ok := st["hub"].(map[string]any); ok && h["state"] == "registered" {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the hub registration did not complete: %w (%s)", ctx.Err(), excerpt(out))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// allow puts an AID on the identity's allow list (peers.allow, read by the
// daemon on every decision), once.
func (d *daemon) allow(aid string) error {
	if !validAID(aid) {
		return errors.New("allow: not an AID")
	}
	d.allowMu.Lock()
	defer d.allowMu.Unlock()
	p := filepath.Join(d.data, "peers.allow")
	b, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == aid {
			return nil
		}
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		b = append(b, '\n')
	}
	b = append(b, aid+"\n"...)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// callOut is what one message (a capability call) did, as the sending node
// reported it. Times are milliseconds from the request; NaN when the event
// did not happen.
type callOut struct {
	IX        string
	T0        time.Time
	Submit    float64 // /delegate answered: sealed and handed to the outbox
	Confirmed float64 // the delivery state became confirmed (the dack verified)
	Completed float64 // the task completed: the result arrived
	State     string
	Wait      string // the last waiting reason the node reported
	Metrics   map[string]float64
	Wire      result // the link's bytes and the payload's time on it (msg with wire_dev)
}

func (c callOut) result() result {
	return result{"ix": c.IX, "t0_us": c.T0.UnixMicro(), "submit_ms": num(c.Submit), "confirmed_ms": num(c.Confirmed),
		"completed_ms": num(c.Completed), "state": c.State, "wait_reason": c.Wait}
}

// num writes NaN as null.
func num(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return f
}

// call sends one capability call and follows its task on the daemon's event
// stream (POST /tasks/events) until the condition until holds:
// "confirmed" (the delivery confirmation arrived), "completed" (the result
// arrived) or "both".
func (d *daemon) call(ctx context.Context, to, capability string, args map[string]any, until string) (callOut, error) {
	out := callOut{T0: time.Now(), Submit: math.NaN(), Confirmed: math.NaN(), Completed: math.NaN()}
	if args == nil {
		args = map[string]any{}
	}
	var del struct {
		IX string `json:"interaction_id"`
	}
	if _, err := d.post(ctx, "/delegate", map[string]any{"provider": to, "capability": capability, "args": args}, &del); err != nil {
		return out, err
	}
	out.IX = del.IX
	out.Submit = ms(time.Since(out.T0))
	if out.IX == "" {
		return out, errors.New("/delegate answered no interaction_id")
	}
	err := d.follow(ctx, &out, until)
	return out, err
}

func (c *callOut) done(until string) bool {
	conf, comp := !math.IsNaN(c.Confirmed), !math.IsNaN(c.Completed)
	switch until {
	case "confirmed":
		return conf || comp
	case "completed":
		return comp
	}
	return conf && comp
}

var terminalStates = map[string]bool{
	"TASK_STATE_COMPLETED": true, "TASK_STATE_FAILED": true, "TASK_STATE_REJECTED": true, "TASK_STATE_CANCELED": true,
}

// follow reads the task's server-sent events.
// callFile is call with one binary attachment (connectivity v2, 8.4, rev
// 5): an A2A message on /tasks/send whose parts are the capability call
// ({"skill", "args"}) and the file as a raw part. The control request
// carries the file base64 (JSON on the local socket); the envelope carries
// it as bytes. The request body is built before the clock starts, so T
// runs from the submit call, as the acceptance defines it.
func (d *daemon) callFile(ctx context.Context, to, capability string, args map[string]any, file []byte, name, until string) (callOut, error) {
	if args == nil {
		args = map[string]any{}
	}
	mid, err := randomID()
	if err != nil {
		return callOut{}, err
	}
	body, err := json.Marshal(map[string]any{
		"to": to,
		"message": map[string]any{
			"role": "ROLE_USER", "messageId": mid,
			"parts": []any{
				map[string]any{"data": map[string]any{"skill": capability, "args": args}},
				map[string]any{"raw": base64.StdEncoding.EncodeToString(file), "filename": name, "mediaType": "application/octet-stream"},
			},
		},
		"return_immediately": true,
	})
	if err != nil {
		return callOut{}, err
	}
	out := callOut{T0: time.Now(), Submit: math.NaN(), Confirmed: math.NaN(), Completed: math.NaN()}
	var task struct {
		ID string `json:"id"`
	}
	if _, err := d.postRaw(ctx, "/tasks/send", body, &task); err != nil {
		return out, err
	}
	out.IX = task.ID
	out.Submit = ms(time.Since(out.T0))
	if out.IX == "" {
		return out, errors.New("/tasks/send answered no task id")
	}
	err = d.follow(ctx, &out, until)
	return out, err
}

func randomID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "nb-" + hex.EncodeToString(b), nil
}

func (d *daemon) follow(ctx context.Context, out *callOut, until string) error {
	b, _ := json.Marshal(map[string]string{"task_id": out.IX})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.ctl+"/tasks/events", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.bearer())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := d.hc.Do(req)
	if err != nil {
		return d.waitErr(ctx, out, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("/tasks/events: HTTP %d: %s", resp.StatusCode, excerpt(body))
	}
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	var name string
	var data bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if out.done(until) || out.State != "" {
				return out.final()
			}
			return d.waitErr(ctx, out, fmt.Errorf("event stream ended: %v", err))
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if name != "" && data.Len() > 0 {
				now := ms(time.Since(out.T0))
				out.event(name, data.Bytes(), now)
				if out.done(until) {
					return out.final()
				}
				if out.State != "" { // terminal: the stream ends here
					return out.final()
				}
			}
			name = ""
			data.Reset()
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(line[len("data:"):], " "))
		}
	}
}

func (d *daemon) waitErr(ctx context.Context, out *callOut, err error) error {
	if ctx.Err() != nil {
		if out.Wait != "" {
			return fmt.Errorf("timeout (waiting: %s)", out.Wait)
		}
		return errors.New("timeout")
	}
	return err
}

// event applies one server-sent event at time now (ms from the request).
func (out *callOut) event(name string, data []byte, now float64) {
	switch name {
	case "delivery":
		var e struct {
			Delivery string `json:"delivery"`
			Wait     string `json:"wait"`
		}
		if json.Unmarshal(data, &e) != nil {
			return
		}
		if e.Wait != "" {
			out.Wait = e.Wait
		}
		if e.Delivery == "confirmed" && math.IsNaN(out.Confirmed) {
			out.Confirmed = now
		}
	case "task":
		var t struct {
			Status struct {
				State string `json:"state"`
			} `json:"status"`
			Metadata  map[string]any `json:"metadata"`
			Artifacts []struct {
				Parts []struct {
					Data struct {
						Metrics map[string]float64 `json:"metrics"`
						Status  string             `json:"status"`
						Message string             `json:"message"`
					} `json:"data"`
				} `json:"parts"`
			} `json:"artifacts"`
		}
		if json.Unmarshal(data, &t) != nil {
			return
		}
		if w, _ := t.Metadata["anet.delivery_wait"].(string); w != "" {
			out.Wait = w
		}
		if t.Metadata["anet.delivery"] == "confirmed" && math.IsNaN(out.Confirmed) {
			out.Confirmed = now
		}
		if !terminalStates[t.Status.State] {
			return
		}
		out.State = t.Status.State
		if t.Status.State == "TASK_STATE_COMPLETED" {
			out.Completed = now
			for _, a := range t.Artifacts {
				for _, p := range a.Parts {
					if p.Data.Metrics != nil {
						out.Metrics = p.Data.Metrics
					}
				}
			}
			return
		}
		if r, _ := t.Metadata["anet.reason"].(string); r != "" {
			out.Wait = r
		}
	}
}

func (out *callOut) final() error {
	if out.State != "" && out.State != "TASK_STATE_COMPLETED" {
		reason := out.Wait
		if reason == "" {
			reason = "no reason given"
		}
		return fmt.Errorf("the task ended %s (%s)", strings.ToLower(strings.TrimPrefix(out.State, "TASK_STATE_")), reason)
	}
	return nil
}

// counters reads the delivery counters of the identity (/status
// delivery.counters).
func (d *daemon) counters(ctx context.Context) map[string]float64 {
	st, err := d.status(ctx)
	if err != nil {
		return nil
	}
	del, _ := st["delivery"].(map[string]any)
	c, _ := del["counters"].(map[string]any)
	out := map[string]float64{}
	for k, v := range c {
		if f, ok := v.(float64); ok {
			out[k] = f
		}
	}
	return out
}

// stop asks the daemon to shut down through its control API and waits for
// the process; one that does not exit is signalled by its recorded PID.
// peerStatus runs `anet node peer --json` (ANet 0.4.0, section 4.1.9: the
// node's peer links and its node-level counters) with the daemon's
// environment. ok is false when the program has no such command, as anet
// 0.3.x has not; once a call has failed before any succeeded, the command is
// not tried again.
func (d *daemon) peerStatus(ctx context.Context) (map[string]any, bool) {
	if d.noPeer.Load() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.bin, "node", "peer", "--json")
	cmd.Env = append(d.env(), "ANET_DATA_DIR="+d.data)
	cmd.Dir = d.home
	out, err := cmd.Output()
	var m map[string]any
	if err == nil {
		err = json.Unmarshal(out, &m)
	}
	if err != nil {
		if !d.peerSeen.Load() {
			d.noPeer.Store(true)
		}
		return nil, false
	}
	d.peerSeen.Store(true)
	return m, true
}

// nodeCounters is the "counters" object of the peer status, numbers only.
func nodeCounters(st map[string]any) map[string]float64 {
	out := map[string]float64{}
	if c, ok := st["counters"].(map[string]any); ok {
		for k, v := range c {
			if f, ok := v.(float64); ok {
				out[k] = f
			}
		}
	}
	return out
}

func (d *daemon) stop() {
	if d.proc == nil || d.proc.exited() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _ = d.post(ctx, "/shutdown", map[string]any{}, nil)
	cancel()
	if d.proc.wait(15 * time.Second) {
		return
	}
	d.proc.stop(5 * time.Second)
}

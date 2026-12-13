package node

// control.go is the node control API (connectivity v2, 3.5.4): HTTP on control_addr, loopback
// only, JSON, bearer token <node>/control_token.txt read on every request, with the hardening of
// the identity control API (internal/daemon ctlsec.go):
//
//  1. The listener is loopback (node.json control_addr is refused otherwise, config.go).
//  2. Host must name this listener by a loopback name and its own port (DNS rebinding), else 421.
//  3. A request a browser marks as such (Origin, or Sec-Fetch-Site other than "none") is refused
//     403: no page of any origin may drive the node. anet's own clients send neither.
//  4. Every route but GET /ping needs "Authorization: Bearer <token>", compared in constant time
//     with the token file as it is now; a missing or unreadable file refuses everything (503).
//  5. Only POST with Content-Type application/json (or an empty body); bodies are at most 4 KiB
//     and decoded strictly: one object, known members only, nothing after it.
//
// GET /ping answers the listener challenge of internal/localpeer (a client on a system without a
// socket table proves the listener holds the token before it sends it) and says nothing else.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/localpeer"
	"github.com/ANetResearch/ANet/internal/loopguard"
	"github.com/ANetResearch/ANet/internal/safego"
)

// maxControlBody bounds a request body.
const maxControlBody = 4 << 10

// serve starts the control API on n.ln.
func (n *Node) serve() {
	n.srv = &http.Server{
		Handler:           n.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      90 * time.Second, // a start waits up to 30 s for the identity
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	ln := n.ln
	safego.Go(n.ctx, "node.control", func() {
		if err := n.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			n.logf("node: control API: %v", err)
		}
	})
}

// Handler is the control API's handler (exported for tests that drive it with httptest).
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /node/status", n.hStatus)
	mux.HandleFunc("POST /node/identities/start", n.hStart)
	mux.HandleFunc("POST /node/identities/stop", n.hStop)
	mux.HandleFunc("POST /node/hubs", n.hHubs)
	mux.HandleFunc("POST /node/peer", n.hPeer)
	mux.HandleFunc("POST /node/peer/rotate", n.hPeerRotate)
	mux.HandleFunc("POST /node/shutdown", n.hShutdown)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A panic while serving the node's own routes is the node layer's (nodeOwner: the process
		// ends); work for one identity inside a route is attributed to that identity (startLocked).
		safego.Run(n.ctx, "node.control-request", func() { n.guard(mux, w, r) })
	})
}

func (n *Node) guard(api http.Handler, w http.ResponseWriter, r *http.Request) {
	hdr := w.Header()
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Content-Security-Policy", "default-src 'none'; sandbox; frame-ancestors 'none'")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("Cache-Control", "no-store")
	port := loopguard.ListenerPort(r, n.ctlAddr)
	if !loopguard.AllowedHost(r.Host, port) {
		writeError(w, http.StatusMisdirectedRequest, "misdirected", "the node control API answers only to 127.0.0.1, localhost or [::1] on port "+port)
		return
	}
	if r.Header.Get("Origin") != "" || (r.Header.Get("Sec-Fetch-Site") != "" && r.Header.Get("Sec-Fetch-Site") != "none") {
		writeError(w, http.StatusForbidden, "cross_origin", "requests from a web page are refused")
		return
	}
	if r.URL.Path == "/ping" && r.Method == http.MethodGet {
		n.hPing(w, r)
		return
	}
	tok, err := ReadToken(n.l)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "no_token", "the node control token cannot be read")
		return
	}
	want := []byte("Bearer " + tok)
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method", "the node control API takes POST")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "content_type", "the body is JSON (Content-Type: application/json)")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBody)
	api.ServeHTTP(w, r)
}

// hPing answers the localpeer challenge; it carries nothing else.
func (n *Node) hPing(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"anet": true, "node": true}
	if tok, err := ReadToken(n.l); err == nil {
		if p, ok := localpeer.Answer(r, tok); ok {
			out["proof"] = p
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// decodeStrict reads the body into v: one JSON object with known members only and nothing after
// it; an empty body is {}.
func decodeStrict(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return errors.New("the body is too large or unreadable")
	}
	if len(bytes.TrimSpace(b)) == 0 {
		b = []byte("{}")
	}
	if bytes.TrimSpace(b)[0] != '{' {
		return errors.New("the body is not a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("the body does not read: " + err.Error())
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after the JSON object")
	}
	return nil
}

type empty struct{}

type nameBody struct {
	Name string `json:"name"`
}

func (n *Node) hStatus(w http.ResponseWriter, r *http.Request) {
	if err := decodeStrict(r, &empty{}); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, n.Status())
}

func (n *Node) hStart(w http.ResponseWriter, r *http.Request) {
	var b nameBody
	if err := decodeStrict(r, &b); err != nil || b.Name == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "the body is {\"name\": \"<identity>\"}")
		return
	}
	st, err := n.StartIdentity(b.Name)
	if err != nil {
		writeStartError(w, st, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"identity": st})
}

func (n *Node) hStop(w http.ResponseWriter, r *http.Request) {
	var b nameBody
	if err := decodeStrict(r, &b); err != nil || b.Name == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "the body is {\"name\": \"<identity>\"}")
		return
	}
	st, err := n.StopIdentity(b.Name)
	if err != nil {
		writeStartError(w, st, err)
		return
	}
	// The node ends when no identity runs (3.5.4); the client then waits for node.lock.
	writeJSON(w, http.StatusOK, map[string]any{"identity": st, "node_exiting": !n.anyRunning()})
}

func (n *Node) hHubs(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Refresh bool `json:"refresh"`
	}
	if err := decodeStrict(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	out := map[string]any{}
	if b.Refresh {
		ctx, cancel := contextWithTimeout(r, 30*time.Second)
		err := n.hubs.Refresh(ctx)
		cancel()
		if err != nil {
			out["refresh_error"] = oneLine(err)
		}
	}
	out["pool"] = n.hubs.Status()
	writeJSON(w, http.StatusOK, out)
}

func (n *Node) hPeer(w http.ResponseWriter, r *http.Request) {
	if err := decodeStrict(r, &empty{}); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	out := map[string]any{"peer": n.peerSummary()}
	if p := n.peerNow(); p != nil && n.peerStateNow() == "running" {
		st := p.Stats()
		out["stats"] = st
	}
	writeJSON(w, http.StatusOK, out)
}

// hPeerRotate is anet node rotate-peer-key (3.5.5).
func (n *Node) hPeerRotate(w http.ResponseWriter, r *http.Request) {
	if err := decodeStrict(r, &empty{}); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	id, err := n.rotatePeerKey()
	switch {
	case errors.Is(err, ErrPeerOff), errors.Is(err, ErrNoPeerRestart):
		writeError(w, http.StatusConflict, "peer_unavailable", err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "rotate_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"endpoint_id": endpointText(id), "peer": n.peerSummary()})
}

func (n *Node) hShutdown(w http.ResponseWriter, r *http.Request) {
	if err := decodeStrict(r, &empty{}); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "stopping"})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	n.logf("node: shutdown requested on the control API")
	n.shutdown(ExitOK)
}

func writeStartError(w http.ResponseWriter, st IdentityStatus, err error) {
	var se *StartError
	if errors.As(err, &se) {
		code := http.StatusConflict
		if se.Code == "name" {
			code = http.StatusBadRequest
		}
		writeJSON(w, code, map[string]any{"error": se.Error(), "code": se.Code, "sentences": se.Sentences, "identity": st})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": oneLine(err), "code": "failed", "identity": st})
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// contextWithTimeout bounds work done for one request.
func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}

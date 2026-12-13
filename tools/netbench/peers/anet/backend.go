package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The bench capabilities every identity of a peer offers. The daemon calls
// them through its service module (module/service) on this process's Unix
// socket; their arguments and answers are plain JSON.
//
//	bench.hello  public: the caller (X-ANet-Caller) is put on the allow list
//	             of the identity it called, so that the reply carries a
//	             contact credential; this is the contact exchange of dial
//	bench.echo   {"data": base64} -> {"data": the same, "bytes": n}
//	bench.sink   one binary attachment, in the service module's form for
//	             a call with files: {"args": {...}, "files": [{"name",
//	             "mime", "data_b64"}]} -> {"bytes": n, "file_bytes": n}
//	             (connectivity v2, 8.4, rev 5); published with a files
//	             admission of exactly one file
//	bench.sink64 {"data": base64} -> {"bytes": n}: the same bytes in the
//	             arguments (the base64 variant, reported only)
//	bench.note   {"delay_ms": n}  -> {"ok": true} after n ms: a message
//	             whose reply comes late, so that its confirmation can only
//	             travel the delivery-status path
var benchCaps = []string{"hello", "echo", "sink", "sink64", "note"}

const maxNoteDelay = 10 * time.Minute

// backend serves the bench capabilities and records when each call reached
// it (the end of the receiving node's pipeline).
type backend struct {
	log     *slog.Logger
	sock    string
	token   string
	ln      net.Listener
	srv     *http.Server
	onHello func(identity int, caller string) error

	mu sync.Mutex
	rx []rxEvent
}

// rxEvent is one call as it reached the backend; t_us is Unix microseconds
// of the shared wall clock.
type rxEvent struct {
	IX       string `json:"ix"`
	Cap      string `json:"cap"`
	Identity int    `json:"identity"`
	Caller   string `json:"caller,omitempty"`
	T        int64  `json:"t_us"`
	Bytes    int    `json:"bytes"`
}

const maxRx = 100000

func newBackend(dir string, log *slog.Logger, onHello func(int, string) error) (*backend, error) {
	tok := make([]byte, 24)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	b := &backend{log: log, sock: filepath.Join(dir, "b.sock"), token: hex.EncodeToString(tok), onHello: onHello}
	if err := os.WriteFile(filepath.Join(dir, "backend.token"), []byte(b.token+"\n"), 0o600); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", b.sock)
	if err != nil {
		return nil, err
	}
	b.ln = ln
	b.srv = &http.Server{Handler: b, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = b.srv.Serve(ln) }()
	return b, nil
}

func (b *backend) tokenFile() string { return filepath.Join(filepath.Dir(b.sock), "backend.token") }

// url is the service-module URL of one capability of one identity.
func (b *backend) url(identity int, capName string) string {
	return "unix://" + b.sock + ":/i/" + strconv.Itoa(identity) + "/" + capName
}

func (b *backend) close() {
	if b.srv != nil {
		_ = b.srv.Close()
	}
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t := time.Now()
	got := r.Header.Get("Authorization")
	if subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+b.token)) != 1 {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if r.Method != http.MethodPost || len(parts) != 3 || parts[0] != "i" {
		http.NotFound(w, r)
		return
	}
	idx, err := strconv.Atoi(parts[1])
	if err != nil || idx < 0 {
		http.NotFound(w, r)
		return
	}
	var args struct {
		Data    *string  `json:"data"`
		DelayMS *float64 `json:"delay_ms"`
		// A call with files: the arguments move under "args" and the files
		// follow, base64 on this local socket only (module/service).
		Args  json.RawMessage `json:"args"`
		Files []struct {
			Name    string `json:"name"`
			Mime    string `json:"mime"`
			DataB64 string `json:"data_b64"`
		} `json:"files"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<20))
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "body"})
		return
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &args); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad_args"})
			return
		}
	}
	n, fileBytes := 0, -1
	if args.Files != nil {
		fileBytes = 0
		for _, f := range args.Files {
			raw, err := base64.StdEncoding.DecodeString(f.DataB64)
			if err != nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad_file"})
				return
			}
			fileBytes += len(raw)
		}
		n = fileBytes
		if len(args.Args) > 0 {
			var inner struct {
				DelayMS *float64 `json:"delay_ms"`
			}
			if json.Unmarshal(args.Args, &inner) == nil {
				args.DelayMS = inner.DelayMS
			}
		}
	}
	if args.Data != nil {
		raw, err := base64.StdEncoding.DecodeString(*args.Data)
		if err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad_data"})
			return
		}
		n += len(raw)
	}
	caller := r.Header.Get("X-ANet-Caller")
	b.record(rxEvent{IX: r.Header.Get("X-ANet-Call"), Cap: parts[2], Identity: idx, Caller: caller, T: t.UnixMicro(), Bytes: n})
	switch parts[2] {
	case "hello":
		if !validAID(caller) {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "no_caller"})
			return
		}
		if err := b.onHello(idx, caller); err != nil {
			b.log.Warn("hello", "caller", caller, "err", err)
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": "busy"})
			return
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true})
	case "echo":
		data := ""
		if args.Data != nil {
			data = *args.Data
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"data": data, "bytes": n})
	case "sink", "sink64":
		out := map[string]any{"bytes": n}
		if fileBytes >= 0 {
			out["file_bytes"] = fileBytes
		}
		writeJSONStatus(w, http.StatusOK, out)
	case "note":
		d := time.Duration(0)
		if args.DelayMS != nil && *args.DelayMS > 0 {
			d = min(time.Duration(*args.DelayMS*float64(time.Millisecond)), maxNoteDelay)
		}
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true})
	default:
		http.NotFound(w, r)
	}
}

func (b *backend) record(e rxEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.rx) >= maxRx {
		b.rx = append(b.rx[:0], b.rx[maxRx/2:]...)
	}
	b.rx = append(b.rx, e)
}

// since returns the calls recorded at or after t (Unix microseconds).
func (b *backend) since(t int64) []rxEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []rxEvent{}
	for _, e := range b.rx {
		if e.T >= t {
			out = append(out, e)
		}
	}
	return out
}

func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

var errNoSuchIdentity = errors.New("no such identity")

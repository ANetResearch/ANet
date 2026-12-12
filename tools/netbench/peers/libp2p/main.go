// Command peer-libp2p is the go-libp2p bench peer of ANet-Network-Bench.
//
// It speaks the bench peer protocol (tools/netbench/PROTOCOL.md, version 1):
// requests arrive as JSON lines on standard input, responses and events
// leave as JSON lines on standard output, and logs go to standard error.
// One process holds one libp2p host, either an ordinary endpoint
// (role "peer") or a Circuit Relay v2 service (role "relay").
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"strings"
	"sync"
	"time"
)

func main() {
	stdio := flag.Bool("stdio", false, "serve the bench peer protocol on standard input and output")
	level := flag.String("log-level", "info", "standard error log level: debug, info, warn or error")
	flag.Parse()
	if !*stdio {
		fmt.Fprintln(os.Stderr, "usage: peer-libp2p --stdio [--log-level info]")
		os.Exit(2)
	}
	out := os.Stdout
	// Anything a library prints goes to the log, never into the protocol stream.
	os.Stdout = os.Stderr
	s := newServer(out, newLogger(*level))
	os.Exit(s.serve(os.Stdin))
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn", "warning":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

// request carries every argument any operation takes. Numbers are decoded
// as float64 so that a driver may send 65536 or 65536.0 alike.
type request struct {
	ID         json.RawMessage `json:"id"`
	Op         string          `json:"op"`
	Role       string          `json:"role"`
	ListenIP   string          `json:"listen_ip"`
	Port       *float64        `json:"port"`
	Relay      string          `json:"relay"`
	Direct     *bool           `json:"direct"`
	KeySeed    string          `json:"key_seed"`
	Opts       json.RawMessage `json:"opts"`
	Addr       string          `json:"addr"`
	TimeoutMS  *float64        `json:"timeout_ms"`
	Fresh      *bool           `json:"fresh"`
	Conn       string          `json:"conn"`
	Size       *float64        `json:"size"`
	Count      *float64        `json:"count"`
	IntervalMS *float64        `json:"interval_ms"`
	Bytes      *float64        `json:"bytes"`
	Chunk      *float64        `json:"chunk"`
	Streams    *float64        `json:"streams"`
}

// result is the body of a successful response, without id and ok.
type result map[string]any

var errNotStarted = errors.New("not started")

type server struct {
	out   io.Writer
	outMu sync.Mutex
	log   *slog.Logger

	mu   sync.Mutex
	node *node
}

func newServer(out io.Writer, log *slog.Logger) *server {
	return &server{out: out, log: log}
}

// serve reads requests until standard input closes or stop arrives, and
// returns the process exit code. start runs before the next line is read,
// so that requests pipelined behind it find the endpoint; every other
// operation runs concurrently and answers when done.
func (s *server) serve(in io.Reader) int {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		req := new(request)
		if err := json.Unmarshal(line, req); err != nil {
			s.emit(map[string]any{"event": "log", "level": "error", "msg": "unreadable request: " + err.Error()})
			continue
		}
		switch req.Op {
		case "start":
			res, err := s.start(req)
			s.reply(req.ID, res, err)
		case "stop":
			s.reply(req.ID, result{}, nil)
			s.shutdown()
			return 0
		default:
			go func() {
				res, err := s.dispatch(req)
				s.reply(req.ID, res, err)
			}()
		}
	}
	if err := sc.Err(); err != nil {
		s.log.Error("reading standard input", "err", err)
	}
	s.shutdown()
	return 0
}

func (s *server) start(req *request) (result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node != nil {
		return nil, errors.New("already started")
	}
	n, res, err := startNode(req, s.log, s.emit)
	if err != nil {
		return nil, err
	}
	s.node = n
	return res, nil
}

func (s *server) current() *node {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node
}

func (s *server) dispatch(req *request) (result, error) {
	n := s.current()
	if req.Op == "stats" {
		return stats(n), nil
	}
	if n == nil {
		return nil, errNotStarted
	}
	switch req.Op {
	case "dial":
		return n.dial(req)
	case "path":
		return n.path(req)
	case "wait_direct":
		return n.waitDirect(req)
	case "rtt":
		return n.rtt(req)
	case "send":
		return n.send(req)
	case "hold":
		return n.hold(req)
	case "close":
		return n.closeConn(req)
	}
	return nil, fmt.Errorf("unknown op %q", req.Op)
}

// shutdown closes the endpoint; a host that does not close within five
// seconds is abandoned, since the process exits next.
func (s *server) shutdown() {
	n := s.current()
	if n == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		n.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.log.Warn("host did not close within 5 s")
	}
}

func (s *server) reply(id json.RawMessage, res result, err error) {
	if id == nil {
		id = json.RawMessage("null")
	}
	if err != nil {
		s.emit(map[string]any{"id": id, "ok": false, "error": err.Error()})
		return
	}
	m := make(map[string]any, len(res)+2)
	for k, v := range res {
		m[k] = v
	}
	m["id"] = id
	m["ok"] = true
	s.emit(m)
}

// emit writes one JSON object as one line; it is safe for concurrent use.
func (s *server) emit(m map[string]any) {
	b, err := json.Marshal(m)
	if err != nil {
		s.log.Error("encoding output", "err", err)
		return
	}
	b = append(b, '\n')
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if _, err := s.out.Write(b); err != nil {
		s.log.Error("writing standard output", "err", err)
	}
}

// ms converts a duration to milliseconds, rounded to the microsecond.
func ms(d time.Duration) float64 {
	return math.Round(float64(d.Nanoseconds())/1e3) / 1e3
}

// intArg reads an optional integer argument within [lo, hi].
func intArg(name string, v *float64, def, lo, hi int64) (int64, error) {
	if v == nil {
		return def, nil
	}
	f := *v
	if f != math.Trunc(f) || f < float64(lo) || f > float64(hi) {
		return 0, fmt.Errorf("%s must be an integer in [%d, %d]", name, lo, hi)
	}
	return int64(f), nil
}

// durationArg reads an optional millisecond argument.
func durationArg(name string, v *float64, def time.Duration) (time.Duration, error) {
	if v == nil {
		return def, nil
	}
	if *v < 0 || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return 0, fmt.Errorf("%s must be a non-negative number", name)
	}
	return time.Duration(*v * float64(time.Millisecond)), nil
}

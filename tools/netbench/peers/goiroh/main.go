// Command peer-goiroh is the go-iroh bench peer of ANet-Network-Bench.
//
// It speaks the bench peer protocol (tools/netbench/PROTOCOL.md, version 1):
// requests arrive as JSON lines on standard input, responses and events
// leave as JSON lines on standard output, and logs go to standard error.
// One process holds one go-iroh endpoint (role "peer") or one in-process
// iroh relay server (role "relay").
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
	"strconv"
	"strings"
	"sync"
	"time"
)

// version is the go-iroh release this peer is built against; build.sh and
// go.mod pin the same one.
const version = "peer-goiroh 0.1.0 (go-iroh v0.6.1, protocol 1)"

func main() {
	stdio := flag.Bool("stdio", false, "serve the bench peer protocol on standard input and output")
	level := flag.String("log-level", "info", "standard error log level: debug, info, warn or error")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if !*stdio {
		fmt.Fprintln(os.Stderr, "usage: peer-goiroh --stdio [--log-level info]")
		os.Exit(2)
	}
	out := os.Stdout
	// Anything a library prints goes to the log, never into the protocol stream.
	os.Stdout = os.Stderr
	log := newLogger(*level)
	slog.SetDefault(log)
	s := newServer(out, log)
	os.Exit(s.serve(os.Stdin))
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug", "trace":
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

// role is what start created: an endpoint or a relay.
type role interface {
	stats() result
	shutdown()
}

type server struct {
	out   io.Writer
	outMu sync.Mutex
	log   *slog.Logger

	mu   sync.Mutex
	role role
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
		if err := json.Unmarshal(line, req); err != nil || line[0] != '{' {
			msg := "request is not a JSON object"
			if err != nil {
				msg = "invalid JSON: " + err.Error()
			}
			s.reply(nil, nil, errors.New(msg))
			continue
		}
		switch req.Op {
		case "start":
			res, err := s.start(req)
			s.reply(req.ID, res, err)
		case "stop":
			s.shutdown()
			s.reply(req.ID, result{}, nil)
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
	if s.role != nil {
		return nil, errors.New("already started")
	}
	var (
		r   role
		res result
		err error
	)
	switch req.Role {
	case "", "peer":
		r, res, err = startPeer(req, s.log, s.emit)
	case "relay":
		r, res, err = startRelay(req, s.log)
	default:
		return nil, fmt.Errorf("unknown role %q", req.Role)
	}
	if err != nil {
		return nil, err
	}
	s.role = r
	return res, nil
}

func (s *server) current() role {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.role
}

func (s *server) dispatch(req *request) (result, error) {
	r := s.current()
	if req.Op == "stats" {
		if r == nil {
			return result{"rss_kb": rssKB(), "conns": 0, "streams": 0, "wire": nil}, nil
		}
		return r.stats(), nil
	}
	if r == nil {
		return nil, errNotStarted
	}
	n, ok := r.(*node)
	if !ok {
		switch req.Op {
		case "dial", "path", "wait_direct", "rtt", "send", "hold", "close":
			return nil, errors.New("unsupported for role relay")
		}
		return nil, fmt.Errorf("unknown op %q", req.Op)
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

// shutdown closes the endpoint or relay; one that does not close within
// five seconds is abandoned, since the process exits next.
func (s *server) shutdown() {
	r := s.current()
	if r == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		r.shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.log.Warn("endpoint did not close within 5 s")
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

// rssKB reads VmRSS from /proc/self/status (Linux); nil elsewhere.
func rssKB() any {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(v)
			if len(f) >= 1 {
				if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					return kb
				}
			}
		}
	}
	return nil
}

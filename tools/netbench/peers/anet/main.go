// Command peer-anet is the anet bench peer of ANet-Network-Bench. It
// measures the product, not a transport: role "relay" runs an anet-hub
// behind a counting front, role "peer" runs anet daemons registered at that
// hub, and every exchange between peers is an ANet message (a capability
// call to a bench service the peer serves itself) carried by whatever path
// the daemons choose: today the hub mailbox.
//
// It speaks the bench peer protocol (tools/netbench/PROTOCOL.md, version 1,
// with the additions of section "Hub-based stacks"): requests arrive as JSON
// lines on standard input, responses and events leave as JSON lines on
// standard output, and logs go to standard error.
package main

import (
	"bufio"
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const version = "peer-anet 0.1.0 (anet daemon and anet-hub as child processes, protocol 1)"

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
		fmt.Fprintln(os.Stderr, "usage: peer-anet --stdio [--log-level info]")
		os.Exit(2)
	}
	out := os.Stdout
	os.Stdout = os.Stderr
	log := newLogger(*level)
	slog.SetDefault(log)
	s := &server{out: out, log: log}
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

// request carries every argument any operation takes.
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

	// Operations of this stack only (README, "Operations of the anet stack").
	Reset    bool     `json:"reset"`
	SinceUS  *float64 `json:"since_us"`
	Route    string   `json:"route"`
	Limit    *float64 `json:"limit"`
	Mode     string   `json:"mode"`
	Peers    []string `json:"peers"`
	Cap      string   `json:"cap"`
	WireDev  string   `json:"wire_dev"` // msg: follow this interface's byte counters (lab: eth0)
	DelayMS  *float64 `json:"delay_ms"`
	Wait     string   `json:"wait"`
	From     *float64 `json:"from"`
	Identity *float64 `json:"identity"`
}

type result map[string]any

var errNotStarted = errors.New("not started")

// options are the stack options of start (opts). Unknown keys are ignored,
// as the protocol asks; the keys are listed in the README.
type options struct {
	AnetBin    string          `json:"anet_bin"`
	HubBin     string          `json:"hub_bin"`
	Workdir    string          `json:"workdir"`
	Keep       bool            `json:"keep"`
	Identities int             `json:"identities"`
	Layout     string          `json:"layout"`
	NodeConfig json.RawMessage `json:"node_config"`
	HubArgs    []string        `json:"hub_args"`
	Standby    []string        `json:"standby"`
	Name       string          `json:"name"`
}

func parseOptions(raw json.RawMessage) (options, error) {
	var o options
	if len(raw) == 0 || string(raw) == "null" {
		return o, nil
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return o, fmt.Errorf("opts: %w", err)
	}
	if o.Identities < 0 || o.Identities > 64 {
		return o, errors.New("opts.identities must be in [1, 64]")
	}
	switch o.Layout {
	case "", "identity":
	case "node":
		return o, errors.New(`opts.layout "node" (one node process for several identities) needs anet 0.4.0; this configuration runs one daemon per identity`)
	default:
		return o, fmt.Errorf("opts.layout %q (identity or node)", o.Layout)
	}
	if len(o.NodeConfig) > 0 && string(o.NodeConfig) != "null" {
		var m map[string]any
		if err := json.Unmarshal(o.NodeConfig, &m); err != nil {
			return o, errors.New("opts.node_config must be a JSON object")
		}
	}
	return o, nil
}

// binary resolves a program: the option when set, else the file of that
// name beside this executable (build.sh puts anet and anet-hub there).
func (o options) binary(opt, name string) (string, error) {
	p := opt
	if p == "" {
		self, err := os.Executable()
		if err != nil {
			return "", err
		}
		p = filepath.Join(filepath.Dir(self), name)
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w (build.sh builds it beside peer-anet; or set opts.%s)", name, err, strings.ReplaceAll(name, "-", "_")+"_bin")
	}
	if st.IsDir() || st.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s: %s is not an executable file", name, p)
	}
	return p, nil
}

// buildTags returns the build tags a Go program was built with ("" when
// none or unknown).
func buildTags(path string) string {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == "-tags" {
			return s.Value
		}
	}
	return ""
}

func hasTag(tags, tag string) bool {
	for _, t := range strings.Split(tags, ",") {
		if strings.TrimSpace(t) == tag {
			return true
		}
	}
	return false
}

// mkWork makes this process's private work directory.
func (o options) mkWork(prefix string) (string, error) {
	parent := o.Workdir
	if parent == "" {
		parent = os.TempDir()
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, prefix)
}

// role is what start created: a relay (hub) or a peer (node).
type role interface {
	dispatch(req *request) (result, error)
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

func (s *server) serve(in io.Reader) int {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 256<<20)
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
	o, err := parseOptions(req.Opts)
	if err != nil {
		return nil, err
	}
	var (
		r   role
		res result
	)
	switch req.Role {
	case "", "peer":
		r, res, err = startNode(req, o, s.log)
	case "relay":
		r, res, err = startRelay(req, o, s.log)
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
			return result{"rss_kb": 0, "conns": 0, "streams": 0, "wire": nil}, nil
		}
		return r.stats(), nil
	}
	if r == nil {
		return nil, errNotStarted
	}
	return r.dispatch(req)
}

// shutdown stops the role and its children; children that do not stop
// within their grace periods are killed by their recorded PIDs.
func (s *server) shutdown() {
	s.mu.Lock()
	r := s.role
	s.role = nil
	s.mu.Unlock()
	if r != nil {
		r.shutdown()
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

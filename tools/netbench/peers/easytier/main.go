// Command peer-easytier is the EasyTier bench peer of ANet-Network-Bench.
//
// It implements the peer protocol of tools/netbench/PROTOCOL.md for the
// EasyTier stack. EasyTier is a VPN-style mesh written in Rust, and this
// program does not link it: each process runs one easytier-core child
// without a TUN device, serves the E, S and H stream services on a loopback
// TCP port that easytier-core exposes on the node's virtual IPv4 address,
// and reaches other peers through the SOCKS5 server of its own
// easytier-core. Path, latency and traffic figures come from easytier-cli.
// README.md describes the mapping in full.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
)

func main() {
	stdio := flag.Bool("stdio", false, "serve the bench peer protocol on standard input and output")
	level := flag.String("log-level", "info", "log level for standard error: debug, info, warn or error")
	flag.Parse()
	if !*stdio {
		fmt.Fprintln(os.Stderr, "usage: peer-easytier --stdio [--log-level info]")
		os.Exit(2)
	}
	lv, ok := parseLevel(*level)
	if !ok {
		fmt.Fprintf(os.Stderr, "peer-easytier: unknown log level %q\n", *level)
		os.Exit(2)
	}
	p := newPeer(os.Stdout, lv)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		s := <-sigs
		p.logf(levelInfo, "signal %v: stopping", s)
		p.shutdown()
		os.Exit(1)
	}()
	os.Exit(p.run(os.Stdin))
}

// Log levels for standard error.
const (
	levelDebug = iota
	levelInfo
	levelWarn
	levelError
)

func parseLevel(s string) (int, bool) {
	switch strings.ToLower(s) {
	case "debug":
		return levelDebug, true
	case "info", "":
		return levelInfo, true
	case "warn", "warning":
		return levelWarn, true
	case "error":
		return levelError, true
	}
	return 0, false
}

// request carries every argument of every operation; each operation reads
// the ones it defines.
type request struct {
	ID         *int64          `json:"id"`
	Op         string          `json:"op"`
	Role       string          `json:"role"`
	ListenIP   string          `json:"listen_ip"`
	Port       int             `json:"port"`
	Relay      string          `json:"relay"`
	Direct     *bool           `json:"direct"`
	KeySeed    string          `json:"key_seed"`
	Opts       json.RawMessage `json:"opts"`
	Addr       string          `json:"addr"`
	TimeoutMS  *float64        `json:"timeout_ms"`
	Fresh      *bool           `json:"fresh"`
	Conn       string          `json:"conn"`
	Size       *int            `json:"size"`
	Count      *int            `json:"count"`
	IntervalMS float64         `json:"interval_ms"`
	Bytes      *int64          `json:"bytes"`
	Chunk      *int            `json:"chunk"`
	Streams    *int            `json:"streams"`
}

// result is the operation-specific part of a successful response.
type result map[string]any

// emitter writes one JSON object per line to standard output.
type emitter struct {
	mu sync.Mutex
	w  *bufio.Writer
}

func (e *emitter) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{"event":"log","level":"error","msg":"response could not be encoded"}`)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.w.Write(b)
	e.w.WriteByte('\n')
	e.w.Flush()
}

// run reads requests until standard input closes or a stop request arrives.
func (p *peer) run(in io.Reader) int {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			var bare struct {
				ID *int64 `json:"id"`
			}
			if json.Unmarshal(line, &bare) == nil && bare.ID != nil {
				p.answer(bare.ID, nil, fmt.Errorf("malformed request: %v", err))
			} else {
				p.logf(levelWarn, "ignored a malformed request line: %v", err)
			}
			continue
		}
		if req.ID == nil {
			p.logf(levelWarn, "ignored a request without an id (op %q)", req.Op)
			continue
		}
		switch req.Op {
		case "stop":
			p.shutdown()
			p.answer(req.ID, result{}, nil)
			return 0
		case "start":
			if !p.startSeen.CompareAndSwap(false, true) {
				p.answer(req.ID, nil, fmt.Errorf("start was already sent"))
				continue
			}
			go func() {
				res, err := p.start(&req)
				p.startErr = err
				close(p.started)
				p.answer(req.ID, res, err)
			}()
		default:
			go p.handle(&req)
		}
	}
	if err := sc.Err(); err != nil {
		p.logf(levelWarn, "standard input: %v", err)
	}
	p.logf(levelInfo, "standard input closed: stopping")
	p.shutdown()
	return 0
}

// handle runs one request other than start and stop.
func (p *peer) handle(req *request) {
	if !p.startSeen.Load() {
		if req.Op == "stats" {
			p.answer(req.ID, p.stats(), nil)
			return
		}
		p.answer(req.ID, nil, fmt.Errorf("not started"))
		return
	}
	<-p.started
	if p.startErr != nil {
		p.answer(req.ID, nil, fmt.Errorf("start failed: %v", p.startErr))
		return
	}
	var (
		res result
		err error
	)
	switch req.Op {
	case "stats":
		res = p.stats()
	case "dial":
		res, err = p.dial(req)
	case "path":
		res, err = p.pathOf(req)
	case "wait_direct":
		res, err = p.waitDirect(req)
	case "rtt":
		res, err = p.rtt(req)
	case "send":
		res, err = p.send(req)
	case "hold":
		res, err = p.hold(req)
	case "close":
		res, err = p.closeConn(req)
	default:
		err = fmt.Errorf("unknown op %q", req.Op)
	}
	p.answer(req.ID, res, err)
}

// answer writes the response to one request.
func (p *peer) answer(id *int64, res result, err error) {
	out := map[string]any{"id": *id}
	if err != nil {
		out["ok"] = false
		out["error"] = err.Error()
		p.out.send(out)
		return
	}
	for k, v := range res {
		out[k] = v
	}
	out["ok"] = true
	p.out.send(out)
}

// event writes an event line.
func (p *peer) event(v map[string]any) { p.out.send(v) }

// logf writes a log line to standard error at or above the chosen level.
func (p *peer) logf(level int, format string, args ...any) {
	if level < p.level {
		return
	}
	names := [...]string{"debug", "info", "warn", "error"}
	fmt.Fprintf(os.Stderr, "peer-easytier %s: %s\n", names[level], fmt.Sprintf(format, args...))
}

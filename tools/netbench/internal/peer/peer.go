// Package peer drives one bench peer process over the line protocol in
// PROTOCOL.md: it starts the process, sends requests, matches responses by
// id and stops the process again.
//
// Only processes this package started are ever signalled, by the numeric
// PID it recorded. A peer that runs in a network namespace is started
// through sudo; it is stopped by closing its standard input (the protocol
// requires the peer to exit then) and, failing that, by signalling the
// recorded PID through sudo.
package peer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// Options says how to start a peer.
type Options struct {
	Bin   string    // the peer program
	NetNS string    // network namespace to run in ("" for the current one)
	User  string    // user the peer runs as inside a namespace (sudo -u)
	Log   io.Writer // the peer's standard error; nil discards it
	Label string    // prefix for log lines
}

// Proc is one running peer.
type Proc struct {
	Label  string
	PID    int
	PeerID string
	Addr   string

	cmd     *exec.Cmd
	sudo    bool
	stdin   io.WriteCloser
	wmu     sync.Mutex
	mu      sync.Mutex
	next    int
	waiting map[int]chan map[string]any
	events  chan map[string]any
	exited  chan struct{}
	exitErr error
}

// Start launches the peer. The process is placed in its own process group
// so that a terminal interrupt aimed at the driver does not reach it first.
func Start(o Options) (*Proc, error) {
	var cmd *exec.Cmd
	sudo := o.NetNS != ""
	if sudo {
		user := o.User
		if user == "" {
			user = os.Getenv("USER")
		}
		cmd = exec.Command("sudo", "-n", "ip", "netns", "exec", o.NetNS,
			"sudo", "-n", "-u", user, "--", o.Bin, "--stdio")
	} else {
		cmd = exec.Command(o.Bin, "--stdio")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if o.Log != nil {
		cmd.Stderr = &prefixWriter{w: o.Log, prefix: o.Label + ": "}
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", o.Bin, err)
	}
	p := &Proc{
		Label: o.Label, PID: cmd.Process.Pid, cmd: cmd, sudo: sudo, stdin: in,
		waiting: map[int]chan map[string]any{}, events: make(chan map[string]any, 256),
		exited: make(chan struct{}),
	}
	go p.read(out)
	go func() { p.exitErr = cmd.Wait(); close(p.exited) }()
	liveMu.Lock()
	live[p] = struct{}{}
	liveMu.Unlock()
	return p, nil
}

// The peers this driver started and has not stopped yet.
var (
	liveMu sync.Mutex
	live   = map[*Proc]struct{}{}
)

// StopAll stops every peer this driver started and has not stopped, all at
// once. The driver calls it when it is interrupted, so that no peer outlives
// the run.
func StopAll() {
	liveMu.Lock()
	ps := make([]*Proc, 0, len(live))
	for p := range live {
		ps = append(ps, p)
	}
	liveMu.Unlock()
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func() { defer wg.Done(); p.Stop() }()
	}
	wg.Wait()
}

func (p *Proc) read(out io.Reader) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue // the protocol allows nothing else on stdout; ignore noise rather than stall
		}
		if idv, ok := m["id"]; ok {
			id := int(num(idv))
			p.mu.Lock()
			ch := p.waiting[id]
			delete(p.waiting, id)
			p.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		select {
		case p.events <- m:
		default: // events are informational; a full buffer drops the oldest kind of news
		}
	}
	p.mu.Lock()
	for id, ch := range p.waiting {
		close(ch)
		delete(p.waiting, id)
	}
	p.mu.Unlock()
}

// Events returns the channel of events the peer sent.
func (p *Proc) Events() <-chan map[string]any { return p.events }

// ErrUnsupported is returned when the peer answers "unsupported".
var ErrUnsupported = errors.New("unsupported")

// ErrNeedsRelay is returned when a peer answers "needs_relay" to a start
// without a relay: its stack cannot run a peer without one (PROTOCOL.md,
// "Hub-based stacks").
var ErrNeedsRelay = errors.New("needs_relay")

// Call sends one request and waits for its response.
func (p *Proc) Call(ctx context.Context, op string, args map[string]any, timeout time.Duration) (map[string]any, error) {
	p.mu.Lock()
	p.next++
	id := p.next
	ch := make(chan map[string]any, 1)
	p.waiting[id] = ch
	p.mu.Unlock()
	req := map[string]any{"id": id, "op": op}
	for k, v := range args {
		req[k] = v
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	p.wmu.Lock()
	_, err = p.stdin.Write(append(b, '\n'))
	p.wmu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("%s %s: write: %w", p.Label, op, err)
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("%s %s: the peer exited", p.Label, op)
		}
		if ok, _ := m["ok"].(bool); !ok {
			msg, _ := m["error"].(string)
			switch msg {
			case "unsupported":
				return m, ErrUnsupported
			case "needs_relay":
				return m, ErrNeedsRelay
			}
			return m, fmt.Errorf("%s %s: %s", p.Label, op, msg)
		}
		return m, nil
	case <-t.C:
		p.mu.Lock()
		delete(p.waiting, id)
		p.mu.Unlock()
		return nil, fmt.Errorf("%s %s: no answer within %s", p.Label, op, timeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Stop asks the peer to stop, closes its input and waits; a peer that does
// not exit within the grace period is signalled by its recorded PID.
func (p *Proc) Stop() {
	defer func() {
		liveMu.Lock()
		delete(live, p)
		liveMu.Unlock()
	}()
	_, _ = p.Call(context.Background(), "stop", nil, 3*time.Second)
	_ = p.stdin.Close()
	select {
	case <-p.exited:
		return
	case <-time.After(5 * time.Second):
	}
	p.signal(syscall.SIGTERM)
	select {
	case <-p.exited:
		return
	case <-time.After(5 * time.Second):
	}
	p.signal(syscall.SIGKILL)
	<-p.exited
}

func (p *Proc) signal(sig syscall.Signal) {
	if p.sudo {
		// The recorded PID is the root-owned sudo process; sudo relays the
		// signal to the peer it started.
		_ = exec.Command("sudo", "-n", "kill", "-"+strconv.Itoa(int(sig)), strconv.Itoa(p.PID)).Run()
		return
	}
	_ = p.cmd.Process.Signal(sig)
}

// Exited reports whether the process has ended.
func (p *Proc) Exited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case json.Number:
		f, _ := x.Float64()
		return f
	case int:
		return float64(x)
	}
	return 0
}

// Num reads a number from a response.
func Num(m map[string]any, k string) (float64, bool) {
	v, ok := m[k]
	if !ok || v == nil {
		return 0, false
	}
	switch v.(type) {
	case float64, json.Number, int:
		return num(v), true
	}
	return 0, false
}

// Str reads a string from a response.
func Str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

type prefixWriter struct {
	mu     sync.Mutex
	w      io.Writer
	prefix string
	buf    []byte
}

func (w *prefixWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := indexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		_, _ = fmt.Fprintf(w.w, "%s%s\n", w.prefix, w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	return len(b), nil
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

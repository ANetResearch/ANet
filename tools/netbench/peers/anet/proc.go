package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// child is one program this peer started (an anet daemon or an anet-hub).
// It is signalled only by the PID recorded at start, never by name.
type child struct {
	name string
	cmd  *exec.Cmd
	pid  int
	log  *tailBuffer

	done chan struct{}
	err  error
}

// startChild runs bin with args in dir, with env as its whole environment.
// Standard input is empty; standard output and error go to logPath (when
// set) and to a small tail kept for error messages.
func startChild(name, bin string, args, env []string, dir, logPath string) (*child, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = childAttr()
	tail := &tailBuffer{max: 4096}
	var out io.Writer = tail
	var f *os.File
	if logPath != "" {
		var err error
		if f, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return nil, err
		}
		out = io.MultiWriter(f, tail)
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		if f != nil {
			_ = f.Close()
		}
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	c := &child{name: name, cmd: cmd, pid: cmd.Process.Pid, log: tail, done: make(chan struct{})}
	go func() {
		c.err = cmd.Wait()
		if f != nil {
			_ = f.Close()
		}
		close(c.done)
	}()
	return c, nil
}

// exited reports whether the process has ended.
func (c *child) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// wait waits up to d for the process to end.
func (c *child) wait(d time.Duration) bool {
	select {
	case <-c.done:
		return true
	case <-time.After(d):
		return false
	}
}

// stop sends SIGTERM to the recorded PID, waits up to grace, then sends
// SIGKILL to the same PID and waits for the exit.
func (c *child) stop(grace time.Duration) {
	if c.exited() {
		return
	}
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	if c.wait(grace) {
		return
	}
	_ = c.cmd.Process.Kill()
	c.wait(10 * time.Second)
}

// tail returns the last lines the process printed, for error messages.
func (c *child) tail() string { return strings.TrimSpace(c.log.String()) }

// rssKBOf reads VmRSS of a process from /proc (Linux); 0 when unknown.
func rssKBOf(pid int) int64 {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			if f := strings.Fields(v); len(f) > 0 {
				if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					return kb
				}
			}
		}
	}
	return 0
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Only the last few lines: a daemon's start banner is long.
	lines := bytes.Split(bytes.TrimSpace(t.b), []byte("\n"))
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return string(bytes.Join(lines, []byte(" | ")))
}

// cleanEnv is the environment handed to anet and anet-hub: this process's
// environment without the variables that would point a daemon at another
// identity or send its HTTP requests through a proxy, plus extra.
func cleanEnv(extra ...string) []string {
	drop := map[string]bool{
		"ANET_DATA_DIR": true, "ANET_HOME": true, "ANET_ID": true, "XDG_RUNTIME_DIR": true, "HOME": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

// freePort returns a TCP port that was free on ip a moment ago.
func freePort(ip string) (int, error) {
	l, err := netListen("tcp", joinHostPort(ip, 0))
	if err != nil {
		return 0, err
	}
	defer l.Close()
	_, p, err := splitHostPort(l.Addr().String())
	if err != nil {
		return 0, err
	}
	return p, nil
}

var errStopped = errors.New("stopped")

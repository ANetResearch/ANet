package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// coreProc is the easytier-core child of this bench peer.
type coreProc struct {
	cmd  *exec.Cmd
	pid  int
	done chan struct{} // closed when the child has exited and been reaped

	mu      sync.Mutex
	tail    []string // the last lines of its output, with key material withheld
	waitErr error
}

// startCore starts easytier-core. Its standard output and error go to a
// pipe that this process reads line by line: every line is offered to
// onLine and kept in a short tail for error reports. The environment
// carries the secrets (ET_NETWORK_SECRET, ET_LOCAL_PRIVATE_KEY), so they
// never appear on a command line.
func startCore(bin string, args, env []string, onLine func(string)) (*coreProc, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = childAttr()
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	w.Close()
	c := &coreProc{cmd: cmd, pid: cmd.Process.Pid, done: make(chan struct{})}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer r.Close()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := withhold(sc.Text())
			c.mu.Lock()
			c.tail = append(c.tail, line)
			if len(c.tail) > 40 {
				c.tail = c.tail[len(c.tail)-40:]
			}
			c.mu.Unlock()
			onLine(line)
		}
	}()
	go func() {
		err := cmd.Wait()
		<-readDone
		c.mu.Lock()
		c.waitErr = err
		c.mu.Unlock()
		close(c.done)
	}()
	return c, nil
}

// withhold replaces a log line that may carry key material. EasyTier logs
// secret digests and keys inside debug structures at info level.
func withhold(line string) string {
	l := strings.ToLower(line)
	for _, w := range []string{"secret", "digest", "private_key", "privkey", "credential"} {
		if strings.Contains(l, w) {
			return "[line withheld: may contain key material]"
		}
	}
	return line
}

// exited reports whether the child has exited.
func (c *coreProc) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// exitReport describes how the child ended, with the tail of its output.
func (c *coreProc) exitReport() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	tail := c.tail
	if len(tail) > 8 {
		tail = tail[len(tail)-8:]
	}
	return fmt.Sprintf("easytier-core (pid %d) exited: %v; last output: %s", c.pid, c.waitErr, strings.Join(tail, " | "))
}

// stop ends the child: SIGTERM to its PID, then SIGKILL to the same PID
// if it has not exited within the grace period. No other process is
// signalled.
func (c *coreProc) stop(grace time.Duration) {
	if c.exited() {
		return
	}
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-c.done:
		return
	case <-time.After(grace):
	}
	_ = c.cmd.Process.Kill()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
}

// findBinary locates an EasyTier program: the environment variable first,
// then the directory of this executable, then PATH.
func findBinary(envName, name string) (string, error) {
	if v := os.Getenv(envName); v != "" {
		return v, nil
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("%s not found: run build.sh, or set %s", name, envName)
}

// childEnv is this process's environment without EasyTier's ET_*
// variables, which would otherwise change the child's configuration, plus
// the given entries.
func childEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "ET_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

// freeTCPPort returns a TCP port that was free on ip a moment ago.
func freeTCPPort(ip string) (int, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// freeDualPort returns a port number that was free for both TCP and UDP
// on ip a moment ago, for an EasyTier listener pair.
func freeDualPort(ip string) (int, error) {
	for range 50 {
		l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
		if err != nil {
			return 0, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		u, err := net.ListenPacket("udp", net.JoinHostPort(ip, strconv.Itoa(port)))
		l.Close()
		if err == nil {
			u.Close()
			return port, nil
		}
	}
	return 0, errors.New("no port free for both TCP and UDP")
}

// vmRSS reads VmRSS of a process in kB, or 0 when it cannot be read.
func vmRSS(pid string) int64 {
	b, err := os.ReadFile("/proc/" + pid + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				n, _ := strconv.ParseInt(f[0], 10, 64)
				return n
			}
		}
	}
	return 0
}

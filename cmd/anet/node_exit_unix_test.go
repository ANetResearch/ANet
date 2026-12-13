//go:build unix

package main

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/node"
)

// `anet daemon` exits 0 at every clean end, so that a service manager restarting after a failure
// only does not start it again (connectivity v2, 3.5.1): the last identity stopping itself on its
// own control API (POST /shutdown, as ANet Inbox and ANet Local stop it), the node's control API,
// SIGTERM (systemctl stop, launchctl bootout) and SIGINT (Ctrl-C). Only the process this test
// started is signalled, by its own PID.
func TestNodeProcessCleanEndsExitZero(t *testing.T) {
	if testing.Short() {
		t.Skip("starts anet nodes")
	}
	cases := []struct {
		name string
		end  func(t *testing.T, h *cliHome, p *os.Process)
	}{
		{"identity shutdown", func(t *testing.T, h *cliHome, p *os.Process) {
			if code, _ := controlCall(t, h.home, http.MethodPost, "/shutdown", map[string]any{}); code != 200 {
				t.Fatalf("/shutdown: %d", code)
			}
		}},
		{"node shutdown", func(t *testing.T, h *cliHome, p *os.Process) {
			c, err := node.Dial(node.Layout{Root: h.home}, 20*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Shutdown(); err != nil {
				t.Fatal(err)
			}
		}},
		{"SIGTERM", func(t *testing.T, h *cliHome, p *os.Process) { _ = p.Signal(syscall.SIGTERM) }},
		{"SIGINT", func(t *testing.T, h *cliHome, p *os.Process) { _ = p.Signal(syscall.SIGINT) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCLIHome(t, "en")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			// As ANet Inbox runs it: ANET_DATA_DIR is the home root, the node is the home's.
			args := []string{"daemon"}
			cmd := exec.Command(exe, args...)
			cmd.Env, cmd.Dir = h.env("ANET_DATA_DIR="+h.home), h.root
			guardCLIRun(t, cmd.Env, args)
			detachFromTerminal(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() {
				select {
				case <-done:
				default:
					_ = cmd.Process.Kill() // our own child, by its PID
					<-done
				}
			})
			// config.json and the token exist once the node has created the identity.
			dl := daemon.Layout{Root: h.home}
			for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
				_, e1 := os.Stat(dl.ConfigPath())
				_, e2 := os.Stat(dl.ControlTokenPath())
				if e1 == nil && e2 == nil {
					break
				}
			}
			if !answersWithin(t, h.home, 60*time.Second) {
				t.Fatal("the node's identity did not answer")
			}
			tc.end(t, h, cmd.Process)
			select {
			case err := <-done:
				done <- err // for the cleanup
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					log, _ := os.ReadFile(node.Layout{Root: h.home}.LogPath())
					t.Fatalf("anet daemon exited with status %d after a clean end; want 0\n%s", ee.ExitCode(), log)
				} else if err != nil {
					t.Fatal(err)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("anet daemon did not end")
			}
		})
	}
}

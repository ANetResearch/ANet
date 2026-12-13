package node

// exit_test.go: the node's exit status at a clean end is 0, so that a service manager restarting
// after a failure only (systemd Restart=on-failure, launchd KeepAlive {SuccessfulExit = false}, the
// Windows task) does not start it again (connectivity v2, 3.5.1); a failure is non-zero.

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/localpeer"
)

// identityShutdown is POST /shutdown on the identity's own control API, as a 0.3.x client (ANet
// Inbox, ANet Local, anet stop of 0.3.x) stops an identity.
func identityShutdown(t *testing.T, dl daemon.Layout) {
	t.Helper()
	addr := daemon.LocalControlAddr(dl)
	tok, err := os.ReadFile(dl.ControlTokenPath())
	if addr == "" || err != nil {
		t.Fatalf("no control address or token for %s: %v", dl.Root, err)
	}
	token := strings.TrimSpace(string(tok))
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/shutdown", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := localpeer.Client(token, 10*time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("/shutdown: %d %s", resp.StatusCode, b)
	}
}

// Every clean end of the node exits 0: the last identity stopping itself through its own control
// API (the case that exited 3), the last identity stopped through the node's control API, the
// node's own shutdown, and a signal (SIGINT or SIGTERM cancel Run's context in anet daemon).
func TestCleanEndsExitZero(t *testing.T) {
	cases := []struct {
		name string
		end  func(t *testing.T, tn *testNode, l Layout)
	}{
		{"last identity shuts itself down", func(t *testing.T, tn *testNode, l Layout) {
			identityShutdown(t, daemon.Layout{Root: l.IdentityDir("default")})
		}},
		{"last identity stopped by the node control API", func(t *testing.T, tn *testNode, l Layout) {
			c, err := Dial(l, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if _, exiting, err := c.Stop("default"); err != nil || !exiting {
				t.Fatalf("stop: exiting %v %v", exiting, err)
			}
		}},
		{"node control API shutdown", func(t *testing.T, tn *testNode, l Layout) {
			c, err := Dial(l, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Shutdown(); err != nil {
				t.Fatal(err)
			}
		}},
		{"signal", func(t *testing.T, tn *testNode, l Layout) { tn.cancel() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := testHome(t, "default", "alpha")
			// Two identities: the other one stops first, so the end is the last one's.
			tn := startTestNode(t, Options{Layout: l, All: true})
			c, err := Dial(l, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if _, exiting, err := c.Stop("alpha"); err != nil || exiting {
				t.Fatalf("stop alpha: exiting %v %v", exiting, err)
			}
			tc.end(t, tn, l)
			if r := tn.wait(t, 60*time.Second); r.code != ExitOK || r.err != nil {
				log, _ := os.ReadFile(l.LogPath())
				t.Fatalf("ended with %d %v; want %d (a clean end is not restarted)\n%s", r.code, r.err, ExitOK, log)
			}
			if !WaitEnded(l, 10*time.Second) {
				t.Fatal("node.lock still held")
			}
		})
	}
}

// A client that stops the identity as soon as its control API answers (ANet Inbox waits for its own
// /status, then sends /shutdown) may do so before the node has seen it answer, while the start is
// still waiting: that is a clean stop too, and the node, with nothing left to run, exits 0.
func TestShutdownDuringStartExitsZero(t *testing.T) {
	// The node does not see the answer: the stop comes while its start waits.
	identityReadyHook = func(string) bool { return false }
	t.Cleanup(func() { identityReadyHook = nil })
	for i := 0; i < 2; i++ {
		l := testHome(t, "default")
		dl := daemon.Layout{Root: l.IdentityDir("default")}
		done := make(chan runResult, 1)
		go func() {
			code, err := Run(t.Context(), Options{Layout: l, Requested: []string{"default"}, exit: func(int) {}})
			done <- runResult{code, err}
		}()
		deadline := time.Now().Add(60 * time.Second)
		for !identityAnswers(dl) {
			if time.Now().After(deadline) {
				t.Fatal("the identity did not answer")
			}
			time.Sleep(time.Millisecond)
		}
		identityShutdown(t, dl)
		select {
		case r := <-done:
			log, _ := os.ReadFile(l.LogPath())
			if r.code != ExitOK || r.err != nil || !strings.Contains(string(log), "was stopped while it started") {
				t.Fatalf("ended with %d %v; want %d after a stop during the start\n%s", r.code, r.err, ExitOK, log)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("the node did not end")
		}
	}
}

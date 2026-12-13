package daemon

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// startRealHub runs the anet-hub binary named by ANET_TEST_HUB_BIN (ANetHub 0.4, hub wire 4) on a
// loopback port with a fresh data directory, and stops it, by its own PID, when the test ends.
// Without the variable the test is skipped.
func startRealHub(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("ANET_TEST_HUB_BIN")
	if bin == "" {
		t.Skip("set ANET_TEST_HUB_BIN to an anet-hub binary of ANetHub 0.4 to run the hub integration tests")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	url := "http://127.0.0.1:" + strconv.Itoa(port)
	data := t.TempDir()
	cmd := exec.Command(bin, "-addr", "127.0.0.1:"+strconv.Itoa(port), "-data", data, "-public-url", url)
	cmd.Stdout, cmd.Stderr = testLogWriter{t}, testLogWriter{t}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Only the process this test started, by its PID.
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get(url + "/hub/identity")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				// An admission window lets the test identities register.
				if out, err := exec.Command(bin, "-data", data, "admit", "--window", "1h", "--max", "10").CombinedOutput(); err != nil {
					t.Fatalf("anet-hub admit: %v: %s", err, out)
				}
				return url
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hub at %s did not answer: %v", url, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type testLogWriter struct{ t *testing.T }

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Logf("anet-hub: %s", p)
	return len(p), nil
}

// Against a real hub of ANetHub 0.4: a hosted identity subscribes over the push channel (wire
// 4, signed sub with the pinned hub AID and the dialled authority), receives a delegation sent
// over wire 3 by another daemon, and acknowledges it with its delivery token.
func TestHubPoolAgainstRealHub(t *testing.T) {
	hubURL := startRealHub(t)
	ctx := context.Background()
	pool := startTestPool(t)
	req := newTestDaemon(t, hubURL, false)
	prov := buildPoolDaemon(t, hubURL, pool)
	joinTestGroup(t, prov, true)
	allowPeers(t, prov, req.AID())
	if err := req.RegisterWithHub(ctx, hubURL, "Alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := prov.RegisterWithHub(ctx, hubURL, "Bakery Bot", []string{"haiku"}); err != nil {
		t.Fatal(err)
	}
	waitPool(t, "push at the home hub", func() bool {
		v := prov.poolView()
		if v == nil {
			return false
		}
		hs := v.Hubs()
		return len(hs) == 1 && hs[0].Transport == "push" && hs[0].State == "up"
	})
	id, err := req.Delegate(ctx, prov.AID(), "write a haiku about agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitPool(t, "the task in the inbox", func() bool {
		inbox, err := prov.Inbox(true)
		return err == nil && len(inbox) == 1 && inbox[0].InteractionID == id
	})
	c := pool.Counters()
	if c["push-mail-items"] == 0 || c["push-hello-mismatch"] != 0 || c["longpoll-requests"] != 0 {
		t.Fatalf("pool counters %v", c)
	}
	// The sender learns the delivery from the hub's token: the row was acknowledged with it.
	waitPool(t, "the cursor", func() bool { return (&poolIdentity{d: prov}).Cursor(pinnedHubAID(t, prov, hubURL)) > 0 })
}

func pinnedHubAID(t *testing.T, d *Daemon, hubURL string) string {
	t.Helper()
	aid := d.knownHubAID(hubURL)
	if aid == "" {
		t.Fatal("hub AID not pinned")
	}
	return aid
}

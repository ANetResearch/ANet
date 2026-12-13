package hubpool

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// startRealHub runs the anet-hub binary named by ANET_TEST_HUB_BIN on a loopback port with a fresh
// data directory and returns its URL and AID; it is stopped, by its own PID, when the test ends.
// Without the variable the test is skipped.
func startRealHub(t *testing.T) (string, string) {
	t.Helper()
	bin := os.Getenv("ANET_TEST_HUB_BIN")
	if bin == "" {
		t.Skip("set ANET_TEST_HUB_BIN to an anet-hub binary of ANetHub 0.4 to run the hub integration tests")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	url := "http://127.0.0.1:" + port
	cmd := exec.Command(bin, "-addr", "127.0.0.1:"+port, "-data", t.TempDir(), "-public-url", url)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get(url + "/hub/identity")
		if err == nil {
			var out struct {
				AID string `json:"aid"`
			}
			derr := json.NewDecoder(resp.Body).Decode(&out)
			resp.Body.Close()
			if resp.StatusCode == 200 && derr == nil && out.AID != "" {
				return url, out.AID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hub at %s did not answer: %v", url, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Against a real hub of ANetHub 0.4 (wire 4, the standby routes of 3.3.6): the pool's standby
// registration passes the hub's body and signature checks (a hub that holds no roster then refuses
// it because the witness is not a roster member, the first check after the signature), and a leave
// of a mailbox the hub does not hold answers unknown_aid. A full registration needs a roster, whose
// hubs are https DNS names on port 443; the NAT lab's failover target covers it.
func TestStandbyRoutesAgainstRealHub(t *testing.T) {
	url, hubAID := startRealHub(t)
	home := newTestHub(t)
	id := newFakeID(t, "default", home.url, home.HubAID())
	home.Register(id.c.KEL())
	p := startPool(t, Options{}, true)
	attach(t, p, id)
	p.mu.Lock()
	m := p.members["default"]
	p.mu.Unlock()
	key := mustKey(t, url)
	mat, _ := id.StandbyMaterial()
	_, err := m.postStandby(standbyHub{key: key, aid: hubAID}, mat)
	if err == nil {
		t.Fatal("a hub without a roster accepted a standby registration")
	}
	if statusOf(err) != http.StatusForbidden || reasonOf(err) != "standby_witness_not_member" {
		t.Fatalf("the registration: %v (%d %s)", err, statusOf(err), reasonOf(err))
	}
	if _, err := m.leaveStandby(context.Background(), key, hubAID); statusOf(err) != http.StatusNotFound || reasonOf(err) != "unknown_aid" {
		t.Fatalf("the leave: %v", err)
	}
}

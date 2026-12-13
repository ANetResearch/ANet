package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/a2ashape"
)

// anet hub standby sends POST /hub-standby with the operation and prints the setting, the outcome
// of each registration or leave and the standby list; an outcome with an error is exit status 1;
// a malformed command asks the daemon nothing.
func TestHubStandbyCommand(t *testing.T) {
	var got []map[string]any
	answer := `{"standby_hubs":["https://hub3.test"],"pool":true,` +
		`"standbys":[{"url":"https://hub3.test","state":"up","registered":true}],` +
		`"changes":[{"url":"https://hub2.test","action":"left","pending":2},{"url":"https://hub3.test","action":"registered"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		m["path"] = r.URL.Path
		got = append(got, m)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := &client{base: srv.URL, token: "t", timeout: 5 * time.Second}
	run := func(args ...string) (string, error) {
		var out, errb bytes.Buffer
		h := hubCLI{stdout: &out, stderr: &errb, lang: a2ashape.English}
		err := runHubStandby(h, c, args)
		return out.String() + errb.String(), err
	}
	out, err := run("standby", "add", "https://hub3.test")
	if err != nil || len(got) != 1 || got[0]["path"] != "/hub-standby" || got[0]["op"] != "add" || got[0]["url"] != "https://hub3.test" {
		t.Fatalf("add: %v %v", err, got)
	}
	for _, want := range []string{"standby_hubs  https://hub3.test", "left          https://hub2.test (2 deferred rows",
		"registered    https://hub3.test", "standby       https://hub3.test  up  registered"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if _, err := run("standby"); err != nil || got[1]["op"] != "list" {
		t.Fatalf("list by default: %v %v", err, got[1])
	}
	out, _ = run("standby", "auto", "--json")
	if got[2]["op"] != "auto" || !strings.Contains(out, `"standby_hubs": [`) {
		t.Fatalf("--json: %s", out)
	}
	for _, bad := range [][]string{{"standby", "add"}, {"standby", "remove", "a", "b"}, {"standby", "move"}, {"pool"}, {}} {
		if _, err := run(bad...); err == nil {
			t.Errorf("%v was accepted", bad)
		} else if _, ok := err.(usageError); !ok {
			t.Errorf("%v: %v", bad, err)
		}
	}
	if len(got) != 3 {
		t.Fatalf("a malformed command asked the daemon: %v", got[3:])
	}
	answer = `{"standby_hubs":[],"pool":true,"standbys":[],"changes":[{"url":"https://hub3.test","action":"left","error":"the hub refused it (503 hub_busy)"}]}`
	out, err = run("standby", "remove", "https://hub3.test")
	if err != errExit1 || !strings.Contains(out, "not left      https://hub3.test: the hub refused it (503 hub_busy)") ||
		!strings.Contains(out, "standby_hubs  [] (no standby hub)") {
		t.Fatalf("a failed leave: %v\n%s", err, out)
	}
}

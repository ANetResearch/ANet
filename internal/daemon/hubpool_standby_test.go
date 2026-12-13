package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// fakeStandbyHubs is a pool view with the standby control of anet hub standby.
type fakeStandbyHubs struct {
	fakeIdentityHubs
	d       *Daemon
	refuse  map[string]string // CheckStandby refusals by URL
	applied *[]string         // standby_hubs as ApplyStandbys saw it
}

func (f fakeStandbyHubs) CheckStandby(url string) error {
	if r := f.refuse[url]; r != "" {
		return errors.New(r)
	}
	return nil
}

func (f fakeStandbyHubs) ApplyStandbys(context.Context) []nodesvc.StandbyChange {
	b, _ := json.Marshal(f.d.config().StandbyHubs)
	*f.applied = append(*f.applied, string(b))
	return []nodesvc.StandbyChange{{URL: "https://hub2.test", Action: "left", Pending: 2}}
}

func (f fakeStandbyHubs) Standbys() []nodesvc.StandbyLine {
	return []nodesvc.StandbyLine{{URL: "https://hub2.test", State: nodesvc.HubUp, Registered: true}}
}

// POST /hub-standby edits config.json standby_hubs by the rules of 3.3.2 and, with a pool, applies
// each change at once and reports it.
func TestHubStandbyRoute(t *testing.T) {
	srv := newFakeHub(t)
	d := newPlainTestDaemon(t, srv.URL, false)
	call := func(body string) (int, map[string]any) {
		t.Helper()
		return controlCall(t, d.hHubStandby, "/hub-standby", body)
	}
	disk := func() string {
		b, _ := os.ReadFile(d.layout.ConfigPath())
		var m map[string]json.RawMessage
		_ = json.Unmarshal(b, &m)
		var c bytes.Buffer
		_ = json.Compact(&c, m["standby_hubs"])
		return c.String()
	}
	if code, out := call(`{"op":"list"}`); code != 200 || out["standby_hubs"] != "auto" || out["pool"] != false {
		t.Fatalf("list: %d %v", code, out)
	}
	steps := []struct {
		body string
		code int
		disk string
	}{
		{`{"op":"add","url":"https://hub2.test/"}`, 200, `["https://hub2.test"]`},
		{`{"op":"add","url":"https://hub2.test"}`, 200, `["https://hub2.test"]`},
		{`{"op":"add","url":"https://hub3.test"}`, 200, `["https://hub2.test","https://hub3.test"]`},
		{`{"op":"add","url":"https://hub4.test"}`, 400, `["https://hub2.test","https://hub3.test"]`},
		{`{"op":"add","url":"http://hub4.test"}`, 400, `["https://hub2.test","https://hub3.test"]`},
		{`{"op":"remove","url":"https://hub5.test"}`, 400, `["https://hub2.test","https://hub3.test"]`},
		{`{"op":"remove","url":"https://hub2.test"}`, 200, `["https://hub3.test"]`},
		{`{"op":"remove","url":"https://hub3.test"}`, 200, `[]`},
		{`{"op":"auto"}`, 200, ``},
		{`{"op":"remove","url":"https://hub3.test"}`, 400, ``},
		{`{"op":"move"}`, 400, ``},
	}
	for _, s := range steps {
		code, out := call(s.body)
		if code != s.code || disk() != s.disk {
			t.Fatalf("%s: %d %v, standby_hubs on disk %s", s.body, code, out, disk())
		}
		if code == 400 && !strings.Contains(out["reason"].(string), "config_invalid") {
			t.Fatalf("%s: %v", s.body, out)
		}
	}

	// With a pool: a hub the pool refuses is not added; a change is applied once config.json has
	// it, and the answer carries the pool's outcome and standby list.
	var applied []string
	d.setPoolView(fakeStandbyHubs{d: d, refuse: map[string]string{"https://hub9.test": "hub9.test is not a hub of the roster"}, applied: &applied})
	code, out := call(`{"op":"add","url":"https://hub9.test"}`)
	if code != 400 || !strings.Contains(out["error"].(string), "not a hub of the roster") || len(applied) != 0 {
		t.Fatalf("a refused add: %d %v", code, out)
	}
	// In auto, removing the standby the pool chose leaves an empty list.
	code, out = call(`{"op":"remove","url":"https://hub2.test"}`)
	if code != 200 || disk() != `[]` || len(applied) != 1 || applied[0] != `[]` {
		t.Fatalf("remove the automatic standby: %d %v %v", code, out, applied)
	}
	ch, _ := out["changes"].([]any)
	sb, _ := out["standbys"].([]any)
	if out["pool"] != true || len(ch) != 1 || len(sb) != 1 {
		t.Fatalf("the answer %v", out)
	}
	if c := ch[0].(map[string]any); c["action"] != "left" || c["pending"] != float64(2) {
		t.Fatalf("change %v", c)
	}
}

package main

import (
	"bytes"
	"strings"
	"testing"
)

// anet node peer, human form: the endpoint, its relay, its direct addresses on one line and the
// relay admission token counters (0 for a counter the node did not report).
func TestNodePeerText(t *testing.T) {
	var b bytes.Buffer
	printNodeText(&b, "peer", map[string]any{"peer": map[string]any{
		"enabled": true, "state": "running", "endpoint_id": "abc", "relay": "https://relay.test/",
		"direct":      []any{"[2001:4860::8]:7000", "8.8.8.8:7000"},
		"connections": float64(2),
		"tokens":      map[string]any{"peer-token-issued": float64(4), "peer-token-redeemed": float64(1)},
	}})
	got := b.String()
	for _, want := range []string{
		"peer      enabled true, running\n",
		"endpoint  abc\n",
		"relay     https://relay.test/\n",
		"direct    [2001:4860::8]:7000 8.8.8.8:7000\n",
		"conns     2\n",
		"tokens    issued 4, redeemed 1, refused 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	b.Reset()
	printNodeText(&b, "peer", map[string]any{"peer": map[string]any{"enabled": false, "state": "off", "connections": float64(0)}})
	if strings.Contains(b.String(), "direct") || strings.Contains(b.String(), "tokens") {
		t.Fatalf("an endpoint that is off shows addresses or tokens:\n%s", b.String())
	}
}

package main

import (
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// node.peer: the endpoint's state and the admission token counters.
func TestDoctorNodePeer(t *testing.T) {
	cases := []struct {
		p      nodesvc.PeerSummary
		status string
		has    string
	}{
		{nodesvc.PeerSummary{State: "off"}, stInfo, "peer-to-peer is off"},
		{nodesvc.PeerSummary{State: "unavailable"}, stInfo, "no peer endpoint"},
		{nodesvc.PeerSummary{State: "failed"}, stWarn, "did not start"},
		{nodesvc.PeerSummary{State: "running", Endpoint: "abc", Relay: "https://r.test/", Conns: 1,
			Tokens: map[string]uint64{"peer-token-issued": 4, "peer-token-redeemed": 1}}, stOK, "issued 4, redeemed 1, refused 0"},
		{nodesvc.PeerSummary{State: "running", Endpoint: "abc", Relay: "https://r.test/",
			Tokens: map[string]uint64{"peer-token-issued": 4, "peer-token-refused": 2}}, stWarn, "no relay hub has admitted"},
		{nodesvc.PeerSummary{State: "running", Endpoint: "abc"}, stInfo, "no relay connected"},
	}
	for _, c := range cases {
		var got []string
		peerCheck(func(id, status, detail, hint string) { got = append(got, id, status, detail) }, c.p)
		if len(got) != 3 || got[0] != "node.peer" || got[1] != c.status || !strings.Contains(got[2], c.has) {
			t.Errorf("%+v: %q, want %s with %q", c.p, got, c.status, c.has)
		}
	}
}

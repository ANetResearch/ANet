package nodesvc

import (
	"encoding/json"
	"testing"
)

// POST /node/peer answers the stack's counters under "stats" with snake_case names, as every other
// member of the control API.
func TestPeerStatsJSONNames(t *testing.T) {
	b, err := json.Marshal(PeerStats{Conns: 1, Streams: 2, DirectTx: 3, DirectRx: 4, RelayTx: 5, RelayRx: 6,
		Counters: map[string]uint64{"peer-deliver": 7}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"connections":1,"streams":2,"direct_tx_bytes":3,"direct_rx_bytes":4,"relay_tx_bytes":5,"relay_rx_bytes":6,"counters":{"peer-deliver":7}}`
	if string(b) != want {
		t.Fatalf("PeerStats JSON = %s, want %s", b, want)
	}
}

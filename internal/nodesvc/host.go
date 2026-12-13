package nodesvc

import (
	"context"
	"time"
)

// IdentityHost is the node as one hosted identity sees it. The node (internal/node) hands one to
// each identity it starts (daemon.Options.Host); a daemon run without a node (tests) has none.
//
// Who calls what:
//
//   - HubPool.Attach is called by the identity's daemon once it is ready to receive (where the
//     0.3.9 daemon starts its relay poll loop); an ErrUnavailable answer means the daemon keeps
//     that loop. The daemon detaches on Close; the node detaches again after the identity has
//     stopped (Detach is idempotent).
//   - AttachPeer is called by the daemon when it can take peer deliveries; the node then routes
//     LinkDeliver frames addressed to the identity's AID to it and includes its admitted set in
//     AdmittedConn and AdmittedPair. The node detaches it when the identity stops (3.5.1).
type IdentityHost interface {
	// Name is the identity's name in its home ("default" or <name>).
	Name() string
	// Hubs is the node's hub pool (never nil; the Unavailable pool when none is built).
	Hubs() HubPool
	// Peer is the node's peer stack, or nil when peer.enabled is false or no stack is built.
	Peer() PeerStack
	// AttachPeer registers the identity with the node's peer admission and dispatch (4.1.4).
	AttachPeer(p PeerIdentity)
	// DetachPeer removes it; idempotent.
	DetachPeer()
	// PeerAdmissionChanged tells the node that PeerAdmitted would now answer differently; the
	// node recomputes the admitted sets.
	PeerAdmissionChanged()
	// Summary is what the identity's /status shows about the node (anet status --json "node"
	// and "peer", 3.5.5).
	Summary(ctx context.Context) NodeSummary
}

// NodeSummary is the node as anet status --json shows it, beside the identity's own members.
type NodeSummary struct {
	Node NodeBrief   `json:"node"`
	Peer PeerSummary `json:"peer"`
}

// NodeBrief is the "node" member of anet status --json: the process and the identities it hosts.
type NodeBrief struct {
	PID        int                 `json:"pid"`
	Version    string              `json:"version"`
	Started    time.Time           `json:"started"`
	Standalone bool                `json:"standalone"` // a raw ANET_DATA_DIR, not an anet home
	Identities []HostedIdentityRef `json:"identities"`
}

// HostedIdentityRef is one identity in NodeBrief.
type HostedIdentityRef struct {
	Name  string `json:"name"`
	State string `json:"state"` // "running", "stopped", "failed", "starting", "stopping"
}

// PeerSummary is the "peer" member of anet status --json (3.5.5): enabled, endpoint ID, relay,
// open connections.
type PeerSummary struct {
	Enabled bool `json:"enabled"`
	// State is "running", "off" (peer.enabled false), "unavailable" (no peer stack in this
	// binary yet) or "failed".
	State    string `json:"state"`
	Endpoint string `json:"endpoint_id,omitempty"` // base32 lower, no padding
	Relay    string `json:"relay,omitempty"`
	// Direct is the endpoint's direct addresses after the address rules (4.1.5), as a PeerCred
	// issued now would carry them.
	Direct []string `json:"direct,omitempty"`
	Conns  int      `json:"connections"`
	// Tokens are the relay admission token client's counters (peer-token-issued, -redeemed,
	// -refused; 4.1.9), absent while no token client runs.
	Tokens map[string]uint64 `json:"tokens,omitempty"`
}

// PeerTokens is the node's relay admission token client as the node reports it.
type PeerTokens interface {
	Counters() map[string]uint64
}

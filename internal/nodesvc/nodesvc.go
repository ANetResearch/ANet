// Package nodesvc defines the services an anet node shares between the identities it hosts
// (connectivity v2, sections 3.5.1 and 10.2): the hub pool and the peer stack. The node process
// (internal/node) constructs one of each, starts them, attaches every running identity to them and
// stops them; the identities (internal/daemon) use them through the per-identity view the node hands
// each one (IdentityHost).
//
// Owner decision D2-ext: the identities of one node always share the hub connections (push, watch,
// the signed-side and anonymous-side HTTP clients) and the peer endpoint. There is no per-identity
// isolation option, and nothing in these interfaces may introduce one.
//
// Implementations:
//
//   - HubPool: internal/hubpool (work package D2).
//   - PeerStack: internal/peerlink (work package D3), the only package that imports go-iroh. The
//     peer types below are those of section 4.1.2 (Locator, EndpointID, PathKind, Event, Stats);
//     internal/peerlink may declare aliases of them.
//
// Until those packages land the node runs with Unavailable services: every identity keeps the
// 0.3.9 hub client of internal/daemon (its own relay poll loop), and the peer endpoint reports
// itself as not built.
//
// Rules for implementations:
//
//   - Every goroutine is started with internal/safego (the repository test forbids a bare go
//     statement in internal/hubpool and internal/peerlink), with the identity's context when the
//     work belongs to one identity, so that a panic stops only that identity (SR-14).
//   - Nothing is logged under an AID, rid, handle, dack or endpoint ID (DLV-H-6; peer refusals
//     are counted, never logged with an endpoint ID, 4.1.4).
//   - The node layer holds no identity secret: every signature goes through the identity's own
//     signer (HubIdentity.Sign), 6.3 "Multi-identity node".
//
// This package is a leaf: standard library only, so that internal/node, internal/daemon,
// internal/hubpool and internal/peerlink can all import it without a cycle. D2 and D3 may add
// methods to the interfaces of their own service; the methods the node calls (lifecycle, attach,
// detach, status) are fixed here.
package nodesvc

import "errors"

// ErrUnavailable is returned by a service that is not built into this binary or not configured
// (the Unavailable implementations, or a peer stack with peer.enabled false).
var ErrUnavailable = errors.New("nodesvc: service not available")

// SignRequest is one hub request an identity is asked to sign with relayauth v2
// (ANetCore relayauth.PreimageV2): the action, the hub's pinned AID, the method, the request
// target and the exact body bytes. For the push `sub` frame (3.1.3) Method is "GET",
// PathAndQuery "/v4/push" and Body is nonce || 0x00 || authority.
type SignRequest struct {
	Action       string // relayauth action, e.g. "push", "poll", "standby", "peer_token"
	HubAID       string // the AID the node pinned for the hub (never taken from the hub, SR-1)
	Method       string
	PathAndQuery string
	Body         []byte
	// HubURL is the hub's API URL ("" when the caller does not say), and RosterPinned whether
	// HubAID is the roster's entry for it: the identity refuses to sign for its home hub under
	// another AID than it pinned at join unless the roster pins it (review L-4).
	HubURL       string
	RosterPinned bool
}

// Signature is an identity's answer to a SignRequest: the values of the X-ANet-AID, X-ANet-TS,
// X-ANet-Seq and X-ANet-Sig headers (or of the `sub` frame members aid, ts, seq, sig).
type Signature struct {
	AID string
	TS  uint64 // unix ms, from the identity's per-hub RC1 clock (strictly increasing per hub)
	Seq uint64 // key state sequence of the KEL key that signed
	Sig string // base64url without padding, 86 characters
}

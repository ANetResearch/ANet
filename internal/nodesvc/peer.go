package nodesvc

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/netip"
	"time"
)

// EndpointID is a node's peer key: an Ed25519 public key (4.1.2).
type EndpointID [32]byte

// Locator is what a PeerCred carries (4.2) and what Deliver dials (4.1.2).
type Locator struct {
	Profile uint8 // 1 = go-iroh (the only profile); 2 reserved (4.5)
	ID      EndpointID
	Relay   string           // "https://host[:port]/" or "" (direct only)
	Pin     []byte           // nil, or 32 bytes for a non-roster relay (P2, 5.3)
	Direct  []netip.AddrPort // 0-4, already filtered by the issuer
	Exp     uint64           // unix ms
}

// PeerInbound hands one envelope to the hosted identity whose AID is to. A nil error with a dack
// is an ack; a nil error without one is an ack without dack; ErrTemporary is a nack (the sender
// falls back to the hub).
type PeerInbound func(ctx context.Context, from EndpointID, to string, env []byte) (dack []byte, err error)

// ErrTemporary is PeerInbound's nack: the envelope was not taken now and may be sent again,
// through the hub.
var ErrTemporary = errors.New("nodesvc: temporarily refused")

// PeerConfig is what the node gives the peer stack at Start (4.1.2 Config).
type PeerConfig struct {
	Key       ed25519.PrivateKey // node peer key (<node>/peer.key, 3.5.2)
	Relays    []Relay            // from the hub pool (HubPool.Relays): URL, QAD port
	HomeRelay string             // preferred relay URL (4.1.3)
	Port      uint16             // node.json peer.port (fixed by the node at first start)
	IPv6, LAN bool               // node.json peer.ipv6, peer.lan
	PortMap   bool               // node.json peer.portmap (P2)
	// RelayMaxEnvelope is node.json peer.relay_max_envelope: envelopes above it are not sent
	// over a relay-only connection (4.4.3).
	RelayMaxEnvelope uint64
	// AdmittedConn decides whether a connection from `from` may exist at all. The node's
	// function is the union of the admitted endpoints of all running identities (4.1.4); the
	// stack adds, itself, every endpoint it is currently dialing. Called per relay-arrived
	// datagram (F3): it is a lookup in a set, never I/O.
	AdmittedConn func(from EndpointID) bool
	// AdmittedPair decides whether `from` may deliver to the hosted identity whose AID is to
	// (SR-3): true only when to is hosted, running, and has from among its admitted endpoints.
	AdmittedPair func(from EndpointID, to string) bool
	// Inbound dispatches a delivered envelope to the identity `to` (the node routes by AID).
	Inbound PeerInbound
	// SpoolDir is the data directory of the hosted identity whose AID is to, "" when none runs:
	// a body above 4 MiB is spooled under <dir>/spool/peer (mode 0700) until it is decided,
	// instead of being held in memory (4.1.7, SR-14). Called only after AdmittedPair is true.
	SpoolDir func(to string) string
	// RosterRelay reports whether url is the relay URL of a roster hub (4.1.5, SR-17): a relay
	// path, and a relay named in a PeerCred, is used only then. nil admits only the relays of
	// Relays (the node's own).
	RosterRelay func(url string) bool
	// Events receives stack events on the stack's event goroutine; it never blocks.
	Events      func(PeerEvent)
	IdleClose   time.Duration // 60 s (4.6 R1)
	KeepAlive   time.Duration // 5 s, go-iroh default (4.6 R1)
	RetireRelay time.Duration // 30 s (F10)
}

// PeerStack is the node's peer endpoint (4.1.2 Stack), shared by every hosted identity (D2,
// D2-ext). Implemented by internal/peerlink (D3) over go-iroh.
type PeerStack interface {
	Start(ctx context.Context, cfg PeerConfig) error
	// Local is this node's current locator after the address rules (4.1.5); ok=false while
	// neither a relay connection nor a direct address exists.
	Local() (l Locator, ok bool)
	// Deliver sends one envelope to toAID at `to` and returns the remote answer. It waits for
	// the full handshake before opening the stream (handshake_first, F6). handed=false only
	// when provably no byte of env left this node.
	Deliver(ctx context.Context, to Locator, toAID string, env []byte) (dack []byte, handed bool, err error)
	// Connected reports whether a connection to id is open, and its current path kind.
	Connected(id EndpointID) (open bool, kind PathKind)
	// SetRelays replaces the relay map when the hub pool's relays change (4.1.3,
	// Endpoint.InsertRelay/RemoveRelay).
	SetRelays(relays []Relay, home string)
	// Admission tells the stack that the admitted sets changed, so that it re-checks the open
	// connections against AdmittedConn and closes the ones no longer admitted (4.1.4).
	Admission()
	Stats() PeerStats
	Close() error
}

// PathKind is the kind of a connection's selected path.
type PathKind uint8

const (
	PathNone   PathKind = 0
	PathRelay  PathKind = 1
	PathDirect PathKind = 2
)

// PeerEventKind names a PeerEvent.
type PeerEventKind uint8

const (
	LocatorChanged PeerEventKind = iota + 1
	PathChanged
	RelayState
	ConnClosed
)

// PeerEvent is delivered on the stack's event goroutine; PeerConfig.Events must not block.
type PeerEvent struct {
	Kind    PeerEventKind
	Peer    EndpointID    // PathChanged, ConnClosed
	Path    PathKind      // PathChanged
	Family  uint8         // 4 or 6, direct paths only
	RTT     time.Duration // PathChanged
	Relay   string        // RelayState: the relay URL
	Up      bool          // RelayState
	Locator Locator       // LocatorChanged: the new Local()
}

// PeerStats are the stack's counters (4.1.9), as POST /node/peer answers them under "stats".
type PeerStats struct {
	Conns    int               `json:"connections"`
	Streams  int               `json:"streams"`
	DirectTx uint64            `json:"direct_tx_bytes"` // bytes since Start
	DirectRx uint64            `json:"direct_rx_bytes"`
	RelayTx  uint64            `json:"relay_tx_bytes"`
	RelayRx  uint64            `json:"relay_rx_bytes"`
	Counters map[string]uint64 `json:"counters"` // 4.1.9
}

// PeerIdentity is what the node needs from one hosted identity for the peer stack. The daemon
// implements it; D3 computes the admitted set (4.1.4) inside the daemon and calls
// IdentityHost.PeerAdmissionChanged when it changes.
type PeerIdentity interface {
	// AID is the identity's agent identifier (the `to` of LinkDeliver).
	AID() string
	// PeerAdmitted is the identity's admitted endpoints (4.1.4): the endpoint IDs of the newest
	// valid PeerCred per AID on its allow or trust list.
	PeerAdmitted() []EndpointID
	// PeerReceive hands one envelope that arrived over a peer link to the identity's receive
	// pipeline (module.Inbound.Receive), with the 10 s limit of 2.2.1 in ctx.
	PeerReceive(ctx context.Context, from EndpointID, env []byte) (dack []byte, err error)
}

// RosterRelayLister is implemented by a HubPool that holds a roster (internal/hubpool, D2): every
// relay URL of the roster, for the peer stack's relay allowlist (4.1.5, SR-17). The node wires it
// into PeerConfig.RosterRelay.
type RosterRelayLister interface {
	RosterRelays() []string
}

// TokenHub is one hub at which the node keeps its endpoint admitted (4.3.2 "Node behaviour"): a
// roster hub that runs a relay and holds a mailbox (home or standby) of a hosted identity.
type TokenHub struct {
	AID   string // the hub's AID as pinned from the roster
	API   string // the roster api member, "https://host"
	Relay string // the roster relay URL
	// Signers are the hosted identities with a mailbox at this hub; the token client asks one of
	// them, chosen at random each week, to sign the issuance request (action peer_token).
	Signers []HubIdentity
}

// PeerTokenHubs is implemented by a HubPool that holds the roster, the hub records and the
// token-key log (internal/hubpool, D2). The token client of the peer stack (internal/peerlink,
// D3) asks it where to keep the endpoint admitted and under which confirmed key to request
// tokens. The pool implements no token-key rule of its own: TokenKey is fedroster's
// TokenKeyLog.Confirmed over the log it persists in hubs.json (3.4.3, rev 4 F-4).
// PeerCredWatcher is implemented by a PeerIdentity that reissues its PeerCred when the node's
// locator changes: rotated is true after anet node rotate-peer-key (4.2.3: anet.peercred/1 at once
// to every holder in gate state yes), false when the relay or the direct addresses changed.
type PeerCredWatcher interface {
	PeerCredChanged(rotated bool)
}

// PeerTokenRotator is the token client's side of a rotation of the peer key: the old endpoint is
// withdrawn at every hub that admitted it and the new one admitted (4.3.2). The caller calls
// PrepareRotate before it replaces peer.key: the current key is then durably kept for withdrawal,
// but the client stays on it. Once peer.key durably holds newKey the caller calls finish(true),
// which switches the client to newKey and withdraws the old endpoint; when peer.key could not be
// written it calls finish(false), which drops the kept key, so the endpoint still in use is not
// withdrawn. A crash before finish leaves a kept key that equals the current peer.key (discarded
// at the next start) or the old key beside the new peer.key (withdrawn at the next start).
type PeerTokenRotator interface {
	PrepareRotate(newKey ed25519.PrivateKey) (finish func(written bool))
}

// PeerSpoolDir is where, under an identity's data directory, the peer stack spools a large inbound
// envelope (4.1.7), each in a file named PeerSpoolPrefix plus a random suffix that it removes when
// the envelope is decided. A file left by a crashed process is removed when the identity attaches
// to the node's peer admission (security review L-5).
const (
	PeerSpoolDir    = "spool/peer"
	PeerSpoolPrefix = "in-"
)

type PeerTokenHubs interface {
	// TokenHubs lists the hubs of TokenHub, in roster order.
	TokenHubs() []TokenHub
	// TokenKey returns the token public key of hub for week kid when fedroster's
	// Confirmed(hub, kid) holds, and false otherwise (also while the roster is provisional and the
	// key was served by the hub alone).
	TokenKey(hub string, kid uint64) (pub []byte, ok bool)
}

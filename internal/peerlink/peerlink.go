// Package peerlink is the node's peer endpoint (connectivity v2, section 4.1): one go-iroh endpoint
// per node, keyed by the node peer key, shared by every hosted identity (owner decisions D2 and
// D2-ext), with ANet's configuration (4.1.3) and the peer link protocol of ALPN anet/1 (4.1.7).
//
// It is the only package that imports go-iroh. The daemon and the node depend on it only through
// nodesvc.PeerStack (internal/nodesvc), whose types this package aliases.
//
// Files:
//
//	peerlink.go   types, limits, answer errors, counters, options
//	filter.go     address rules (4.1.5)
//	budget.go     stream slots, byte budgets and the (endpoint, to) token bucket (4.1.7, SR-14)
//	wire.go       the peer link protocol on one stream, responder and initiator (4.1.7)
//	iroh.go       the go-iroh implementation of nodesvc.PeerStack (4.1.3, 4.1.4, 4.1.8)
//	pathcache.go  the direct-path cache (4.4.2)
//	tokens.go     the relay admission token client (4.3.2)
//	fake.go       an in-memory PeerStack for daemon and node tests
//
// Rules this package keeps (nodesvc): every goroutine is started with internal/safego; nothing is
// logged with an endpoint ID, an AID or an address (refusals are counted, 4.1.4); the node layer
// holds no identity secret.
package peerlink

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANetCore/peerwire"
)

// Aliases of the nodesvc peer types (4.1.2).
type (
	EndpointID = nodesvc.EndpointID
	Locator    = nodesvc.Locator
	PathKind   = nodesvc.PathKind
	Event      = nodesvc.PeerEvent
	Stats      = nodesvc.PeerStats
	Config     = nodesvc.PeerConfig
	Relay      = nodesvc.Relay
)

// ALPN is the peer link's only application protocol (4.1.3).
const ALPN = peerwire.ALPN

// Limits of the peer link protocol (4.1.7) and of connections (4.1.8).
const (
	// HeaderTimeout bounds the read of a LinkDeliver from the stream's first byte.
	HeaderTimeout = 5 * time.Second
	// BodyBase and BodyRate give the body read deadline: BodyBase + size / BodyRate.
	BodyBase = 10 * time.Second
	BodyRate = 64 << 10 // bytes per second
	// DecisionTimeout bounds the receive pipeline's decision (module.Inbound.Receive).
	DecisionTimeout = 10 * time.Second
	// StreamsPerEndpoint, StreamsPerNode and StreamsPerIdentity bound the streams being read
	// (SR-14: the contacts of one identity cannot take every node-wide slot). The endpoint's
	// slots, shared by its connections, are the per-connection limit of 4.1.7 made per endpoint
	// (security review H-1); the node's and the identity's are taken after AdmittedPair.
	StreamsPerEndpoint = 16
	StreamsPerNode     = 256
	StreamsPerIdentity = 64
	// MaxIncomingStreams is the QUIC limit of concurrent bidirectional streams per connection.
	MaxIncomingStreams = 32
	// BytesPerEndpoint, BytesPerIdentity and BytesPerNode bound the unprocessed body bytes
	// (declared, not decided); the identity's share keeps the contacts of one identity from
	// holding the whole node budget (security review L-1).
	BytesPerEndpoint = 128 << 20
	BytesPerIdentity = 256 << 20
	BytesPerNode     = 512 << 20
	// SpoolAbove: bodies larger than this are spooled to the target identity's data directory.
	SpoolAbove = 4 << 20
	// PairRate and PairBurst are the token bucket per (remote endpoint, to) (SR-23).
	PairRate  = 20
	PairBurst = 100
	// DeliverBase, DeliverRate and DeliverMax give the initiator's whole-delivery deadline:
	// DeliverBase + size / DeliverRate, at most DeliverMax.
	DeliverBase = 15 * time.Second
	DeliverRate = 512 << 10
	DeliverMax  = 15 * time.Minute
	// ConnectBudget bounds a dial until the QUIC handshake is complete (4.4.2 step 4);
	// RelayGrace is how long the relay-first dial runs before the direct addresses are tried
	// (4.4.2 step 3).
	ConnectBudget = 3 * time.Second
	RelayGrace    = 2 * time.Second
	// MaxConns bounds the connections of a node (4.1.8): past it the least recently used idle
	// connection is closed, and a new connection is refused when none is idle.
	// MaxConnsPerEndpoint bounds the connections to one remote endpoint ("one connection per
	// remote endpoint ID", 4.1.8, with room for the second connection of two simultaneous dials):
	// past it the endpoint's oldest idle connection is closed, else the new one is refused
	// (security review H-1).
	MaxConns            = 256
	MaxConnsPerEndpoint = 2
	// CodeRefused is the application close code of a connection AfterHandshake refuses (4.1.4);
	// CodeIdle the code of an idle close (4.1.8).
	CodeRefused = 0x10
	CodeIdle    = 0
	// Default timings of the node (4.6 R1, F10).
	DefaultIdleClose   = 60 * time.Second
	DefaultKeepAlive   = 5 * time.Second
	DefaultRetireRelay = 30 * time.Second
)

// AnswerError is a LinkAnswer other than ack (4.1.7). Deliver returns it with handed true: the
// envelope may have left this node, and the outbox sends the same bytes through the hub (4.4.4).
type AnswerError struct {
	Code   uint64 // peerwire.CodeNack, CodeBusy, CodeBad or CodeUnknownTo
	Reason string // the remote's sentence for logs, at most 64 bytes; decides nothing
}

// Momentary reports whether an answer code leaves the direct path usable: nack, busy and unknown_to
// send the envelope to the hub without a backoff; bad starts one (4.4.4).
func Momentary(code uint64) bool {
	return code == peerwire.CodeNack || code == peerwire.CodeBusy || code == peerwire.CodeUnknownTo
}

func (e *AnswerError) Error() string {
	name := answerName(e.Code)
	if e.Reason != "" {
		return fmt.Sprintf("peerlink: the peer answered %s (%s)", name, e.Reason)
	}
	return "peerlink: the peer answered " + name
}

func answerName(code uint64) string {
	switch code {
	case peerwire.CodeAck:
		return "ack"
	case peerwire.CodeNack:
		return "nack"
	case peerwire.CodeBusy:
		return "busy"
	case peerwire.CodeBad:
		return "bad"
	case peerwire.CodeUnknownTo:
		return "unknown_to"
	}
	return "unknown"
}

// AnswerCode returns the code of an AnswerError in err's chain, and false for any other error.
func AnswerCode(err error) (uint64, bool) {
	var ae *AnswerError
	if errors.As(err, &ae) {
		return ae.Code, true
	}
	return 0, false
}

// Errors of Deliver besides AnswerError.
var (
	// ErrBadAnswer: the remote's LinkAnswer was malformed (a dack of the wrong length, another
	// key, trailing bytes). Counted dack-bad-frame by the identity (4.1.9).
	ErrBadAnswer = errors.New("peerlink: the peer's answer is malformed")
	// ErrNotStarted: the stack is not running.
	ErrNotStarted = errors.New("peerlink: the peer endpoint is not running")
	// ErrLocator: the locator cannot be dialled (profile, own endpoint, refused relay, no
	// address that passes the rules).
	ErrLocator = errors.New("peerlink: the locator offers no address this node may dial")
	// ErrConnect: no connection within the connect budget (4.4.2 step 4); handed is false.
	ErrConnect = errors.New("peerlink: no connection to the peer within the connect budget")
	// ErrRelayTooLarge: nothing was sent; only a relayed path (or none yet) exists and the
	// envelope is larger than peer.relay_max_envelope (4.4.3).
	ErrRelayTooLarge = errors.New("peerlink: the envelope is larger than a relayed path takes")
)

// DefaultRelayMaxEnvelope is peer.relay_max_envelope's default (3.5.3).
const DefaultRelayMaxEnvelope = 8 << 20

// Counter names of the node level (4.1.9).
const (
	CtrDial             = "peer-dial"
	CtrDialFail         = "peer-dial-fail"
	CtrAccept           = "peer-accept"
	CtrConnRefused      = "peer-conn-refused"
	CtrRelayDropped     = "peer-relay-dropped"
	CtrKnockRefused     = "peer-knock-refused"
	CtrPathDirect       = "peer-path-direct"
	CtrPathRelay        = "peer-path-relay"
	CtrRelayRetired     = "peer-relay-retired"
	CtrDeliver          = "peer-deliver"
	CtrAnswerAck        = "peer-answer-ack"
	CtrAnswerNack       = "peer-answer-nack"
	CtrAnswerBusy       = "peer-answer-busy"
	CtrAnswerBad        = "peer-answer-bad"
	CtrAnswerUnknownTo  = "peer-answer-unknown_to"
	CtrInboundBusy      = "peer-inbound-busy"
	CtrInboundBad       = "peer-inbound-bad"
	CtrInboundSpooled   = "peer-inbound-spooled"
	CtrRelayHomeUp      = "relay-home-up"
	CtrRelayHomeReconn  = "relay-home-reconnect"
	CtrBytesDirectTx    = "peer-bytes-direct-tx"
	CtrBytesDirectRx    = "peer-bytes-direct-rx"
	CtrBytesRelayTx     = "peer-bytes-relay-tx"
	CtrBytesRelayRx     = "peer-bytes-relay-rx"
	CtrTokenIssued      = "peer-token-issued"
	CtrTokenRedeemed    = "peer-token-redeemed"
	CtrTokenRefused     = "peer-token-refused"
	CtrIdleClosed       = "peer-idle-closed"
	CtrInboundUnknownTo = "peer-inbound-unknown_to"
	CtrConnLimit        = "peer-conn-limit" // a connection refused at MaxConnsPerEndpoint or MaxConns
)

// counterNames are every node-level counter this package reports, so that Stats lists each one,
// zero included.
var counterNames = []string{
	CtrDial, CtrDialFail, CtrAccept, CtrConnRefused, CtrRelayDropped, CtrKnockRefused,
	CtrPathDirect, CtrPathRelay, CtrRelayRetired, CtrDeliver, CtrAnswerAck, CtrAnswerNack,
	CtrAnswerBusy, CtrAnswerBad, CtrAnswerUnknownTo, CtrInboundBusy, CtrInboundBad, CtrInboundSpooled,
	CtrRelayHomeUp, CtrRelayHomeReconn, CtrBytesDirectTx, CtrBytesDirectRx, CtrBytesRelayTx,
	CtrBytesRelayRx, CtrTokenIssued, CtrTokenRedeemed, CtrTokenRefused, CtrIdleClosed,
	CtrInboundUnknownTo, CtrConnLimit,
}

// counters is a fixed set of named counters.
type counters struct {
	once sync.Once
	m    map[string]*atomic.Uint64
}

func (c *counters) init() {
	c.once.Do(func() {
		c.m = make(map[string]*atomic.Uint64, len(counterNames))
		for _, n := range counterNames {
			c.m[n] = new(atomic.Uint64)
		}
	})
}

func (c *counters) add(name string, n uint64) {
	c.init()
	if v := c.m[name]; v != nil {
		v.Add(n)
	}
}

func (c *counters) inc(name string) { c.add(name, 1) }

func (c *counters) get(name string) uint64 {
	c.init()
	if v := c.m[name]; v != nil {
		return v.Load()
	}
	return 0
}

// set stores n (counters mirrored from go-iroh's own metrics).
func (c *counters) set(name string, n uint64) {
	c.init()
	if v := c.m[name]; v != nil {
		v.Store(n)
	}
}

func (c *counters) snapshot() map[string]uint64 {
	c.init()
	out := make(map[string]uint64, len(c.m))
	for n, v := range c.m {
		out[n] = v.Load()
	}
	return out
}

// CounterNames returns the node-level counter names in order.
func CounterNames() []string {
	out := append([]string(nil), counterNames...)
	sort.Strings(out)
	return out
}

// options are the settings of New that no configuration file reaches.
type options struct {
	rule  addrRule
	now   func() time.Time
	cache string // path of the path cache file ("" for none)
	// hostAddrs lists the host's interface addresses (hostAddrs when nil; tests set it).
	hostAddrs func() []netip.Addr
}

// Option changes a setting of New.
type Option func(*options)

// WithPathCache keeps the direct-path cache in the file at path (<home>/node/paths.cbor, 4.4.2).
func WithPathCache(path string) Option { return func(o *options) { o.cache = path } }

// withLoopback lets loopback addresses pass the address rules. Tests only: a relay and two
// endpoints on one host.
func withLoopback() Option { return func(o *options) { o.rule.loopback = true } }

// withHostAddrs replaces the host's interface addresses. Tests only.
func withHostAddrs(f func() []netip.Addr) Option { return func(o *options) { o.hostAddrs = f } }

func (o *options) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

package nodesvc

import (
	"context"
	"time"
)

// HubPool is the node's set of hub connections (3.3.1): one push connection per hub carrying every
// identity homed or on standby there, the watch connections of handed rows, the long-poll
// fallback, the roster cache and the hub health states. Implemented by internal/hubpool (D2).
//
// Lifecycle as the node drives it: Start once, then Attach for every identity that starts and
// Detach for every identity that stops (in any order, from any goroutine), Status and Refresh at
// any time, and Close once at the end. Attach, Detach, Status and Refresh are safe for concurrent
// use and must not block on the network for longer than their context allows.
type HubPool interface {
	// Start loads the node's hub state from cfg.Dir (hubs.json: federation key state, roster,
	// records, hub KELs; 3.4.5) and begins the background work. It returns once the pool can
	// accept Attach; the first roster refresh may still be running.
	Start(ctx context.Context, cfg HubPoolConfig) error
	// Attach adds a running identity: the pool subscribes it at each of its mailbox hubs (home and
	// standbys, 3.3.1), registers or refreshes its standby mailboxes (3.3.3, 3.3.6) and begins
	// delivering its mail through id.Mail. A second Attach under the same name replaces the
	// first. The returned view is what the identity's daemon uses to send and to watch.
	Attach(ctx context.Context, id HubIdentity) (IdentityHubs, error)
	// Detach removes the identity named name: its subscriptions end (unsub), its watches close
	// and nothing more is delivered to it. Idempotent. After Detach returns the pool calls no
	// method of that HubIdentity again.
	Detach(name string)
	// Refresh refreshes the roster and the hub records now (anet node hubs --refresh, 3.4.5).
	Refresh(ctx context.Context) error
	// Status is the pool and roster state for POST /node/hubs, anet status and anet doctor.
	Status() HubPoolStatus
	// Relays lists the relays the peer stack may use: the home relay first, then the relays of
	// the node's mailbox hubs (4.1.3, SR-20). Empty until a roster is held.
	Relays() []Relay
	// Close detaches every identity and closes the connections gracefully: the watch connections
	// one by one over a uniformly random 0-30 s, then the push connections (3.2, SR-22). It
	// returns when ctx ends at the latest.
	Close(ctx context.Context) error
}

// HubPoolConfig is what the node gives the pool at Start.
type HubPoolConfig struct {
	// Dir is the node directory (<home>/node, 0700): hubs.json lives here, per-hub queues of an
	// identity live in that identity's data directory (<data>/hubq/, 3.3.4).
	Dir string
	// Prefer and Exclude are node.json hubs.prefer and hubs.exclude (3.3.2).
	Prefer, Exclude []string
	// Push is node.json push.enabled: false keeps every hub on long poll (diagnostics).
	Push bool
	// UserAgent is "anet/<version>" (3.1.2).
	UserAgent string
	// Logf writes one node-level log line (node.log). Never with an AID, rid, handle or dack.
	Logf func(format string, args ...any)
	// Events, when set, receives pool events; it must not block.
	Events func(HubEvent)
}

// HubEventKind names a HubEvent.
type HubEventKind uint8

const (
	// HubStateChanged: one hub's state changed (Hub, State).
	HubStateChanged HubEventKind = iota + 1
	// RelaysChanged: the relay list (Relays) changed; the node updates the peer stack's relay map.
	RelaysChanged
	// RosterChanged: a newer roster was accepted.
	RosterChanged
)

// HubEvent is one event of the pool.
type HubEvent struct {
	Kind  HubEventKind
	Hub   string   // hub AID (HubStateChanged)
	State HubState // HubStateChanged
}

// HubState is a hub's health state (3.3.4).
type HubState string

const (
	HubUnknown  HubState = "unknown"  // not tried yet
	HubUp       HubState = "up"       // the push connection is established
	HubDegraded HubState = "degraded" // push failed, an HTTPS exchange succeeded within 60 s
	HubDown     HubState = "down"     // 60 s and 3 consecutive failures of push and HTTPS
)

// Relay is one relay the peer stack may use (4.1.3).
type Relay struct {
	URL     string // "https://host[:port]/", a roster relay URL
	QADPort uint16 // UDP port of the QAD service on the relay host, 0 for none
	Hub     string // AID of the hub that runs it
	Home    bool   // the node's home relay
}

// HubIdentity is what the pool needs from one hosted identity. The daemon implements it
// (internal/daemon); every method is safe for concurrent use and returns promptly.
type HubIdentity interface {
	// Name is the identity's name in its home ("default" or <name>).
	Name() string
	// AID is the identity's agent identifier.
	AID() string
	// HomeHub is config.json hub_url and the hub AID pinned at join ("", "" before a hub
	// registration). A home hub outside the roster is used only as this identity's home (3.4.5).
	HomeHub() (url, aid string)
	// StandbyHubs is config.json standby_hubs: auto=true for "auto" (also when absent), else the
	// listed hub API URLs (0-2, 3.3.2).
	StandbyHubs() (auto bool, urls []string)
	// Sign signs one hub request with the identity's current KEL key and its per-hub RC1 clock.
	// It refuses while the identity's key state does not allow signing (KEL D-1, deactivated).
	Sign(req SignRequest) (Signature, error)
	// Mail runs the identity's receive pipeline on one mailbox row (3.1.5, at the row's
	// AcceptedAt) and returns the decision: ack (accepted or refused for good, with handle and
	// dack when the pipeline gives them) or defer (refused for now). An item without Env is
	// fetched by the pool before Mail is called (the poison-message rule of 3.1.5 is the pool's).
	Mail(ctx context.Context, item MailItem) (MailDecision, error)
	// Cursor is the per-hub resume cursor: every row up to it was acked or deferred (3.1.5).
	Cursor(hubAID string) uint64
	// SetCursor moves the cursor forward (never back) and persists it.
	SetCursor(hubAID string, after uint64) error
	// Notice hands the identity a witness notice from its home hub (KEL D-50, 3.1.5); notices
	// from standby hubs are not passed on.
	Notice(hubAID string, notice []byte)
	// Drained records a drained round at hub hubAID as of asOf (unix ms), for the epoch-key
	// deletion rule (FS-K9 to FS-K11, 3.3.4).
	Drained(hubAID string, asOf uint64)
}

// MailItem is one mailbox row as a hub offered it (push frame `mail` item, or a long-poll row).
type MailItem struct {
	Hub        string // AID of the hub holding the row
	ID         uint64 // row id at that hub
	AcceptedAt uint64 // unix ms (`at`)
	Size       uint64
	Env        []byte // the envelope bytes
}

// MailVerdict is the decision on one MailItem.
type MailVerdict uint8

const (
	// MailAck: accepted or permanently refused; the row may be deleted.
	MailAck MailVerdict = iota + 1
	// MailDefer: refused for now; the row stays in the mailbox (`defer` frame).
	MailDefer
)

// MailDecision is the identity's answer to one MailItem.
type MailDecision struct {
	Verdict MailVerdict
	Handle  []byte // 16 bytes or nil; with DAck or neither
	DAck    []byte // 80 bytes or nil
}

// IdentityHubs is the pool as one attached identity's daemon sees it. D2 adds what the outbox
// needs (send-hub choice of 3.3.4, watches of 3.2, the shared HTTP clients).
type IdentityHubs interface {
	// Hubs lists this identity's mailbox hubs with role and state (anet status --json "hubs").
	Hubs() []IdentityHub
}

// IdentityHub is one mailbox hub of one identity.
type IdentityHub struct {
	URL   string   `json:"url"`
	AID   string   `json:"aid,omitempty"`
	Role  string   `json:"role"` // "home" or "standby"
	State HubState `json:"state"`
	// Transport is how mail arrives from this hub: "push", "longpoll", "poll" (the 0.3.9 loop of
	// internal/daemon) or "none".
	Transport string `json:"transport"`
}

// HubPoolStatus is the state of the pool (POST /node/hubs).
type HubPoolStatus struct {
	// Available is false for the Unavailable pool: the identities poll their home hubs
	// themselves (0.3.9 hub client).
	Available bool          `json:"available"`
	Roster    *RosterStatus `json:"roster,omitempty"`
	Hubs      []HubStatus   `json:"hubs"`
}

// RosterStatus describes the held roster (3.4.2).
type RosterStatus struct {
	Seq       uint64    `json:"seq"`
	Issued    time.Time `json:"issued"`
	Expires   time.Time `json:"expires"`
	Fetched   time.Time `json:"fetched"`
	Valid     bool      `json:"valid"`
	InGrace   bool      `json:"in_grace,omitempty"` // expired, within the 7-day grace
	Hubs      int       `json:"hubs"`
	KeyRotate bool      `json:"key_rotated,omitempty"` // the held key state moved to next_key
}

// HubStatus is one hub of the pool.
type HubStatus struct {
	AID        string    `json:"aid,omitempty"`
	URL        string    `json:"url"`
	State      HubState  `json:"state"`
	Since      time.Time `json:"since,omitempty"`
	Transport  string    `json:"transport"`
	Identities []string  `json:"identities,omitempty"` // names of the identities it carries
	Roles      []string  `json:"roles,omitempty"`      // roster roles
}

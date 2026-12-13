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
	// NoteTSStale tells the identity that the hub with AID hubAID refused a signature as
	// ts_stale and named floor (RC1): its clock for that hub moves above floor unless the floor
	// is beyond what other hubs accept (false: do not retry).
	NoteTSStale(hubAID string, floor uint64) bool
	// Mail runs the identity's receive pipeline on one mailbox row (3.1.5, at the row's
	// AcceptedAt) and returns the decision: ack (accepted or refused for good, with handle and
	// dack when the pipeline gives them) or defer (refused for now). An item without Env is
	// fetched by the pool before Mail is called (the poison-message rule of 3.1.5 is the pool's).
	Mail(ctx context.Context, item MailItem) (MailDecision, error)
	// Cursor is the per-hub resume cursor: every row up to it was acked or deferred (3.1.5).
	Cursor(hubAID string) uint64
	// SetCursor moves the cursor forward (never back) and persists it.
	SetCursor(hubAID string, after uint64) error
	// Notice hands the identity a witness notice from its home hub (KEL D-50, 3.1.5): the
	// NoticeWire bytes, or noticeErr (quarantine, not_admitted, not_witness) when the hub gave
	// none. Notices from standby hubs are not passed on.
	Notice(hubAID string, notice []byte, noticeErr string)
	// Drained records a drained round at hub hubAID as of asOf (unix ms), for the epoch-key
	// deletion rule (FS-K9 to FS-K11, 3.3.4).
	Drained(hubAID string, asOf uint64)
	// Held records that the row id at hub hubAID was deferred (kid is the outer kid of its
	// envelope, nil when unknown), and Released that it is gone or acknowledged: the epoch-key
	// deletion rule keeps every key a mailbox holds an envelope for (FS-K10).
	Held(hubAID string, id uint64, kid []byte)
	Released(hubAID string, id uint64)

	// Context is the identity's context: it carries the identity's safego owner, so that the
	// pool's work for this identity (its receive pipeline, its standby registrations) runs under
	// it (SR-14), and it ends when the identity stops.
	Context() context.Context
	// QueueDir is the directory of the identity's per-hub persistent queues (<data>/hubq, 3.3.4).
	QueueDir() string
	// StandbyMaterial is what POST /v4/mailbox/standby carries (3.3.6): the identity's KEL, its
	// current signed key set, its newest witness notice from the home hub and the key set's
	// prev_seq. It fails while the identity has no notice or no key set.
	StandbyMaterial() (StandbyMaterial, error)
}

// StandbyMaterial is the body of a standby registration (3.3.6), as raw bytes.
type StandbyMaterial struct {
	KEL     []byte // MarshalKEL of the identity's key history
	Keys    []byte // the current SignedEncKeySet
	Notice  []byte // NoticeWire from the home hub, at most NoticeMaxAge old
	PrevSeq uint64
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

// IdentityHubs is the pool as one attached identity's daemon sees it: its mailbox hubs, the
// send-hub choice of 3.3.4, the watches of 3.2 and the publications to its standby hubs.
type IdentityHubs interface {
	// Hubs lists this identity's mailbox hubs with role and state (anet status --json "hubs").
	Hubs() []IdentityHub
	// SendHub is the hub a send goes through now (3.3.4 step 1): the home hub when it is up or
	// degraded; else the identity's standby hubs in order, node.json hubs.prefer, then any other
	// roster mailbox hub that is up. A first contact (kind 0) needs a session at the home hub and
	// is given only the home (ok false while the home is down: it waits).
	SendHub(firstContact bool) (SendHub, bool)
	// HubDown reports whether this node sees the hub with AID hubAID down (3.3.4 step 3).
	HubDown(hubAID string) bool
	// Report feeds the outcome of one HTTPS exchange the daemon had with a hub of the pool into
	// that hub's health state (3.3.4).
	Report(hubURL string, ok bool)
	// Watch opens a watch connection for one handed row (3.2). It fails when no watch can be
	// opened (the caller then uses POST /relay/status on its schedule).
	Watch(ctx context.Context, req WatchRequest) (Watch, error)
	// Publish queues a publication for every standby hub of the identity (3.3.4, SR-11): it is
	// retried until each hub accepts it. The home hub is published to by the daemon itself.
	Publish(p Publication) error
	// RevocationPending reports whether a revocation of capID has not yet been confirmed by the
	// standby hub with AID hubAID: an envelope from that hub under that capability is refused at
	// step 0 (counter cap-revoked-pending-standby).
	RevocationPending(hubAID string, capID []byte) bool
}

// SendHub is a hub a send may go through.
type SendHub struct {
	URL  string
	AID  string
	Role string // "home", "standby", "prefer" or "other"
}

// PublicationKind names a Publication.
type PublicationKind uint8

const (
	// PublishKeys: POST /agents/{aid}/keys with Body the KeysPublishRequest JSON.
	PublishKeys PublicationKind = iota + 1
	// PublishKEL: POST /agents/kel:push with Body the KELPushRequest JSON.
	PublishKEL
	// PublishRevocations: POST /mailbox/revoke; CapIDs are the withdrawn capability ids.
	PublishRevocations
)

// Publication is one publication that changes what a hub accepts for the identity.
type Publication struct {
	Kind   PublicationKind
	Body   []byte   // PublishKeys, PublishKEL
	CapIDs [][]byte // PublishRevocations
}

// WatchRequest opens a watch (3.2): the versions of one row handed to the hub at Hub (its API
// URL), all queued at ViaHub ("" for that hub itself). Deadline is when the node closes the watch
// in any case: 15 minutes after the hand-over.
type WatchRequest struct {
	Hub      string
	Items    []WatchItem
	ViaHub   string
	Deadline time.Time
}

// WatchItem is one version: rid and handle, base64url without padding.
type WatchItem struct {
	RID    string
	Handle string
}

// WatchStatusItem is one item of a status frame: state queued, done (with DAck) or unknown.
type WatchStatusItem struct {
	RID   string
	State string
	DAck  string
}

// WatchEnd says how a watch ended.
type WatchEnd struct {
	// Code is the WebSocket close code (0 when the connection failed without one).
	Code int
	// Fallback: the hub refused the watch or closed it early (4503, an error); the node uses
	// POST /relay/status on its schedule.
	Fallback bool
}

// Watch is one open watch connection.
type Watch interface {
	// Status delivers each status frame; it is closed when the watch ends.
	Status() <-chan []WatchStatusItem
	// Got confirms done items the node has processed (got frame).
	Got(rids []string)
	// Close closes the watch (code 1000). Idempotent.
	Close()
	// End is how the watch ended, valid once Status is closed.
	End() WatchEnd
}

// IdentityHub is one mailbox hub of one identity.
type IdentityHub struct {
	URL   string   `json:"url"`
	AID   string   `json:"aid,omitempty"`
	Role  string   `json:"role"` // "home" or "standby"
	State HubState `json:"state"`
	// Transport is how mail arrives from this hub: "push", "longpoll", "poll" (the 0.3.9 loop of
	// internal/daemon), "wire3" (the hub refused hub wire 4; the identity's daemon polls it over
	// wire 3) or "none".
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

// StandbyControl is the part of an identity's view that anet hub standby uses (3.5.5): the pool's
// view implements it next to IdentityHubs.
type StandbyControl interface {
	// CheckStandby says why the hub at url cannot be one of this identity's standby hubs, nil
	// when it can: a hub of the held roster with the role mailbox, other than the home hub and
	// not excluded by node.json, while the home hub is itself a roster hub (3.3.2, 3.4.5).
	CheckStandby(url string) error
	// ApplyStandbys applies a changed standby_hubs at once: a hub that is no longer a standby is
	// drained and left (POST /v4/mailbox/standby:leave), a new one is registered. It returns the
	// outcome per hub.
	ApplyStandbys(ctx context.Context) []StandbyChange
	// Standbys lists this identity's standby hubs with their state and registration.
	Standbys() []StandbyLine
}

// StandbyChange is the outcome of one registration or leave of ApplyStandbys.
type StandbyChange struct {
	URL     string `json:"url"`
	AID     string `json:"aid,omitempty"`
	Action  string `json:"action"`            // "registered" or "left"
	Pending uint64 `json:"pending,omitempty"` // rows the hub deleted with the mailbox (left)
	Error   string `json:"error,omitempty"`   // the action did not happen
}

// StandbyLine is one standby hub of an identity.
type StandbyLine struct {
	URL        string   `json:"url"`
	AID        string   `json:"aid,omitempty"`
	State      HubState `json:"state"`
	Registered bool     `json:"registered"`
}

// SharedFetch is the part of an identity's view that reads an anonymous answer every identity at
// the same hub shares (idle cost per node, 3.1, 8.4): GET /hub/kels and GET /x402/issuance/head at
// the identity's home hub. The pool fetches each once per hub and serves it to every identity for
// maxAge; neither request is signed and neither answer depends on the identity. The pool's view
// implements it next to IdentityHubs.
type SharedFetch interface {
	// SharedGet answers GET route at the home hub: from the pool's copy when it is at most maxAge
	// old, else from one fetch that concurrent callers share. Only the 200 answers are kept.
	SharedGet(ctx context.Context, route string, maxAge time.Duration) (status int, body []byte, err error)
}

// RevocationLister is implemented by a HubIdentity that names its live revocations: the
// capability ids it withdrew whose capabilities have not expired. The pool sends them to a
// standby after its first accepted registration and after one that follows a gap, since the
// registration carries none (review N-1).
type RevocationLister interface {
	LiveRevocations() ([][]byte, error)
}

package hubpool

// frames.go: the frames of the push and watch channels as the node reads and writes them
// (connectivity v2, 3.1.4 and 3.2). Every frame the hub sends is checked against the registry's
// frame table before it is decoded (wsframe.Validate, CORE-E7): an unknown member, a missing
// required member, a wrong type, a number above 2^53-1, a duplicate member or U+0000 is a bad
// frame, answered by closing with 4400.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/ANetResearch/ANetCore/wire"
	"github.com/ANetResearch/ANetCore/wire/wsframe"
)

// Subprotocols and paths of the channels (3.1.2, 3.2).
const (
	PushSubprotocol  = "anet.push.v4"
	WatchSubprotocol = "anet.watch.v4"
	PushPath         = "/v4/push"
	WatchPath        = "/v4/watch"
)

// Close codes (3.1.10).
const (
	closeNormal     = 1000
	closeHubNormal  = 4000
	closeBadFrame   = 4400
	closeNoSub      = 4401
	closeSilence    = 4408
	closeRateLimit  = 4429
	closeOverloaded = 4503
	closeTooLarge   = 1009
)

// Frame size limits (3.1.4, registry ws_frames.*.max_bytes).
const (
	pushReadLimit = 4 << 20 // hub to node
	// The hub's flow-control window per subscription (3.1.6): undecided items and inline bytes.
	pushWindowItems = 1000
	pushWindowBytes = 16 << 20
	pushWriteLimit  = 1 << 20  // node to hub
	watchLimit      = 64 << 10 // both directions
)

var (
	channelsOnce sync.Once
	pushChannel  *wire.Channel
	watchChannel *wire.Channel
)

func channels() (*wire.Channel, *wire.Channel) {
	channelsOnce.Do(func() {
		reg := wire.MustLoad()
		pushChannel = reg.Channel("push")
		watchChannel = reg.Channel("watch")
	})
	return pushChannel, watchChannel
}

// errBadFrame is a frame from the hub that fails strict decoding.
var errBadFrame = errors.New("hubpool: bad frame from the hub")

// decodeHubFrame validates msg as a frame the hub sends on the channel and decodes it into v.
func decodeHubFrame(ch *wire.Channel, msg []byte) (string, map[string]json.RawMessage, error) {
	t, err := wsframe.Validate(ch, "hub", msg)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(msg, &m); err != nil {
		return "", nil, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	return t, m, nil
}

// decodeInto decodes a validated frame into v (encoding/json reads a validated frame exactly).
func decodeInto(msg []byte, v any) error {
	if err := json.Unmarshal(msg, v); err != nil {
		return fmt.Errorf("%w: %v", errBadFrame, err)
	}
	return nil
}

// ---- push, hub to node ----

type helloFrame struct {
	T         string `json:"t"`
	V         uint64 `json:"v"`
	Hub       string `json:"hub"`
	Nonce     string `json:"nonce"`
	TS        uint64 `json:"ts"`
	InlineMax uint64 `json:"inline_max"`
	HB        uint64 `json:"hb"`
	RosterSeq uint64 `json:"roster_seq"`
}

type subOKFrame struct {
	T           string `json:"t"`
	AID         string `json:"aid"`
	Pending     uint64 `json:"pending"`
	Notice      string `json:"notice,omitempty"`
	NoticeError string `json:"notice_error,omitempty"`
}

type subErrFrame struct {
	T          string  `json:"t"`
	AID        string  `json:"aid"`
	Reason     string  `json:"reason"`
	RetryAfter *uint64 `json:"retry_after,omitempty"`
}

type mailItem struct {
	ID   uint64 `json:"id"`
	At   uint64 `json:"at"`
	Size uint64 `json:"size"`
	Env  string `json:"env,omitempty"`
}

type mailFrame struct {
	T     string     `json:"t"`
	AID   string     `json:"aid"`
	Items []mailItem `json:"items"`
	More  bool       `json:"more"`
}

type ackedFrame struct {
	T      string `json:"t"`
	AID    string `json:"aid"`
	Ref    uint64 `json:"ref"`
	Acked  uint64 `json:"acked"`
	Stored uint64 `json:"stored"`
}

type noticeFrame struct {
	T           string `json:"t"`
	AID         string `json:"aid"`
	Notice      string `json:"notice,omitempty"`
	NoticeError string `json:"notice_error,omitempty"`
}

type aidFrame struct {
	T   string `json:"t"`
	AID string `json:"aid"`
}

type byeFrame struct {
	T          string  `json:"t"`
	Reason     string  `json:"reason"`
	RetryAfter *uint64 `json:"retry_after,omitempty"`
}

type errFrame struct {
	T      string  `json:"t"`
	Reason string  `json:"reason"`
	Ref    *uint64 `json:"ref,omitempty"`
	AID    string  `json:"aid,omitempty"`
	Item   *uint64 `json:"item,omitempty"`
}

// ---- push, node to hub ----

type subFrame struct {
	T         string `json:"t"`
	AID       string `json:"aid"`
	Seq       uint64 `json:"seq"`
	TS        uint64 `json:"ts"`
	Authority string `json:"authority"`
	Sig       string `json:"sig"`
	After     uint64 `json:"after"`
}

type ackItem struct {
	ID     uint64 `json:"id"`
	Handle string `json:"handle,omitempty"`
	DAck   string `json:"dack,omitempty"`
}

type ackFrame struct {
	T     string    `json:"t"`
	Ref   uint64    `json:"ref"`
	AID   string    `json:"aid"`
	Items []ackItem `json:"items"`
}

type deferFrame struct {
	T   string   `json:"t"`
	AID string   `json:"aid"`
	IDs []uint64 `json:"ids"`
}

type redoFrame struct {
	T     string `json:"t"`
	AID   string `json:"aid"`
	After uint64 `json:"after"`
}

// ---- watch ----

type watchHelloFrame struct {
	T   string `json:"t"`
	V   uint64 `json:"v"`
	Hub string `json:"hub"`
}

// WatchItem is one version of a row a watch asks about: the rid of the send answer and the handle
// of the version's ack key, both base64url without padding (as a /relay/status item).
type WatchItem struct {
	RID    string `json:"rid"`
	Handle string `json:"handle"`
}

type watchFrame struct {
	T      string      `json:"t"`
	Items  []WatchItem `json:"items"`
	ViaHub string      `json:"via_hub,omitempty"`
}

type watchStatusItem struct {
	RID   string `json:"rid"`
	State string `json:"state"`
	DAck  string `json:"dack,omitempty"`
}

type watchStatusFrame struct {
	T     string            `json:"t"`
	Items []watchStatusItem `json:"items"`
}

type gotFrame struct {
	T    string   `json:"t"`
	RIDs []string `json:"rids"`
}

// encodeNodeFrame marshals a frame the node sends and checks it against the registry, so that the
// node never sends a frame the hub would refuse as bad.
func encodeNodeFrame(ch *wire.Channel, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if _, err := wsframe.Validate(ch, "node", b); err != nil {
		return nil, fmt.Errorf("hubpool: a frame this node built is not valid: %w", err)
	}
	return b, nil
}

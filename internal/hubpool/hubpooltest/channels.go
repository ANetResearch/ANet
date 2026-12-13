// Package hubpooltest is a fake hub for tests of the hub pool and of the daemon: the push and
// watch channels of hub wire 4 (connectivity v2, 3.1 and 3.2) over a Backend, and a complete
// in-memory hub (Hub) with the routes the pool calls. It follows the frame tables of the ANetCore
// registry: every frame it sends is checked by wsframe, every frame it receives is decoded
// strictly. It is for tests only.
package hubpooltest

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/relayauth"
	"github.com/ANetResearch/ANetCore/wire"
	"github.com/ANetResearch/ANetCore/wire/wsframe"

	"github.com/ANetResearch/ANet/internal/safego"
)

// Row is one mailbox row.
type Row struct {
	ID  uint64
	At  uint64
	Env []byte
}

// AckItem is one acknowledged row with its delivery token (both or neither).
type AckItem struct {
	ID     uint64
	Handle []byte
	DAck   []byte
}

// StatusItem is one watched version and its state.
type StatusItem struct {
	RID    []byte
	Handle []byte
	State  string // queued, done, unknown
	DAck   []byte
}

// Backend is the mailbox store the channels serve.
type Backend interface {
	HubAID() string
	// KEL is the key history the hub holds for aid (registered or standby), and whether the aid
	// is a standby mailbox.
	KEL(aid string) (kel []identity.SignedEvent, standby, ok bool)
	// Rows are the rows of aid above after, ascending, at most limit; more says that more follow.
	Rows(aid string, after uint64, limit int) (rows []Row, more bool)
	// Ack deletes the rows of items and keeps their tokens.
	Ack(aid string, items []AckItem) (acked, stored int)
	// Notice is the witness notice for aid (home only).
	Notice(aid string) (notice []byte, noticeErr string)
	// Status answers watched items (state and dack filled in).
	Status(items []StatusItem, viaHub string) []StatusItem
	// Got cuts the dacks of rids (the watch got frame).
	Got(rids [][]byte)
	// Floor checks a signature time against the identity's RC1 floor and raises it: "" when
	// accepted, else ts_stale or replayed.
	Floor(aid string, ts uint64, sig string) string
}

// Channels serves /v4/push and /v4/watch over a Backend.
type Channels struct {
	B Backend

	mu sync.Mutex
	// Authorities a sub may name (3.1.3).
	Authorities map[string]bool
	// HelloHub, when set, is the hub AID the hello names instead of the backend's (SR-1 tests).
	HelloHub string
	// Refuse, when set, refuses every upgrade with this status and reason.
	RefuseStatus int
	RefuseReason string
	RetryAfter   int
	// InlineMax is the inline limit of mail items (262144 when 0).
	InlineMax uint64
	// HB is the ping interval stated in hello (25 when 0); PingEvery is the real one (no ping
	// when 0).
	HB        uint64
	PingEvery time.Duration
	// HelloTS, when set, replaces the hub clock in the hello.
	HelloTS func() uint64
	// RosterSeq is the roster_seq the hello states.
	RosterSeq uint64
	// SubErr, when set for an AID, refuses its subs with that reason.
	SubErr map[string]string

	watchFail int

	// Events are the connection events in order: "watch-closed", "unsub", "push-closed".
	Events []Event

	conns   map[*pushConn]struct{}
	watches map[*watchConn]struct{}
	byAID   map[string]*pushConn
	// Counters.
	Subs, SubErrs, Acks, Defers, Redos, NoticeReqs, Upgrades, Unsubs, Gots int
	SubAuthorities                                                         []string
	SubAfter                                                               []uint64
}

// Event is one connection event and when it happened.
type Event struct {
	Kind string
	At   time.Time
}

func (c *Channels) event(kind string) {
	c.mu.Lock()
	c.Events = append(c.Events, Event{Kind: kind, At: time.Now()})
	c.mu.Unlock()
}

// EventLog is a copy of Events.
func (c *Channels) EventLog() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.Events...)
}

// NewChannels returns channels over b.
func NewChannels(b Backend) *Channels {
	return &Channels{B: b, Authorities: map[string]bool{}, SubErr: map[string]string{},
		conns: map[*pushConn]struct{}{}, watches: map[*watchConn]struct{}{}, byAID: map[string]*pushConn{}}
}

// Locked runs f with the channels' lock held (for changing SubErr and the other fields).
func (c *Channels) Locked(f func(c *Channels)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

// Count reads a counter under the lock.
func (c *Channels) Count(f func(c *Channels) int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return f(c)
}

// AllowAuthority adds an authority a sub may name.
func (c *Channels) AllowAuthority(a string) {
	c.mu.Lock()
	c.Authorities[a] = true
	c.mu.Unlock()
}

var (
	chOnce          sync.Once
	pushCh, watchCh *wire.Channel
)

func channels() (*wire.Channel, *wire.Channel) {
	chOnce.Do(func() {
		r := wire.MustLoad()
		pushCh, watchCh = r.Channel("push"), r.Channel("watch")
	})
	return pushCh, watchCh
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func unb64(s string) ([]byte, error) { return base64.RawURLEncoding.Strict().DecodeString(s) }

// refuse writes a wire-3 refusal.
func refuse(w http.ResponseWriter, status int, reason string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"reason": reason, "error": "refused by the test hub"})
}

// upgradeChecks applies the order of 3.1.2 to an upgrade request.
func upgradeChecks(w http.ResponseWriter, r *http.Request, proto string, push bool) bool {
	if r.Method != http.MethodGet {
		refuse(w, 404, "not_found", 0)
		return false
	}
	wv, err := strconv.Atoi(r.Header.Get("X-ANet-Wire"))
	switch {
	case err != nil || wv < 4:
		refuse(w, 426, "wire_too_old", 0)
		return false
	case wv > 4:
		refuse(w, 400, "wire_too_new", 0)
		return false
	}
	if r.Header.Get("Upgrade") == "" || r.Header.Get("Sec-WebSocket-Protocol") != proto {
		refuse(w, 400, "bad_request", 0)
		return false
	}
	for _, h := range []string{"X-ANet-AID", "X-ANet-TS", "X-ANet-Seq", "X-ANet-Sig"} {
		if r.Header.Get(h) != "" {
			if push {
				refuse(w, 400, "bad_request", 0)
			} else {
				refuse(w, 400, "identity_headers_not_allowed", 0)
			}
			return false
		}
	}
	return true
}

// ---- push ----

type pushConn struct {
	c      *Channels
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	nonce  []byte
	mu     sync.Mutex
	subs   map[string]*pushSub
	wmu    sync.Mutex
}

type pushSub struct {
	aid      string
	cursor   uint64
	inflight map[uint64]bool
}

// PushHandler serves GET /v4/push.
func (c *Channels) PushHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !upgradeChecks(w, r, "anet.push.v4", true) {
			return
		}
		c.mu.Lock()
		rs, rr, ra := c.RefuseStatus, c.RefuseReason, c.RetryAfter
		c.Upgrades++
		c.mu.Unlock()
		if rs != 0 {
			refuse(w, rs, rr, ra)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"anet.push.v4"},
			InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		ws.SetReadLimit(1 << 20)
		pc := &pushConn{c: c, ws: ws, subs: map[string]*pushSub{}}
		pc.ctx, pc.cancel = context.WithCancel(context.Background())
		pc.nonce = make([]byte, 32)
		_, _ = rand.Read(pc.nonce)
		c.mu.Lock()
		c.conns[pc] = struct{}{}
		hub := c.B.HubAID()
		if c.HelloHub != "" {
			hub = c.HelloHub
		}
		hb, inl, ts := c.HB, c.inlineMax(), uint64(time.Now().UnixMilli())
		if c.HelloTS != nil {
			ts = c.HelloTS()
		}
		ping, rseq := c.PingEvery, c.RosterSeq
		c.mu.Unlock()
		if hb == 0 {
			hb = 25
		}
		defer func() {
			c.event("push-closed")
			c.mu.Lock()
			delete(c.conns, pc)
			for aid, o := range c.byAID {
				if o == pc {
					delete(c.byAID, aid)
				}
			}
			c.mu.Unlock()
			pc.cancel()
		}()
		if err := pc.send(map[string]any{"t": "hello", "v": 4, "hub": hub, "nonce": b64(pc.nonce), "ts": ts,
			"inline_max": inl, "hb": hb, "roster_seq": rseq}); err != nil {
			return
		}
		if ping > 0 {
			safego.Go(context.Background(), "hubpooltest.ping", func() {
				t := time.NewTicker(ping)
				defer t.Stop()
				for {
					select {
					case <-pc.ctx.Done():
						return
					case <-t.C:
						pctx, cancel := context.WithTimeout(pc.ctx, 5*time.Second)
						_ = ws.Ping(pctx)
						cancel()
					}
				}
			})
		}
		for {
			typ, msg, err := ws.Read(pc.ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				pc.closeBad()
				return
			}
			if err := pc.onFrame(msg); err != nil {
				return
			}
		}
	})
}

func (c *Channels) inlineMax() uint64 {
	if c.InlineMax == 0 {
		return 262144
	}
	return c.InlineMax
}

func (pc *pushConn) send(v any) error {
	p, _ := channels()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := wsframe.Validate(p, "hub", b); err != nil {
		return err
	}
	pc.wmu.Lock()
	defer pc.wmu.Unlock()
	ctx, cancel := context.WithTimeout(pc.ctx, 5*time.Second)
	defer cancel()
	return pc.ws.Write(ctx, websocket.MessageText, b)
}

func (pc *pushConn) closeBad() {
	_ = pc.send(map[string]any{"t": "err", "reason": "bad_frame"})
	_ = pc.ws.Close(4400, "")
}

func (pc *pushConn) onFrame(msg []byte) error {
	p, _ := channels()
	t, err := wsframe.Validate(p, "node", msg)
	if err != nil {
		pc.closeBad()
		return err
	}
	var f struct {
		AID       string `json:"aid"`
		Seq       uint64 `json:"seq"`
		TS        uint64 `json:"ts"`
		Authority string `json:"authority"`
		Sig       string `json:"sig"`
		After     uint64 `json:"after"`
		Ref       uint64 `json:"ref"`
		Items     []struct {
			ID     uint64 `json:"id"`
			Handle string `json:"handle"`
			DAck   string `json:"dack"`
		} `json:"items"`
		IDs []uint64 `json:"ids"`
	}
	if err := json.Unmarshal(msg, &f); err != nil {
		pc.closeBad()
		return err
	}
	c := pc.c
	switch t {
	case "sub":
		return pc.onSub(f.AID, f.Seq, f.TS, f.Authority, f.Sig, f.After)
	case "unsub":
		pc.mu.Lock()
		delete(pc.subs, f.AID)
		pc.mu.Unlock()
		c.mu.Lock()
		c.Unsubs++
		c.mu.Unlock()
		c.event("unsub")
	case "ack":
		pc.mu.Lock()
		s := pc.subs[f.AID]
		pc.mu.Unlock()
		if s == nil {
			return pc.send(map[string]any{"t": "err", "reason": "not_subscribed", "ref": f.Ref, "aid": f.AID})
		}
		items := make([]AckItem, 0, len(f.Items))
		for _, it := range f.Items {
			ai := AckItem{ID: it.ID}
			if it.Handle != "" {
				ai.Handle, _ = unb64(it.Handle)
				ai.DAck, _ = unb64(it.DAck)
			}
			items = append(items, ai)
		}
		acked, stored := c.B.Ack(f.AID, items)
		c.mu.Lock()
		c.Acks += len(items)
		c.mu.Unlock()
		pc.mu.Lock()
		for _, it := range items {
			delete(s.inflight, it.ID)
		}
		pc.mu.Unlock()
		if err := pc.send(map[string]any{"t": "acked", "aid": f.AID, "ref": f.Ref, "acked": acked, "stored": stored}); err != nil {
			return err
		}
		c.PokeWatches()
	case "defer":
		pc.mu.Lock()
		if s := pc.subs[f.AID]; s != nil {
			for _, id := range f.IDs {
				delete(s.inflight, id)
			}
		}
		pc.mu.Unlock()
		c.mu.Lock()
		c.Defers += len(f.IDs)
		c.mu.Unlock()
	case "redo":
		pc.mu.Lock()
		s := pc.subs[f.AID]
		if s != nil && f.After < s.cursor {
			s.cursor = f.After
			s.inflight = map[uint64]bool{}
		}
		pc.mu.Unlock()
		c.mu.Lock()
		c.Redos++
		c.mu.Unlock()
		return pc.pump(f.AID)
	case "notice_req":
		c.mu.Lock()
		c.NoticeReqs++
		c.mu.Unlock()
		n, ne := c.B.Notice(f.AID)
		fr := map[string]any{"t": "notice", "aid": f.AID}
		if n != nil {
			fr["notice"] = b64(n)
		} else if ne != "" {
			fr["notice_error"] = ne
		} else {
			fr["notice_error"] = "not_witness"
		}
		return pc.send(fr)
	}
	return nil
}

func (pc *pushConn) onSub(aid string, seq, ts uint64, authority, sig string, after uint64) error {
	c := pc.c
	c.mu.Lock()
	c.SubAuthorities = append(c.SubAuthorities, authority)
	c.SubAfter = append(c.SubAfter, after)
	forced := c.SubErr[aid]
	okAuth := c.Authorities[authority]
	c.mu.Unlock()
	refuseSub := func(reason string) error {
		c.mu.Lock()
		c.SubErrs++
		c.mu.Unlock()
		return pc.send(map[string]any{"t": "sub_err", "aid": aid, "reason": reason})
	}
	if forced != "" {
		return refuseSub(forced)
	}
	if !okAuth {
		return refuseSub("bad_authority")
	}
	kel, standby, ok := c.B.KEL(aid)
	if !ok {
		return refuseSub("unknown_aid")
	}
	now := uint64(time.Now().UnixMilli())
	if ts+relayauth.MaxSkewMillis < now || ts > now+relayauth.MaxSkewMillis {
		return refuseSub("unauthorized")
	}
	pre, err := relayauth.PushPreimage(aid, c.B.HubAID(), ts, pc.nonce, authority)
	if err != nil {
		return refuseSub("unauthorized")
	}
	rawSig, err := relayauth.DecodeSig(sig)
	if err != nil {
		return refuseSub("unauthorized")
	}
	if err := identity.VerifyObject(kel, aid, seq, ts, pre, rawSig); err != nil {
		return refuseSub("unauthorized")
	}
	if why := c.B.Floor(aid, ts, sig); why != "" {
		return refuseSub(why)
	}
	c.mu.Lock()
	old := c.byAID[aid]
	c.byAID[aid] = pc
	c.Subs++
	c.mu.Unlock()
	if old != nil && old != pc {
		old.mu.Lock()
		delete(old.subs, aid)
		old.mu.Unlock()
		_ = old.send(map[string]any{"t": "moved", "aid": aid})
	}
	pc.mu.Lock()
	pc.subs[aid] = &pushSub{aid: aid, cursor: after, inflight: map[uint64]bool{}}
	pc.mu.Unlock()
	rows, _ := c.B.Rows(aid, after, 1<<30)
	fr := map[string]any{"t": "sub_ok", "aid": aid, "pending": len(rows)}
	if !standby {
		if n, ne := c.B.Notice(aid); n != nil {
			fr["notice"] = b64(n)
		} else if ne != "" {
			fr["notice_error"] = ne
		}
	}
	if err := pc.send(fr); err != nil {
		return err
	}
	return pc.pump(aid)
}

// pump sends the rows of aid above its cursor that are not in flight.
func (pc *pushConn) pump(aid string) error {
	c := pc.c
	for {
		pc.mu.Lock()
		s := pc.subs[aid]
		if s == nil {
			pc.mu.Unlock()
			return nil
		}
		cursor := s.cursor
		pc.mu.Unlock()
		rows, more := c.B.Rows(aid, cursor, 100)
		if len(rows) == 0 {
			return nil
		}
		items := make([]map[string]any, 0, len(rows))
		pc.mu.Lock()
		for _, r := range rows {
			s.inflight[r.ID] = true
			s.cursor = max(s.cursor, r.ID)
			it := map[string]any{"id": r.ID, "at": r.At, "size": len(r.Env)}
			if uint64(len(r.Env)) <= c.inlineMax() {
				it["env"] = b64(r.Env)
			}
			items = append(items, it)
		}
		pc.mu.Unlock()
		if err := pc.send(map[string]any{"t": "mail", "aid": aid, "items": items, "more": more}); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

// Notify tells the channels that aid has new rows.
func (c *Channels) Notify(aid string) {
	c.mu.Lock()
	pc := c.byAID[aid]
	c.mu.Unlock()
	if pc != nil {
		_ = pc.pump(aid)
	}
}

// EndSubscription ends aid's subscription with sub_err reason (a KEL change: unauthorized; a
// removed registration: unknown_aid; 3.1.3).
func (c *Channels) EndSubscription(aid, reason string) {
	c.mu.Lock()
	pc := c.byAID[aid]
	delete(c.byAID, aid)
	c.mu.Unlock()
	if pc == nil {
		return
	}
	pc.mu.Lock()
	delete(pc.subs, aid)
	pc.mu.Unlock()
	_ = pc.send(map[string]any{"t": "sub_err", "aid": aid, "reason": reason})
}

// Shutdown sends bye (with retry_after when > 0) and closes every push connection with 4503;
// without bye it only closes with 4503.
func (c *Channels) Shutdown(bye bool, retryAfter uint64) {
	c.mu.Lock()
	conns := make([]*pushConn, 0, len(c.conns))
	for pc := range c.conns {
		conns = append(conns, pc)
	}
	c.mu.Unlock()
	for _, pc := range conns {
		if bye {
			f := map[string]any{"t": "bye", "reason": "shutdown"}
			if retryAfter > 0 {
				f["retry_after"] = retryAfter
			}
			_ = pc.send(f)
		}
		_ = pc.ws.Close(4503, "")
	}
}

// CloseAll closes every push connection with code.
func (c *Channels) CloseAll(code int) {
	c.mu.Lock()
	conns := make([]*pushConn, 0, len(c.conns))
	for pc := range c.conns {
		conns = append(conns, pc)
	}
	c.mu.Unlock()
	for _, pc := range conns {
		_ = pc.ws.Close(websocket.StatusCode(code), "")
	}
}

// Conns is the number of open push connections.
func (c *Channels) Conns() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.conns)
}

// Subscribed reports whether aid is subscribed on some connection.
func (c *Channels) Subscribed(aid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byAID[aid] != nil
}

// SendRaw sends msg as is on every push connection (bad-frame tests).
func (c *Channels) SendRaw(msg string) {
	c.mu.Lock()
	conns := make([]*pushConn, 0, len(c.conns))
	for pc := range c.conns {
		conns = append(conns, pc)
	}
	c.mu.Unlock()
	for _, pc := range conns {
		pc.wmu.Lock()
		ctx, cancel := context.WithTimeout(pc.ctx, 5*time.Second)
		_ = pc.ws.Write(ctx, websocket.MessageText, []byte(msg))
		cancel()
		pc.wmu.Unlock()
	}
}

// ---- watch ----

type watchConn struct {
	c      *Channels
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	items  []StatusItem
	viaHub string
	final  map[string]bool
	gotOK  map[string]bool
	wmu    sync.Mutex
}

// errWatchDone ends a watch's read loop after the hub closed it.
var errWatchDone = errors.New("watch done")

// WatchHandler serves GET /v4/watch.
func (c *Channels) WatchHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !upgradeChecks(w, r, "anet.watch.v4", false) {
			return
		}
		c.mu.Lock()
		rs, rr, ra := c.RefuseStatus, c.RefuseReason, c.RetryAfter
		c.mu.Unlock()
		if rs != 0 {
			refuse(w, rs, rr, ra)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"anet.watch.v4"},
			InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		ws.SetReadLimit(64 << 10)
		wc := &watchConn{c: c, ws: ws, final: map[string]bool{}, gotOK: map[string]bool{}}
		wc.ctx, wc.cancel = context.WithCancel(context.Background())
		defer wc.cancel()
		if err := wc.send(map[string]any{"t": "hello", "v": 4, "hub": c.B.HubAID()}); err != nil {
			return
		}
		for {
			typ, msg, err := ws.Read(wc.ctx)
			if err != nil || typ != websocket.MessageText {
				break
			}
			if err := wc.onFrame(msg); err != nil {
				break
			}
		}
		c.mu.Lock()
		delete(c.watches, wc)
		c.mu.Unlock()
		c.event("watch-closed")
	})
}

// SetWatchFail makes every new watch end with code right after its watch frame (4503: the first
// via_hub answer failed, 3.2); 0 turns it off.
func (c *Channels) SetWatchFail(code int) {
	c.mu.Lock()
	c.watchFail = code
	c.mu.Unlock()
}

func (wc *watchConn) send(v any) error {
	_, w := channels()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := wsframe.Validate(w, "hub", b); err != nil {
		return err
	}
	wc.wmu.Lock()
	defer wc.wmu.Unlock()
	ctx, cancel := context.WithTimeout(wc.ctx, 5*time.Second)
	defer cancel()
	return wc.ws.Write(ctx, websocket.MessageText, b)
}

func (wc *watchConn) onFrame(msg []byte) error {
	_, w := channels()
	t, err := wsframe.Validate(w, "node", msg)
	if err != nil {
		_ = wc.ws.Close(4400, "")
		return err
	}
	c := wc.c
	switch t {
	case "watch":
		var f struct {
			Items []struct {
				RID    string `json:"rid"`
				Handle string `json:"handle"`
			} `json:"items"`
			ViaHub string `json:"via_hub"`
		}
		if err := json.Unmarshal(msg, &f); err != nil {
			return err
		}
		c.mu.Lock()
		fail := c.watchFail
		c.mu.Unlock()
		if fail != 0 {
			_ = wc.ws.Close(websocket.StatusCode(fail), "")
			return errWatchDone
		}
		wc.mu.Lock()
		for _, it := range f.Items {
			rid, _ := unb64(it.RID)
			h, _ := unb64(it.Handle)
			wc.items = append(wc.items, StatusItem{RID: rid, Handle: h})
		}
		wc.viaHub = f.ViaHub
		wc.mu.Unlock()
		c.mu.Lock()
		c.watches[wc] = struct{}{}
		c.mu.Unlock()
		return wc.report(true)
	case "got":
		var f struct {
			RIDs []string `json:"rids"`
		}
		if err := json.Unmarshal(msg, &f); err != nil {
			return err
		}
		var rids [][]byte
		wc.mu.Lock()
		for _, r := range f.RIDs {
			b, _ := unb64(r)
			rids = append(rids, b)
			wc.gotOK[r] = true
		}
		wc.mu.Unlock()
		c.mu.Lock()
		c.Gots += len(rids)
		c.mu.Unlock()
		c.B.Got(rids)
		return wc.maybeDone()
	}
	return nil
}

// report sends the status of every item (all) or of those that became final.
func (wc *watchConn) report(all bool) error {
	wc.mu.Lock()
	items := append([]StatusItem(nil), wc.items...)
	via := wc.viaHub
	wc.mu.Unlock()
	ans := wc.c.B.Status(items, via)
	var out []map[string]any
	wc.mu.Lock()
	for _, it := range ans {
		key := b64(it.RID)
		final := it.State == "done" || it.State == "unknown"
		if !all && (!final || wc.final[key]) {
			continue
		}
		if final {
			wc.final[key] = true
		}
		m := map[string]any{"rid": key, "state": it.State}
		if it.State == "done" {
			m["dack"] = b64(it.DAck)
		}
		out = append(out, m)
	}
	wc.mu.Unlock()
	if len(out) == 0 {
		return nil
	}
	if err := wc.send(map[string]any{"t": "status", "items": out}); err != nil {
		return err
	}
	return wc.maybeDone()
}

// maybeDone closes 4000 once every item is final and every done item confirmed by got.
func (wc *watchConn) maybeDone() error {
	wc.mu.Lock()
	done := len(wc.items) > 0
	for _, it := range wc.c.B.Status(append([]StatusItem(nil), wc.items...), wc.viaHub) {
		key := b64(it.RID)
		switch it.State {
		case "done":
			if !wc.gotOK[key] {
				done = false
			}
		case "unknown":
		default:
			done = false
		}
	}
	wc.mu.Unlock()
	if done {
		_ = wc.ws.Close(4000, "")
		return errWatchDone
	}
	return nil
}

// PokeWatches re-reads the state of every watched item and reports the changes.
func (c *Channels) PokeWatches() {
	c.mu.Lock()
	ws := make([]*watchConn, 0, len(c.watches))
	for w := range c.watches {
		ws = append(ws, w)
	}
	c.mu.Unlock()
	for _, w := range ws {
		_ = w.report(false)
	}
}

// Watches is the number of open watches.
func (c *Channels) Watches() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.watches)
}

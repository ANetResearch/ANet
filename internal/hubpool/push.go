package hubpool

// push.go: the push connection to one hub (3.1). One connection carries every identity the hub
// holds a mailbox for (up to 64 subscriptions; further identities use long poll). The node
// pins the hub's AID before it dials and signs nothing on a connection whose hello names another
// hub (SR-1); every sub is signed with relayauth action push over nonce || 0x00 || authority, the
// authority being the one dialled.

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// maxSubsPerConn is the hub's limit of subscriptions per connection (3.1.6).
const maxSubsPerConn = 64

// ackBatch is the number of pending acks of one identity that is sent at once (3.1.5).
const ackBatch = 100

// clockSkew is MaxSkewMillis (3.1.3): beyond it a sub is unauthorized for its ts alone.
const clockSkew = relayauth.MaxSkewMillis * time.Millisecond

// connSub states.
const (
	csNew     = iota // not sent yet
	csSent           // sub sent, no answer yet
	csOK             // sub_ok received
	csFailed         // refused; retried at retryAt
	csMoved          // another connection took the AID
	csOver           // beyond 64 subscriptions: served by long poll
	csRemoved        // the identity left the hub
)

// connSub is one identity's subscription on one connection.
type connSub struct {
	s             *subscription
	aid           string
	state         int
	wasOK         bool // a sub_ok was received on this connection
	resubUsed     bool
	attempts      int
	retryAt       time.Time
	subAt         uint64 // local time of the sub, unix ms
	backlog       bool
	backlogDone   bool // the backlog's last mail frame (more false) arrived
	backlogLast   uint64
	lastNoticeReq time.Time
	lastRedo      time.Time
	work          chan mailItem
	large         chan struct{} // bounds the concurrent large-envelope fetches
	// The hub's window as this node counts it (3.1.6): undecided items and their inline bytes;
	// a hub that sends beyond it is closed (review M-5).
	winItems int
	winBytes uint64
	winSize  map[uint64]uint64
	lpCancel context.CancelFunc
}

// decision is the pipeline's answer on one row, handed back to the connection's loop.
type decision struct {
	cs   *connSub
	id   uint64
	ack  bool
	item ackItem
	kid  []byte
}

// pendingAck is an ack frame waiting for its acked answer.
type pendingAck struct {
	cs  *connSub
	ids []uint64
}

// pushConn is one push connection.
type pushConn struct {
	h         *hub
	ws        *websocket.Conn
	url       string
	authority string
	hubAID    string
	ctx       context.Context
	cancel    context.CancelFunc
	nonce     []byte
	hello     helloFrame
	frames    chan []byte
	readErr   chan error
	decisions chan decision
	subs      map[string]*connSub // by identity name
	byAID     map[string]*connSub
	refs      map[uint64]pendingAck
	nextRef   uint64
	ackq      map[*connSub][]ackItem
	deferq    map[*connSub][]uint64
	flushAt   time.Time
	lastRecv  atomic.Int64
	pinging   atomic.Bool
	bye       bool
	byeRetry  time.Duration
	skewLog   bool
	closeCode websocket.StatusCode
}

func (c *pushConn) touch() { c.lastRecv.Store(c.h.p.now().UnixMilli()) }

// runPush dials the hub's current push URL and serves the connection until it ends.
func (h *hub) runPush(ctx context.Context) pushResult {
	url := h.currentURL()
	hubAID := h.pinned()
	if url == "" || hubAID == "" {
		return pushResult{err: errors.New("hubpool: no push URL or no pinned AID")}
	}
	authority, err := authorityOf(url)
	if err != nil {
		h.p.cnt.inc(cntPushUpgradeFailed)
		return pushResult{err: err}
	}
	cctx, cancel := context.WithCancel(ctx)
	c := &pushConn{h: h, url: url, authority: authority, hubAID: hubAID, ctx: cctx, cancel: cancel,
		frames: make(chan []byte, 16), readErr: make(chan error, 1), decisions: make(chan decision, 256),
		subs: map[string]*connSub{}, byAID: map[string]*connSub{}, refs: map[uint64]pendingAck{},
		ackq: map[*connSub][]ackItem{}, deferq: map[*connSub][]uint64{}}
	defer cancel()
	res := c.dial()
	if !res.established {
		return res
	}
	start := h.p.now()
	res = c.serve()
	res.established = true
	res.connected = h.p.now().Sub(start)
	return res
}

// dial makes the upgrade and reads the hello.
func (c *pushConn) dial() pushResult {
	h := c.h
	hdr := http.Header{}
	hdr.Set(hubapi.WireVersionHeader, strconv.Itoa(WireVersion))
	hdr.Set("User-Agent", h.p.httpc.userAgent)
	cl, _, err := h.p.httpc.sideFor(http.MethodGet, PushPath, "", c.hubAID, true)
	if err != nil {
		return pushResult{err: err}
	}
	dctx, dcancel := context.WithTimeout(c.ctx, h.p.timing.Dial)
	defer dcancel()
	ws, resp, err := websocket.Dial(dctx, c.url, &websocket.DialOptions{
		HTTPClient: cl, HTTPHeader: hdr, Subprotocols: []string{PushSubprotocol},
		CompressionMode: websocket.CompressionDisabled,
		OnPingReceived:  func(context.Context, []byte) bool { c.touch(); return true },
		OnPongReceived:  func(context.Context, []byte) { c.touch() },
	})
	if err != nil {
		h.p.cnt.inc(cntPushUpgradeFailed)
		res := pushResult{err: err}
		if resp != nil {
			res.status = resp.StatusCode
			res.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			if resp.Body != nil {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
				res.reason, _ = hubapi.ParseErrorBody(b)
			}
			if res.status == http.StatusBadRequest && res.reason == "bad_request" {
				h.p.cnt.inc(cntPushNoUpgrade)
			}
		}
		return res
	}
	if ws.Subprotocol() != PushSubprotocol {
		_ = ws.Close(closeNormal, "")
		h.p.cnt.inc(cntPushUpgradeFailed)
		return pushResult{err: errors.New("hubpool: the hub did not take the push subprotocol")}
	}
	ws.SetReadLimit(pushReadLimit)
	c.ws = ws
	c.touch()
	safego.Go(h.p.ctx, "hubpool.push.read", c.readLoop)
	// The first frame is the hello.
	var msg []byte
	select {
	case msg = <-c.frames:
	case err := <-c.readErr:
		h.p.cnt.inc(cntPushUpgradeFailed)
		return pushResult{err: err}
	case <-dctx.Done():
		c.close(closeNormal)
		h.p.cnt.inc(cntPushUpgradeFailed)
		return pushResult{err: errors.New("hubpool: no hello from the hub")}
	}
	if res, ok := c.onHello(msg); !ok {
		return res
	}
	h.p.cnt.inc(cntPushConnected)
	s, ch := h.hl.pushUpNow(h.p.now())
	h.noteHealth(s, ch)
	h.setTransport(transportPush)
	return pushResult{established: true}
}

// onHello checks the hello: strictly decoded, from the hub the node pinned (SR-1). A hello naming
// another hub closes the connection with 4400 and nothing is signed.
func (c *pushConn) onHello(msg []byte) (pushResult, bool) {
	pushCh, _ := channels()
	t, _, err := decodeHubFrame(pushCh, msg)
	if err != nil || t != "hello" {
		c.h.p.cnt.inc(cntPushBadFrame)
		c.close(closeBadFrame)
		return pushResult{err: errBadFrame}, false
	}
	var hf helloFrame
	if err := decodeInto(msg, &hf); err != nil {
		c.close(closeBadFrame)
		return pushResult{err: err}, false
	}
	if hf.Hub != c.hubAID {
		c.h.p.cnt.inc(cntHelloMismatch)
		c.h.p.logf("hubpool: %s answered as another hub than the one this node pinned; nothing was signed", hostOf(c.url))
		c.close(closeBadFrame)
		return pushResult{mismatch: true, err: errors.New("hubpool: hello from another hub")}, false
	}
	nonce, err := base64.RawURLEncoding.Strict().DecodeString(hf.Nonce)
	if err != nil || len(nonce) != relayauth.PushNonceLen || hf.V != 4 {
		c.h.p.cnt.inc(cntPushBadFrame)
		c.close(closeBadFrame)
		return pushResult{err: errBadFrame}, false
	}
	c.hello, c.nonce = hf, nonce
	if rs := c.h.p.rosterState(); rs != nil && hf.RosterSeq > rs.heldSeq() {
		rs.kick("hello roster_seq")
	}
	return pushResult{}, true
}

// readLoop hands each text message to the connection's loop.
func (c *pushConn) readLoop() {
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			c.readErr <- err
			return
		}
		c.touch()
		if typ != websocket.MessageText {
			c.readErr <- errBadFrame
			return
		}
		select {
		case c.frames <- data:
		case <-c.ctx.Done():
			return
		}
	}
}

// close closes the connection with code (once).
func (c *pushConn) close(code websocket.StatusCode) {
	if c.closeCode == 0 {
		c.closeCode = code
	}
	if c.ws != nil {
		_ = c.ws.Close(code, "")
	}
	c.cancel()
}

// send writes one frame.
func (c *pushConn) send(v any) error {
	pushCh, _ := channels()
	b, err := encodeNodeFrame(pushCh, v)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageText, b)
}

// serve is the connection's loop: frames from the hub, decisions from the pipelines, the timers.
func (c *pushConn) serve() pushResult {
	h := c.h
	defer c.finish()
	c.h.mu.Lock()
	c.h.conn = c
	c.h.mu.Unlock()
	c.reconcile()
	house := min(5*time.Second, h.p.timing.PingIdle/4, h.p.timing.RedoEvery/4, h.p.timing.DrainEvery/2)
	house = max(house, 5*time.Millisecond)
	timer := time.NewTimer(house)
	defer timer.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return pushResult{bye: c.bye, retryAfter: c.byeRetry}
		case err := <-c.readErr:
			// The frames read before the end are handled first: a bye just before the close
			// carries the retry_after the reconnect must respect.
			for {
				select {
				case msg := <-c.frames:
					if ferr := c.onFrame(msg); ferr != nil {
						return c.ended(ferr)
					}
					continue
				default:
				}
				break
			}
			return c.ended(err)
		case msg := <-c.frames:
			if err := c.onFrame(msg); err != nil {
				return c.ended(err)
			}
		case d := <-c.decisions:
			c.onDecision(d)
		case <-h.wake:
			c.reconcile()
		case <-timer.C:
			if err := c.housekeeping(); err != nil {
				return c.ended(err)
			}
		}
		now := h.p.now()
		if !c.flushAt.IsZero() && !now.Before(c.flushAt) {
			if err := c.flush(); err != nil {
				return c.ended(err)
			}
		}
		next := house
		if !c.flushAt.IsZero() {
			next = min(next, max(c.flushAt.Sub(now), 0))
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(max(next, time.Millisecond))
	}
}

// ended reads why the connection ended: a 4503 asks for back-off as a bye without retry_after
// does (3.1.7).
func (c *pushConn) ended(err error) pushResult {
	res := pushResult{bye: c.bye, retryAfter: c.byeRetry, err: err}
	if code := websocket.CloseStatus(err); code == closeOverloaded && !c.bye {
		c.h.p.cnt.inc(cntPushBye)
		res.bye = true
	}
	return res
}

// finish forgets what was in flight on this connection and stops its long-poll helpers.
func (c *pushConn) finish() {
	c.close(closeNormal)
	c.h.mu.Lock()
	if c.h.conn == c {
		c.h.conn = nil
	}
	c.h.mu.Unlock()
	for _, cs := range c.subs {
		cs.s.connLost()
		if cs.lpCancel != nil {
			cs.lpCancel()
		}
	}
}

// reconcile subscribes the hub's identities that this connection does not carry yet and
// unsubscribes the ones that left.
func (c *pushConn) reconcile() {
	subs := c.h.subsSnapshot()
	seen := map[string]bool{}
	for _, s := range subs {
		seen[s.m.name] = true
		cs := c.subs[s.m.name]
		if cs != nil && cs.s == s {
			continue
		}
		if cs != nil {
			c.drop(cs, true)
		}
		cs = &connSub{s: s, aid: s.m.aid, work: make(chan mailItem, pushWindowItems), large: make(chan struct{}, 2),
			winSize: map[uint64]uint64{}}
		c.subs[s.m.name] = cs
		c.byAID[cs.aid] = cs
		if c.active() >= maxSubsPerConn {
			cs.state = csOver
			c.startLongPoll(cs)
			continue
		}
		safego.Go(s.m.ctx, "hubpool.push.pipeline", func() { c.pipeline(cs) })
		c.sendSub(cs)
	}
	for name, cs := range c.subs {
		if !seen[name] {
			c.drop(cs, true)
		}
	}
}

// active counts the subscriptions this connection uses a slot for.
func (c *pushConn) active() int {
	n := 0
	for _, cs := range c.subs {
		if cs.state != csOver && cs.state != csRemoved && cs.state != csMoved {
			n++
		}
	}
	return n
}

// drop removes an identity from the connection.
func (c *pushConn) drop(cs *connSub, unsub bool) {
	if unsub && (cs.state == csOK || cs.state == csSent) {
		_ = c.send(aidFrame{T: "unsub", AID: cs.aid})
	}
	cs.state = csRemoved
	if cs.lpCancel != nil {
		cs.lpCancel()
	}
	cs.s.connLost()
	delete(c.subs, cs.s.m.name)
	if c.byAID[cs.aid] == cs {
		delete(c.byAID, cs.aid)
	}
	delete(c.ackq, cs)
	delete(c.deferq, cs)
}

// sendSub signs and sends a sub for cs (3.1.3): action push, the pinned hub AID, GET /v4/push,
// body nonce || 0x00 || authority. The identity's per-hub RC1 clock gives a ts above every ts
// used at this hub; the pool checks that it does.
func (c *pushConn) sendSub(cs *connSub) {
	now := c.h.p.now()
	body, err := pushBody(c.nonce, c.authority)
	if err != nil {
		c.subFailed(cs, "", 0)
		return
	}
	if cs.s.m.ctx.Err() != nil {
		// The identity is closing (Detach is under way): nothing more is signed for it.
		cs.state, cs.retryAt = csFailed, now.Add(time.Hour)
		return
	}
	cs.s.load(c.hubAID)
	sig, err := cs.s.m.id.Sign(nodesvc.SignRequest{Action: relayauth.ActionPush, HubAID: c.hubAID,
		Method: http.MethodGet, PathAndQuery: PushPath, Body: body, HubURL: c.h.key, RosterPinned: c.h.inRoster()})
	if err != nil || sig.AID != cs.aid || !c.h.p.noteTS(cs.aid, c.hubAID, sig.TS) {
		c.subFailed(cs, "", 0)
		return
	}
	f := subFrame{T: "sub", AID: cs.aid, Seq: sig.Seq, TS: sig.TS, Authority: c.authority, Sig: sig.Sig, After: cs.s.after()}
	if err := c.send(f); err != nil {
		c.subFailed(cs, "", 0)
		return
	}
	cs.state, cs.subAt = csSent, uint64(now.UnixMilli())
}

// subFailed schedules the next sub of cs with the reconnect backoff (3.1.7).
func (c *pushConn) subFailed(cs *connSub, reason string, retryAfter time.Duration) {
	steps := c.h.p.timing.BackoffSteps
	d := jitter(steps[min(cs.attempts, len(steps)-1)], 0.25)
	cs.attempts++
	if retryAfter > d {
		d = retryAfter
	}
	cs.state, cs.retryAt = csFailed, c.h.p.now().Add(d)
}

// onFrame handles one frame from the hub.
func (c *pushConn) onFrame(msg []byte) error {
	pushCh, _ := channels()
	t, _, err := decodeHubFrame(pushCh, msg)
	if err != nil {
		c.h.p.cnt.inc(cntPushBadFrame)
		c.close(closeBadFrame)
		return err
	}
	switch t {
	case "sub_ok":
		var f subOKFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		c.onSubOK(f)
	case "sub_err":
		var f subErrFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		c.onSubErr(f)
	case "mail":
		var f mailFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		return c.onMail(f)
	case "acked":
		var f ackedFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		if pa, ok := c.refs[f.Ref]; ok {
			delete(c.refs, f.Ref)
			pa.cs.s.confirmed(pa.ids)
		}
	case "notice":
		var f noticeFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		if cs := c.byAID[f.AID]; cs != nil {
			c.notice(cs, f.Notice, f.NoticeError)
		}
	case "moved":
		var f aidFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		if cs := c.byAID[f.AID]; cs != nil && cs.state != csRemoved {
			c.h.p.cnt.inc(cntPushMoved)
			c.h.p.logf("hubpool: %s: another connection subscribed one of this node's identities; this connection no longer carries it", hostOf(c.url))
			cs.state = csMoved
			cs.s.connLost()
		}
	case "bye":
		var f byeFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		c.h.p.cnt.inc(cntPushBye)
		c.bye = true
		if f.RetryAfter != nil {
			c.byeRetry = min(time.Duration(*f.RetryAfter)*time.Second, time.Hour)
		}
	case "err":
		var f errFrame
		if err := decodeInto(msg, &f); err != nil {
			return c.badFrame(err)
		}
		return c.onErr(f)
	default:
		// hello again, or a frame of the other direction: a protocol error.
		return c.badFrame(errBadFrame)
	}
	return nil
}

func (c *pushConn) badFrame(err error) error {
	c.h.p.cnt.inc(cntPushBadFrame)
	c.close(closeBadFrame)
	return err
}

func (c *pushConn) onSubOK(f subOKFrame) {
	cs := c.byAID[f.AID]
	if cs == nil || cs.state != csSent {
		return
	}
	cs.state, cs.wasOK, cs.resubUsed, cs.attempts = csOK, true, false, 0
	if cs.lpCancel != nil {
		// Push carries the identity again: the interim long poll ends.
		cs.lpCancel()
		cs.lpCancel = nil
	}
	c.notice(cs, f.Notice, f.NoticeError)
	if f.Pending == 0 {
		cs.backlog = false
		cs.s.drained(cs.subAt)
	} else {
		cs.backlog, cs.backlogDone, cs.backlogLast = true, false, 0
	}
}

// onSubErr: a sub refused, or a subscription ended (3.1.3). For an identity that was subscribed,
// one new sub goes at once, signed with the current key; a second refusal is reported and retried
// with the reconnect backoff. ts_stale and replayed are signed again at once too, with a ts above
// every one used (the identity's clock).
func (c *pushConn) onSubErr(f subErrFrame) {
	cs := c.byAID[f.AID]
	if cs == nil || cs.state == csRemoved || cs.state == csOver {
		return
	}
	c.h.p.cnt.inc(cntPushSubErr)
	wasOK := cs.state == csOK
	if wasOK {
		cs.s.connLost()
	}
	if f.Reason == "sub_limit" {
		cs.state = csOver
		c.startLongPoll(cs)
		return
	}
	if !cs.resubUsed && (wasOK || f.Reason == "ts_stale" || f.Reason == "replayed") {
		cs.resubUsed = true
		c.h.p.cnt.inc(cntPushResub)
		c.sendSub(cs)
		return
	}
	var retry time.Duration
	if f.RetryAfter != nil {
		retry = min(time.Duration(*f.RetryAfter)*time.Second, time.Hour)
	}
	if f.Reason == "unauthorized" {
		skew := c.h.p.now().Sub(time.UnixMilli(int64(c.hello.TS)))
		if skew > clockSkew || -skew > clockSkew {
			// A clock error, not a key error: reported, and not retried faster (3.1.3).
			c.h.p.cnt.inc(cntClockSkew)
			if !c.skewLog {
				c.skewLog = true
				c.h.p.logf("hubpool: %s refused a subscription while this computer's clock differs from the hub's by %s; correct the clock", hostOf(c.url), skew.Round(time.Second))
			}
		}
	}
	if cs.resubUsed {
		c.h.p.logf("hubpool: %s refused a subscription again (%s); retrying with back-off", hostOf(c.url), f.Reason)
	}
	c.subFailed(cs, f.Reason, retry)
	if f.Reason == "unknown_aid" {
		if cs.s.role == roleStandby {
			cs.s.m.standbyUnregistered(c.h.key)
		}
		return
	}
	if cs.lpCancel == nil {
		// While the hub refuses the subscription (bad_authority from a hub without its public
		// URL, a clock error, a key error being repaired), the identity's mail is fetched by
		// long poll (3.1.8), so that a refused push never stops delivery; the sub is retried with
		// back-off and the long poll ends at its sub_ok.
		c.h.p.cnt.inc(cntPushSubFallback)
		c.h.p.logf("hubpool: %s: %s refused the push subscription (%s); mail is fetched by long poll meanwhile", cs.s.m.name, hostOf(c.url), f.Reason)
		c.startLongPoll(cs)
	}
}

// onMail queues the items for the identity's pipeline (in id order).
func (c *pushConn) onMail(f mailFrame) error {
	cs := c.byAID[f.AID]
	if cs == nil || cs.state != csOK {
		return nil
	}
	var last uint64
	for _, it := range f.Items {
		c.h.p.cnt.inc(cntPushMail)
		last = max(last, it.ID)
		inline := uint64(base64.RawURLEncoding.DecodedLen(len(it.Env)))
		if it.Env != "" && inline > c.hello.InlineMax {
			// An inline envelope above the hub's own inline_max (3.1.5).
			c.h.p.cnt.inc(cntPushBadFrame)
			c.close(closeBadFrame)
			return errBadFrame
		}
		if !cs.s.offer(it.ID) {
			continue
		}
		if cs.winItems+1 > pushWindowItems || cs.winBytes+inline > pushWindowBytes {
			// More than the hub's window: the hub broke flow control (3.1.6).
			c.h.p.cnt.inc(cntPushWindow)
			c.close(closeBadFrame)
			return errors.New("hubpool: the hub sent more mail than its window")
		}
		cs.winItems++
		cs.winBytes += inline
		cs.winSize[it.ID] = inline
		select {
		case cs.work <- it:
		default:
			c.close(closeBadFrame)
			return errors.New("hubpool: the hub sent more mail than its window")
		}
	}
	if cs.backlog && !f.More {
		cs.backlogDone, cs.backlogLast = true, last
	}
	return nil
}

// onErr handles an err frame. A refused ack closes the connection: its rows are offered again on
// the next one and the pipeline answers them as before.
func (c *pushConn) onErr(f errFrame) error {
	if f.Ref != nil {
		if _, ok := c.refs[*f.Ref]; ok {
			c.h.p.logf("hubpool: %s refused an acknowledgement (%s); reconnecting", hostOf(c.url), f.Reason)
			c.close(closeNormal)
			return errors.New("hubpool: ack refused")
		}
	}
	if f.Reason == "not_subscribed" && f.AID != "" {
		if cs := c.byAID[f.AID]; cs != nil && cs.state == csOK {
			cs.s.connLost()
			c.subFailed(cs, f.Reason, 0)
		}
	}
	return nil
}

// notice hands a home hub's notice to the identity; a standby's is not its witness's word.
func (c *pushConn) notice(cs *connSub, notice, noticeErr string) {
	if cs.s.role != roleHome || (notice == "" && noticeErr == "") {
		return
	}
	var b []byte
	if notice != "" {
		var err error
		if b, err = base64.RawURLEncoding.Strict().DecodeString(notice); err != nil {
			return
		}
		cs.s.m.noteNotice(c.h.p.now())
	}
	cs.s.m.id.Notice(c.hubAID, b, noticeErr)
	if b != nil {
		cs.s.m.noticeHanded()
	}
}

// onDecision queues the ack or defer of one row.
func (c *pushConn) onDecision(d decision) {
	if sz, ok := d.cs.winSize[d.id]; ok {
		delete(d.cs.winSize, d.id)
		d.cs.winItems--
		d.cs.winBytes -= sz
	}
	if c.subs[d.cs.s.m.name] != d.cs || d.cs.state != csOK {
		return // the subscription ended meanwhile; the row is offered again
	}
	if d.ack {
		d.cs.s.decided(d.id, false)
		c.ackq[d.cs] = append(c.ackq[d.cs], d.item)
		if len(c.ackq[d.cs]) >= ackBatch {
			c.flushAt = c.h.p.now()
		}
	} else {
		d.cs.s.decided(d.id, true)
		d.cs.s.m.id.Held(c.hubAID, d.id, d.kid)
		c.deferq[d.cs] = append(c.deferq[d.cs], d.id)
	}
	if c.flushAt.IsZero() {
		c.flushAt = c.h.p.now().Add(c.h.p.timing.AckDelay)
	}
}

// flush sends the pending acks and defers.
func (c *pushConn) flush() error {
	c.flushAt = time.Time{}
	for cs, items := range c.ackq {
		for len(items) > 0 {
			n := min(len(items), hubapi.RelayAckMaxItems)
			batch := items[:n]
			items = items[n:]
			c.nextRef++
			ids := make([]uint64, len(batch))
			for i, it := range batch {
				ids[i] = it.ID
			}
			c.refs[c.nextRef] = pendingAck{cs: cs, ids: ids}
			if err := c.send(ackFrame{T: "ack", Ref: c.nextRef, AID: cs.aid, Items: batch}); err != nil {
				return err
			}
		}
		delete(c.ackq, cs)
	}
	for cs, ids := range c.deferq {
		for len(ids) > 0 {
			n := min(len(ids), 1000)
			if err := c.send(deferFrame{T: "defer", AID: cs.aid, IDs: ids[:n]}); err != nil {
				return err
			}
			ids = ids[n:]
		}
		delete(c.deferq, cs)
	}
	return nil
}

// housekeeping: silence and pings (3.1.7), sub retries, notice requests (3.1.5), redo of
// deferred rows, drained rounds.
func (c *pushConn) housekeeping() error {
	p := c.h.p
	now := p.now()
	silent := now.Sub(time.UnixMilli(c.lastRecv.Load()))
	if silent >= p.timing.Silence {
		c.close(closeSilence)
		return errors.New("hubpool: the hub was silent")
	}
	if silent >= p.timing.PingIdle && c.pinging.CompareAndSwap(false, true) {
		safego.Go(p.ctx, "hubpool.push.ping", func() {
			defer c.pinging.Store(false)
			pctx, cancel := context.WithTimeout(c.ctx, p.timing.Silence)
			defer cancel()
			if c.ws.Ping(pctx) == nil {
				c.touch()
			}
		})
	}
	for _, cs := range c.subs {
		switch cs.state {
		case csFailed:
			if !now.Before(cs.retryAt) {
				c.sendSub(cs)
			}
		case csOK:
			if cs.s.role == roleHome && cs.s.m.noticeAge(now) >= p.timing.NoticeAge && now.Sub(cs.lastNoticeReq) >= time.Minute {
				cs.lastNoticeReq = now
				if err := c.send(aidFrame{T: "notice_req", AID: cs.aid}); err != nil {
					return err
				}
			}
			if cs.s.lowestDeferred() > 0 && now.Sub(cs.lastRedo) >= p.timing.RedoEvery {
				cs.lastRedo = now
				// The previous round has had RedoEvery for its answer (review R-2).
				cs.s.forgetGone()
				if low := cs.s.lowestDeferred(); low > 0 {
					cs.s.startRedo()
					if err := c.send(redoFrame{T: "redo", AID: cs.aid, After: low - 1}); err != nil {
						return err
					}
				}
			}
			if cs.backlog {
				if cs.backlogDone && cs.s.decidedUpTo(cs.backlogLast) {
					cs.backlog = false
					cs.s.drained(cs.subAt)
				}
			} else if cs.s.drainDue(now, p.timing.DrainEvery) {
				// While subscribed, the in-flight set empty and nothing deferred: drained as of
				// a moment safely before now (rows are pushed within 50 ms of their commit).
				cs.s.drained(uint64(max(now.UnixMilli()-5000, 0)))
			}
		}
	}
	return nil
}

// pipeline runs the identity's receive pipeline on the rows of one subscription, in order, under
// the identity's context. A large row is fetched by poll on a worker of its own (the poison
// rule of 3.1.5).
func (c *pushConn) pipeline(cs *connSub) {
	m := cs.s.m
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-m.ctx.Done():
			return
		case it := <-cs.work:
			if it.Env == "" {
				select {
				case cs.large <- struct{}{}:
				case <-c.ctx.Done():
					return
				}
				safego.Go(m.ctx, "hubpool.push.large", func() {
					defer func() { <-cs.large }()
					c.decide(cs, c.h.fetchLarge(c.ctx, cs.s, it))
				})
				continue
			}
			env, err := base64.RawURLEncoding.Strict().DecodeString(it.Env)
			if err != nil {
				// Not strict base64url: dropped, as the poll path drops it.
				c.decide(cs, decision{id: it.ID, ack: true, item: ackItem{ID: it.ID}})
				continue
			}
			c.decide(cs, c.h.runMail(cs.s, nodesvc.MailItem{ID: it.ID, AcceptedAt: it.At, Size: it.Size, Env: env}))
		}
	}
}

// decide hands a decision to the connection's loop.
func (c *pushConn) decide(cs *connSub, d decision) {
	d.cs = cs
	select {
	case c.decisions <- d:
	case <-c.ctx.Done():
	}
}

// forgetGone ends a redo round of s and releases the deferred rows it found gone (review R-2).
func (s *subscription) forgetGone() {
	gone := s.endRedo()
	if len(gone) == 0 {
		return
	}
	s.h.p.cnt.add(cntDeferredGone, uint64(len(gone)))
	hubAID := s.h.pinned()
	for _, id := range gone {
		s.m.id.Released(hubAID, id)
	}
}

// startLongPoll serves an identity beyond the connection's subscriptions by long poll.
// It starts none when one already runs for the subscription (a fallback after a refused sub, then
// sub_limit): one loop per identity and hub (review R-1).
func (c *pushConn) startLongPoll(cs *connSub) {
	if cs.lpCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	cs.lpCancel = cancel
	safego.Go(cs.s.m.ctx, "hubpool.longpoll", func() { c.h.longPollLoop(ctx, cs.s) })
}

package hubpool

// longpoll.go: the long-poll fallback (3.1.8) and the pieces the push channel shares with it: the
// receive pipeline call and the fetch of a large envelope by poll (3.1.5).

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/relayauth"
	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// pollLimit is how many rows one poll asks for.
const pollLimit = 100

// noteTS records a ts an identity signed with at a hub and reports whether it is above every ts
// the pool saw it use there (3.1.3: the next sub is signed with a ts above every ts used at the
// hub). The identity's per-hub RC1 clock guarantees it; this is the pool's check.
func (p *Pool) noteTS(aid, hubAID string, ts uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastTS == nil {
		p.lastTS = map[[2]string]uint64{}
	}
	k := [2]string{aid, hubAID}
	if ts <= p.lastTS[k] {
		return false
	}
	p.lastTS[k] = ts
	return true
}

// runMail runs the identity's pipeline on one row and turns its answer into a decision: ack
// (with handle and dack when the pipeline gave them) or defer. A pipeline error is a temporary
// refusal (defer). An envelope under a capability whose revocation a standby has not confirmed
// is refused at step 0 (3.3.4, SR-11): acknowledged without a token, counted.
func (h *hub) runMail(s *subscription, item nodesvc.MailItem) decision {
	item.Hub = h.pinned()
	kid := outerKID(item.Env)
	if s.role == roleStandby && s.m.revocationPending(item.Hub, envCapID(item.Env)) {
		h.p.cnt.inc(cntRevokedPending)
		return decision{id: item.ID, ack: true, item: ackItem{ID: item.ID}}
	}
	dec, err := s.m.id.Mail(s.m.ctx, item)
	if err != nil || dec.Verdict != nodesvc.MailAck {
		return decision{id: item.ID, kid: kid}
	}
	it := ackItem{ID: item.ID}
	if len(dec.Handle) == hubapi.HandleLen && len(dec.DAck) == hubapi.DAckLen {
		it.Handle, it.DAck = hubapi.B64(dec.Handle), hubapi.B64(dec.DAck)
	}
	return decision{id: item.ID, ack: true, item: it}
}

// envCapID reads an envelope's capability id; tests replace it.
var envCapID = outerCapID

// outerKID is the kid of the epoch key an envelope is sealed to, or nil.
func outerKID(env []byte) []byte {
	o, err := seal.ParseOuter(env)
	if err != nil {
		return nil
	}
	return o.KID
}

// outerCapID is the capability id of an envelope's access (nil for a first contact or an envelope
// that does not parse).
func outerCapID(env []byte) []byte {
	o, err := seal.ParseOuter(env)
	if err != nil || o.Access == nil || o.Access.Kind != seal.AccessKindCap || o.Access.Cap == nil {
		return nil
	}
	body, err := seal.UnmarshalCapBody(o.Access.Cap.Body)
	if err != nil {
		return nil
	}
	return body.CapID
}

// fetchLarge fetches a row announced without its envelope by the signed poll
// {"after_id": id-1, "limit": 1} and runs the pipeline on it. When the poll does not return the
// announced row, the row is deferred, not acknowledged (review L-8): an acknowledgement would let
// the hub delete a row this node never saw; a row that is really gone (SR-23) is not offered
// again. A failed fetch defers the row as well.
func (h *hub) fetchLarge(ctx context.Context, s *subscription, it mailItem) decision {
	h.p.cnt.inc(cntPushLarge)
	cctx, cancel := context.WithTimeout(ctx, h.p.timing.LargeFetch)
	defer cancel()
	var resp hubapi.RelayPollResponse
	_, err := h.p.httpc.signed(cctx, s.m.id, h.url, h.pinned(), relayauth.ActionPoll, http.MethodPost, hubapi.RelayPollPath,
		hubapi.RelayPollRequest{Limit: 1, AfterID: int64(it.ID) - 1}, &resp)
	h.https(exchangeOK(err))
	if err != nil {
		return decision{id: it.ID}
	}
	if s.role == roleHome {
		h.passNotice(s, resp.KeyStateNotice, resp.KeyStateNoticeError)
	}
	if len(resp.Messages) == 0 || resp.Messages[0].ID != int64(it.ID) {
		h.p.cnt.inc(cntPushLargeGone)
		return decision{id: it.ID}
	}
	m := resp.Messages[0]
	env, err := hubapi.DecodeB64(m.Envelope, -1)
	if err != nil {
		return decision{id: it.ID, ack: true, item: ackItem{ID: it.ID}}
	}
	return h.runMail(s, nodesvc.MailItem{ID: it.ID, AcceptedAt: m.AcceptedAt, Size: uint64(len(env)), Env: env})
}

// passNotice hands the home hub's notice of a poll answer to the identity.
func (h *hub) passNotice(s *subscription, notice, noticeErr string) {
	if notice == "" && noticeErr == "" {
		return
	}
	var b []byte
	if notice != "" {
		var err error
		if b, err = hubapi.DecodeB64(notice, -1); err != nil {
			return
		}
		s.m.noteNotice(h.p.now())
	}
	s.m.id.Notice(h.pinned(), b, noticeErr)
	if b != nil {
		s.m.noticeHanded()
	}
}

// runLongPoll serves every identity of the hub by long poll until until (the next WebSocket
// round), a membership change or the end of ctx.
func (h *hub) runLongPoll(ctx context.Context, until time.Time) {
	h.setTransport(transportLongPoll)
	lctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	var wg sync.WaitGroup
	for _, s := range h.subsSnapshot() {
		wg.Add(1)
		safego.Go(s.m.ctx, "hubpool.longpoll", func() {
			defer wg.Done()
			h.longPollLoop(lctx, s)
		})
	}
	select {
	case <-lctx.Done():
	case <-h.wake:
	}
	cancel()
	wg.Wait()
}

// longPollLoop holds one long poll for one identity at the hub at a time (3.1.8): wait_ms 25000,
// the rows decided by the pipeline and acknowledged by POST /relay/ack, deferred rows read again
// every RedoEvery.
func (h *hub) longPollLoop(ctx context.Context, s *subscription) {
	h.p.cnt.inc(cntLongPoll)
	bo := backoff{steps: h.p.timing.BackoffSteps}
	var lastRedo time.Time
	for ctx.Err() == nil && s.m.ctx.Err() == nil {
		hubAID := h.pinned()
		s.load(hubAID)
		after := s.after()
		now := h.p.now()
		redoPage := false
		if low := s.lowestDeferred(); low > 0 && now.Sub(lastRedo) >= h.p.timing.RedoEvery {
			after, lastRedo, redoPage = low-1, now, true
			s.startRedo()
		}
		askedAt := uint64(now.UnixMilli())
		var resp hubapi.RelayPollResponse
		cctx, cancel := context.WithTimeout(ctx, h.p.timing.LargeFetch)
		_, err := h.p.httpc.signed(cctx, s.m.id, h.url, hubAID, relayauth.ActionPoll, http.MethodPost, hubapi.RelayPollPath,
			hubapi.RelayPollRequest{Limit: pollLimit, AfterID: int64(after), WaitMS: uint64(h.p.timing.LongPollWait.Milliseconds())}, &resp)
		cancel()
		if ctx.Err() != nil {
			return
		}
		h.https(exchangeOK(err))
		if err != nil && statusOf(err) == 400 && reasonOf(err) == "wire_too_new" {
			h.mu.Lock()
			h.markWire3Locked()
			h.mu.Unlock()
			h.poke()
			return
		}
		if err != nil {
			d := max(bo.next(), retryAfterOf(err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
			continue
		}
		bo.reset()
		if s.role == roleHome {
			h.passNotice(s, resp.KeyStateNotice, resp.KeyStateNoticeError)
		}
		var items []hubapi.RelayAckItem
		var acked []uint64
		for _, msg := range resp.Messages {
			if msg.ID <= 0 || !s.offer(uint64(msg.ID)) {
				continue
			}
			env, derr := hubapi.DecodeB64(msg.Envelope, -1)
			var d decision
			if derr != nil {
				d = decision{id: uint64(msg.ID), ack: true, item: ackItem{ID: uint64(msg.ID)}}
			} else {
				d = h.runMail(s, nodesvc.MailItem{ID: uint64(msg.ID), AcceptedAt: msg.AcceptedAt, Size: uint64(len(env)), Env: env})
			}
			if d.ack {
				s.decided(d.id, false)
				items = append(items, hubapi.RelayAckItem{ID: int64(d.id), Handle: d.item.Handle, DAck: d.item.DAck})
				acked = append(acked, d.id)
			} else {
				s.decided(d.id, true)
				s.m.id.Held(hubAID, d.id, d.kid)
			}
		}
		ackOK := true
		for len(items) > 0 {
			n := min(len(items), hubapi.RelayAckMaxItems)
			_, aerr := h.p.httpc.signed(ctx, s.m.id, h.url, hubAID, relayauth.ActionAck, http.MethodPost, hubapi.RelayAckPath,
				hubapi.RelayAckRequest{Items: items[:n]}, nil)
			if aerr != nil {
				ackOK = false
				break
			}
			s.confirmed(acked[:n])
			items, acked = items[n:], acked[n:]
		}
		if !ackOK {
			// The rows stay in the mailbox; the next poll reads them again.
			s.connLost()
			continue
		}
		if redoPage {
			if resp.More {
				s.abandonRedo() // the round did not reach the end of the mailbox: no verdict
			} else {
				s.forgetGone()
			}
		}
		if !resp.More {
			s.drained(askedAt)
		}
	}
}

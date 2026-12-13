package daemon

// peercred_send.go: the grant-only message anet.peercred/1 (connectivity v2 4.2.3, SR-18, N-14).
//
// When the node rotates its peer key, every hosted identity sends at once, to each peer in gate
// state yes that holds an unexpired PeerCred from it, a message of type anet.peercred/1 with an
// empty body, no interaction and a fresh rule-5 contact grant carrying the new key 7; the holder
// replaces the old PeerCred because the message is newer (4.2.4). Peers in another gate state have
// not shown that they parse the type and receive the new key 7 with their next ordinary message.
//
// The same message goes when the node's relay or direct addresses change (the node's locator
// watch), to the holders whose PeerCred names other ones than the current locator, at most once
// per peerCredChangeEvery per identity (changes inside the window are coalesced into one send at
// its end). The specification has these refresh with the next ordinary message (4.2.3 "Refresh");
// sending them at once is the coordinator's addition for contacts that rarely write.
//
// The message is not an outbox row: the outbox is per task, and this message belongs to none. It
// is sealed once per attempt, sent over the direct path when one is usable (its dack, verified
// against the version's ack_key, confirms the PeerCred as an outbox dack does) or else handed to
// the hub, and tried again after peerCredRetries when neither took it. A peer it never reaches gets
// the new key 7 with the next ordinary message anyway.

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

const (
	// peerCredMsgLifeMS is the inner exp of anet.peercred/1 after its ts.
	peerCredMsgLifeMS = 2 * 24 * 3600 * 1000
	// Counters.
	cntPeerCredMsgSent   = "peercred-sent"        // taken by the peer (direct) or by the hub
	cntPeerCredMsgFailed = "peercred-send-failed" // one attempt that neither path took
)

// peerCredChangeEvery bounds how often a change of the relay or the direct addresses sends
// anet.peercred/1 (a rotation sends at once); peerCredRetries are the waits before the attempts
// that follow a failed one. Variables for tests.
var (
	peerCredChangeEvery = 10 * time.Minute
	peerCredRetries     = []time.Duration{time.Minute, 10 * time.Minute}
)

// peerCredSendState coalesces the sends of one identity.
type peerCredSendState struct {
	mu      sync.Mutex
	last    time.Time // the last send for a change or a rotation
	waiting bool      // a coalesced send waits for the end of the window
}

// PeerCredChanged is nodesvc.PeerCredWatcher's: the node rotated its peer key (rotated) or its
// relay or direct addresses changed.
func (p peerIdentity) PeerCredChanged(rotated bool) { p.d.peerCredChanged(rotated) }

func (d *Daemon) peerCredChanged(rotated bool) {
	s := &d.peer.send
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if !rotated && !s.last.IsZero() {
		if wait := s.last.Add(peerCredChangeEvery).Sub(now); wait > 0 {
			if !s.waiting {
				s.waiting = true
				d.goBackground(func() {
					select {
					case <-d.ctx.Done():
						return
					case <-time.After(wait):
					}
					s.mu.Lock()
					s.waiting = false
					s.mu.Unlock()
					d.peerCredChanged(false)
				})
			}
			return
		}
	}
	s.last = now
	d.goBackground(func() { d.broadcastPeerCred(d.ctx) })
}

// broadcastPeerCred sends anet.peercred/1 to every target, and again after each wait of
// peerCredRetries to those that neither path took.
func (d *Daemon) broadcastPeerCred(ctx context.Context) {
	targets := d.peerCredTargets(d.nowMS())
	for attempt := 0; len(targets) > 0; attempt++ {
		var failed []string
		for _, to := range targets {
			if ctx.Err() != nil {
				return
			}
			if d.sendPeerCredMsg(ctx, to) {
				d.count(cntPeerCredMsgSent)
			} else {
				d.count(cntPeerCredMsgFailed)
				failed = append(failed, to)
			}
		}
		if len(failed) == 0 || attempt >= len(peerCredRetries) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(peerCredRetries[attempt]):
		}
		targets = failed
	}
}

// credNamesLocator reports whether a PeerCred issued earlier names the endpoint and relay of
// fresh and, when it had direct addresses, fresh's direct set: then the holder needs nothing new.
func credNamesLocator(old, fresh *seal.PeerCred) bool {
	return bytes.Equal(old.ID, fresh.ID) && old.Relay == fresh.Relay && (len(old.Direct) == 0 || sameDirect(old.Direct, fresh.Direct))
}

// peerCredTargets are the peers that get anet.peercred/1 now: an unexpired PeerCred from this
// identity that no longer names the current locator, gate state yes, and the allow or trust list.
func (d *Daemon) peerCredTargets(now uint64) []string {
	db := d.peerDB()
	st := d.peerStack()
	if db == nil || st == nil {
		return nil
	}
	loc, ok := st.Local()
	if !ok {
		return nil
	}
	fresh := locatorCred(loc)
	if fresh == nil {
		return nil
	}
	rows, err := db.Query(`SELECT peer, cred FROM issued ORDER BY peer`)
	if err != nil {
		return nil
	}
	type issued struct {
		peer string
		cred []byte
	}
	var all []issued
	for rows.Next() {
		var r issued
		if rows.Scan(&r.peer, &r.cred) == nil {
			all = append(all, r)
		}
	}
	rows.Close()
	ps := d.readPeers()
	var out []string
	for _, r := range all {
		pc, err := seal.UnmarshalPeerCred(r.cred)
		if err != nil || len(r.cred) == 0 || pc.Exp <= now || !ps.allowed(r.peer) {
			continue
		}
		if d.gateOf(db, r.peer, now).state != gateYes || credNamesLocator(pc, fresh) {
			continue
		}
		out = append(out, r.peer)
	}
	return out
}

// sendPeerCredMsg makes one attempt to send anet.peercred/1 to `to` and reports whether the peer
// (over the direct path, with an accepting dack) or the hub took it.
func (d *Daemon) sendPeerCredMsg(ctx context.Context, to string) bool {
	now := d.nowMS()
	db := d.peerDB()
	if db == nil || d.gateOf(db, to, now).state != gateYes || !d.identityGate().Open {
		return false
	}
	plan, err := d.grantForMessage(to, capMsg{Kind: capMsgOther, TS: now}, now)
	if err != nil || plan == nil || plan.v2.peer == nil {
		return false // no rule-5 contact grant with key 7 now (the lists changed, no locator)
	}
	set, err := d.sealKeys(ctx, to, "", false)
	if err != nil {
		return false
	}
	sv, err := d.sealMessage(sealMsg{to: to, typ: seal.TypePeerCred, body: []byte{}, mid: seal.NewMID(), ts: now,
		exp: now + peerCredMsgLifeMS, grant: plan.Grant}, set, seal.SealOpts{}, now)
	if err != nil {
		return false
	}
	ack := sv.ackKey
	defer clear(ack[:])
	if err := d.ix.Update(func(tx *interactions.Tx) error { return d.commitGrantTx(tx, plan, now) }); err != nil {
		return false
	}
	d.noteSentV2(ack[:], to, plan.v2, now)
	choice, err := d.accessChoiceFor(to, "", false, accessOrdinary, now)
	if err != nil || !choice.Send {
		return false
	}
	digest, err := seal.EnvDigest(sv.env)
	if err != nil {
		return false
	}
	access, err := accessFromChoice(choice, digest)
	if err != nil {
		return false
	}
	wire, err := seal.SetAccess(sv.env, access)
	if err != nil {
		return false
	}
	// The direct path first, as for an outbox row (A10).
	if t := d.p2pPath(ctx, to, now); t != nil {
		dack, _, serr := t.Send(ctx, to, wire)
		if len(dack) > 0 {
			if _, o, _, _, ok := seal.VerifyDAck([]seal.AckKey{ack}, dack); ok {
				d.noteConfirmedV2(to, []interactions.OutboxVer{{AckKey: ack[:]}}, o, now)
				return o == seal.OutcomeProcessed
			}
		}
		if p2pBacksOff(serr) {
			d.outboxMem.p2pFailed(to, now)
		}
	}
	hub := d.configuredHub()
	if hub == "" || d.hubWireStopped(hub) {
		return false
	}
	if choice.Kind == seal.AccessKindSession {
		if _, err := d.firstContactSession(ctx, hub); err != nil {
			return false
		}
	}
	res, handed, serr := d.relaySendV3(ctx, wire, choice)
	return hubAnswerOf(res, handed, serr).kind == ansAccepted
}

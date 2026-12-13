package hubpool

// standbyctl.go: anet hub standby (3.5.5) through the identity's view: whether a hub can be a
// standby, applying a changed standby_hubs at once (register the new standbys; drain and leave
// the ones that are no longer standbys), and the standby list.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ANetResearch/ANetCore/fedroster"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

var _ nodesvc.StandbyControl = (*identityView)(nil)

// drainPages bounds the polls of the drain before a leave.
const drainPages = 20

// CheckStandby says why the hub at url cannot be a standby of this identity.
func (v *identityView) CheckStandby(url string) error {
	m, p := v.m, v.m.p
	k, err := hubKey(url)
	if err != nil {
		return fmt.Errorf("%s is not a hub API URL", url)
	}
	if k == m.homeKey {
		return errors.New("the home hub cannot also be a standby hub")
	}
	rs := p.rosterState()
	var r *heldRoster
	if rs != nil {
		r = rs.current()
	}
	if r == nil {
		return errors.New("this node holds no usable roster; standby hubs are chosen from the roster")
	}
	if r.entryByKey(m.homeKey) == nil {
		return errors.New("the home hub is not a roster hub; an identity whose home is outside the roster has no standby hubs")
	}
	e := r.entryByKey(k)
	if e == nil {
		return fmt.Errorf("%s is not a hub of the roster", hostOf(k))
	}
	if !e.Has(fedroster.RoleMailbox) {
		return fmt.Errorf("%s does not keep mailboxes (no mailbox role in the roster)", hostOf(k))
	}
	if p.excludedKeys()[k] {
		return fmt.Errorf("%s is excluded by node.json hubs.exclude", hostOf(k))
	}
	return nil
}

// ApplyStandbys applies a changed standby_hubs at once.
func (v *identityView) ApplyStandbys(ctx context.Context) []nodesvc.StandbyChange {
	m := v.m
	now := m.p.now()
	m.chooseMu.Lock()
	before := m.standbyList()
	changed := m.chooseStandbys(now)
	after := m.standbyList()
	m.chooseMu.Unlock()
	if changed {
		// The subscriptions at the hubs that are no longer standbys end before the drain.
		m.p.reconcile()
	}
	var out []nodesvc.StandbyChange
	for _, sb := range after {
		m.cancelLeave(sb.key) // chosen again before an earlier leave succeeded
	}
	for _, sb := range before {
		if !slices.Contains(after, sb) {
			ch := m.leave(ctx, sb)
			if ch.Error != "" {
				// Kept subscribed, and the leave retried until it succeeds (review R-4).
				m.pendLeave(sb)
				ch.Error += "; anet keeps receiving from it and tries again on its own"
			}
			out = append(out, ch)
		}
	}
	if len(out) > 0 {
		m.p.reconcile()
	}
	for _, sb := range after {
		m.mu.Lock()
		st := m.sbState[sb.key]
		registered := st != nil && st.registered
		m.mu.Unlock()
		if st == nil || registered {
			continue
		}
		ch := nodesvc.StandbyChange{URL: sb.key, AID: sb.aid, Action: "registered"}
		if err := m.registerStandby(sb, st, now, false); err != nil {
			ch.Error = errText(err)
		}
		out = append(out, ch)
	}
	m.wakeStandby()
	return out
}

// Standbys lists the identity's standby hubs.
func (v *identityView) Standbys() []nodesvc.StandbyLine {
	m := v.m
	var out []nodesvc.StandbyLine
	for _, sb := range m.standbyList() {
		line := nodesvc.StandbyLine{URL: sb.key, AID: sb.aid, State: m.p.stateOf(sb.key)}
		m.mu.Lock()
		if st := m.sbState[sb.key]; st != nil {
			line.Registered = st.registered
		}
		m.mu.Unlock()
		out = append(out, line)
	}
	return out
}

// leave drains the identity's standby mailbox at sb and then leaves it. A failed drain leaves
// nothing (the mailbox expires 30 days after its last registration); the rows still deferred
// after the drain are deleted by the hub with the mailbox and counted in Pending.
func (m *member) leave(ctx context.Context, sb standbyHub) nodesvc.StandbyChange {
	ch := nodesvc.StandbyChange{URL: sb.key, AID: sb.aid, Action: "left"}
	left, err := m.drainStandby(ctx, sb)
	if err != nil && reasonOf(err) != "unknown_aid" {
		ch.Error = "the mailbox could not be drained, so it was not left: " + errText(err)
		return ch
	}
	if err == nil {
		pending, lerr := m.leaveStandby(ctx, sb.key, sb.aid)
		if lerr != nil && reasonOf(lerr) != "unknown_aid" {
			ch.Error = errText(lerr)
			return ch
		}
		ch.Pending = pending
	}
	m.p.cnt.inc(cntStandbyLeft)
	// The rows the hub deleted are gone (FS-K10 bookkeeping).
	for _, id := range left {
		m.id.Released(sb.aid, id)
	}
	m.mu.Lock()
	delete(m.sbState, sb.key)
	m.mu.Unlock()
	return ch
}

// drainStandby reads the identity's standby mailbox at sb from its start, runs the receive
// pipeline on each row and acknowledges what it accepts. It returns the rows still there (deferred
// by the pipeline).
func (m *member) drainStandby(ctx context.Context, sb standbyHub) ([]uint64, error) {
	var after int64
	var left []uint64
	for page := 0; page < drainPages; page++ {
		var resp hubapi.RelayPollResponse
		_, err := m.p.httpc.signed(ctx, m.id, sb.key, sb.aid, relayauth.ActionPoll, http.MethodPost, hubapi.RelayPollPath,
			hubapi.RelayPollRequest{Limit: pollLimit, AfterID: after}, &resp)
		if err != nil {
			return left, err
		}
		var items []hubapi.RelayAckItem
		var acked []uint64
		for _, msg := range resp.Messages {
			if msg.ID <= after {
				continue
			}
			after = msg.ID
			id := uint64(msg.ID)
			it, ack := m.drainOne(ctx, sb.aid, msg)
			if ack {
				items = append(items, it)
				acked = append(acked, id)
			} else {
				left = append(left, id)
			}
		}
		for len(items) > 0 {
			n := min(len(items), hubapi.RelayAckMaxItems)
			if _, err := m.p.httpc.signed(ctx, m.id, sb.key, sb.aid, relayauth.ActionAck, http.MethodPost, hubapi.RelayAckPath,
				hubapi.RelayAckRequest{Items: items[:n]}, nil); err != nil {
				return left, err
			}
			for _, id := range acked[:n] {
				m.id.Released(sb.aid, id)
			}
			items, acked = items[n:], acked[n:]
		}
		if !resp.More || len(resp.Messages) == 0 {
			return left, nil
		}
	}
	return left, errors.New("hubpool: the standby mailbox holds more rows than one drain reads")
}

// drainOne runs the pipeline on one row of a drain (as runMail does for a standby row).
func (m *member) drainOne(ctx context.Context, hubAID string, msg hubapi.RelayMessage) (hubapi.RelayAckItem, bool) {
	it := hubapi.RelayAckItem{ID: msg.ID}
	env, err := hubapi.DecodeB64(msg.Envelope, -1)
	if err != nil {
		return it, true
	}
	if m.revocationPending(hubAID, envCapID(env)) {
		m.p.cnt.inc(cntRevokedPending)
		return it, true
	}
	dec, err := m.id.Mail(ctx, nodesvc.MailItem{Hub: hubAID, ID: uint64(msg.ID), AcceptedAt: msg.AcceptedAt,
		Size: uint64(len(env)), Env: env})
	if err != nil || dec.Verdict != nodesvc.MailAck {
		return it, false
	}
	if len(dec.Handle) == hubapi.HandleLen && len(dec.DAck) == hubapi.DAckLen {
		it.Handle, it.DAck = hubapi.B64(dec.Handle), hubapi.B64(dec.DAck)
	}
	return it, true
}

// errText is an error for a person: the hub's status and reason when it refused.
func errText(err error) string {
	if s := statusOf(err); s != 0 {
		if r := reasonOf(err); r != "" {
			return fmt.Sprintf("the hub refused it (%d %s)", s, r)
		}
		return fmt.Sprintf("the hub refused it (%d)", s)
	}
	return err.Error()
}

// ---- leaves that did not succeed (review R-4) ----

// leavingFile is <data>/hubq/leaving.json: the standby hubs a leave is still owed to.
const leavingFile = "leaving.json"

// leavingHub is one standby hub a leave is owed to.
type leavingHub struct {
	sb       standbyHub
	failures int
	retryAt  time.Time
	// draining: a retry runs; the subscription ends for it, as before the first leave.
	draining bool
}

type leavingJSON struct {
	V    int `json:"v"`
	Hubs []struct {
		Key string `json:"key"`
		AID string `json:"aid"`
	} `json:"hubs"`
}

// loadLeaving reads leaving.json once, at Attach.
func (m *member) loadLeaving() {
	b, err := os.ReadFile(filepath.Join(m.id.QueueDir(), leavingFile))
	if err != nil {
		return
	}
	var lj leavingJSON
	if json.Unmarshal(b, &lj) != nil || lj.V != 1 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range lj.Hubs {
		k, err := hubKey(h.Key)
		if err != nil || h.AID == "" {
			continue
		}
		if m.owedLeaves == nil {
			m.owedLeaves = map[string]*leavingHub{}
		}
		m.owedLeaves[k] = &leavingHub{sb: standbyHub{key: k, aid: h.AID}}
	}
}

// saveLeavingLocked writes leaving.json (removed when nothing is owed).
func (m *member) saveLeavingLocked() {
	path := filepath.Join(m.id.QueueDir(), leavingFile)
	if len(m.owedLeaves) == 0 {
		_ = os.Remove(path)
		return
	}
	lj := leavingJSON{V: 1}
	for _, l := range m.owedLeaves {
		lj.Hubs = append(lj.Hubs, struct {
			Key string `json:"key"`
			AID string `json:"aid"`
		}{l.sb.key, l.sb.aid})
	}
	b, err := json.Marshal(lj)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		tmp := path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, path)
		}
	}
}

// pendLeave records that a leave of sb is owed: the hub stays subscribed and the leave is retried
// with back-off (leaveStep).
func (m *member) pendLeave(sb standbyHub) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owedLeaves == nil {
		m.owedLeaves = map[string]*leavingHub{}
	}
	l := m.owedLeaves[sb.key]
	if l == nil {
		l = &leavingHub{sb: sb}
		m.owedLeaves[sb.key] = l
	}
	steps := m.p.timing.QueueSteps
	l.retryAt = m.p.now().Add(jitter(steps[min(l.failures, len(steps)-1)], 0.25))
	l.failures++
	l.draining = false
	m.saveLeavingLocked()
}

// cancelLeave forgets an owed leave of the hub at key (it is a standby again).
func (m *member) cancelLeave(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.owedLeaves[key]; ok {
		delete(m.owedLeaves, key)
		m.saveLeavingLocked()
	}
}

// leaveStep retries the owed leaves that are due and says how long until the next is due.
func (m *member) leaveStep(now time.Time) time.Duration {
	wait := time.Hour
	m.mu.Lock()
	var due []standbyHub
	for k, l := range m.owedLeaves {
		if slices.ContainsFunc(m.standbys, func(s standbyHub) bool { return s.key == k }) {
			delete(m.owedLeaves, k) // a standby again
			m.saveLeavingLocked()
			continue
		}
		if !now.Before(l.retryAt) {
			due = append(due, l.sb)
			l.draining = true
		} else if d := l.retryAt.Sub(now); d < wait {
			wait = d
		}
	}
	m.mu.Unlock()
	if len(due) > 0 {
		// The subscriptions end before the drain, as before the first leave.
		m.p.reconcile()
	}
	for _, sb := range due {
		ctx, cancel := context.WithTimeout(m.ctx, 2*time.Minute)
		ch := m.leave(ctx, sb)
		cancel()
		if ch.Error != "" {
			m.pendLeave(sb)
		} else {
			m.cancelLeave(sb.key)
			m.p.logf("hubpool: %s: left the standby mailbox at %s", m.name, hostOf(sb.key))
		}
	}
	if len(due) > 0 {
		safego.Go(m.p.ctx, "hubpool.reconcile", m.p.reconcile)
	}
	if len(due) > 0 {
		wait = min(wait, time.Second)
	}
	return wait
}

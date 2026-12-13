package hubpool

// standbyctl.go: anet hub standby (3.5.5) through the identity's view: whether a hub can be a
// standby, applying a changed standby_hubs at once (register the new standbys; drain and leave
// the ones that are no longer standbys), and the standby list.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/ANetResearch/ANetCore/fedroster"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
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
	for _, sb := range before {
		if !slices.Contains(after, sb) {
			out = append(out, m.leave(ctx, sb))
		}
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

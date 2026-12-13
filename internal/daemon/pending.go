package daemon

// pending.go is the approval queue of the approve policy (A2A-DESIGN §5.3).
//
// A delegation from a peer that is neither denied nor allowed is held in the
// pending table (interactions/pending.go) in the same transaction as its
// replay row, and the requester is told status{submitted,
// anet.inbound=pending_approval}. Nothing in the daemon lists, answers or
// executes a held delegation; follow-up messages for it are appended to the
// held item (at most pendingFollowupsMax) and a cancel removes it.
//
// Approval is a human decision. The control route that approves is
// bearer-only; the CLI command that calls it (`anet inbound approve`)
// reads a confirmation from /dev/tty and refuses without one. The daemon
// cannot tell whether a caller holding the control token went through a
// TTY (§21 item 13).
//
// On approval the delegation is verified again against the requester's
// current KEL, with the key-state rule of §3.6 step 7 evaluated now, so a
// key the requester retired while the item waited is not honored past the
// rotation grace. An approved item becomes an interaction with
// trust=approved and follows the ordinary execution path.
//
// A held item that is not decided within 72 hours (pendingTTL) expires and the
// requester is told status{rejected, anet.reason=pending_expired}.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ANetResearch/ANetCore/anetcid"
	"github.com/ANetResearch/ANetCore/delegation"
	"github.com/ANetResearch/ANetCore/effect"
	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/seal"
	"github.com/ANetResearch/ANetCore/tsir"

	"github.com/ANetResearch/ANet/internal/a2ashape"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// PendingView is a held delegation as the control plane (and MCP
// inbound_pending) reports it: metadata only. The task's goal and body are
// not included (A2A-DESIGN §5.3).
type PendingView struct {
	InteractionID string `json:"interaction_id"`
	Requester     string `json:"requester"`
	ArrivedAt     int64  `json:"arrived_at"`
	Bytes         int64  `json:"bytes"`
	RequestCID    string `json:"request_cid"`
	Capability    string `json:"capability,omitempty"`
	Attachments   int    `json:"attachments"`
	Followups     int    `json:"followups"`
	ExpiresAt     int64  `json:"expires_at"`
}

// ErrNotPending is returned when no held delegation has the given id.
var ErrNotPending = errors.New("anet: no held delegation with that id")

// holdDelegate is step 10 for a delegation the approve policy holds.
func (d *Daemon) holdDelegate(m *rxMsg) rxResult {
	requestCID, err := anetcid.Sum(m.tdBytes)
	if err != nil {
		return d.drop(dropBadTaskDoc, err)
	}
	stripped := *m.dr
	stripped.Attachments = nil
	var atts []interactions.PendingAttachment
	for _, a := range m.dr.Attachments {
		atts = append(atts, interactions.PendingAttachment{Name: a.Name, Mime: a.Mime, Size: a.Size, CID: a.CID})
	}
	delegateBytes, err := stripped.Marshal()
	if err != nil {
		return d.drop(dropBadBody, err)
	}
	kelBytes, err := identity.MarshalKEL(m.kel)
	if err != nil {
		return d.drop(dropBadBody, err)
	}
	var keys []byte
	if m.noticeKeys != nil {
		keys = m.noticeKeys.signed
	}
	capID, _, _ := capabilityCall(m.td)
	item := interactions.PendingItem{
		// Its arrival (KEL D-20) is kept: an approval judges the sender's
		// key state at it (KEL D-25, engine §4.7 item 8).
		IX: m.ix, FromAID: m.from, ArrivedAt: int64(m.arrival), MsgTS: m.ts, KeyState: m.keySeq,
		Capability: capID, RequestCID: requestCID, Bytes: int64(len(m.body)),
		Delegate: delegateBytes, KEL: kelBytes, Keys: keys, ContextID: m.dr.ContextID, Attachments: atts,
		MsgID: wireMsgID("", m.mid),
		// The rk it carried waits with it: an approval records it on the
		// task (FS-R4). No key of this node's is made for a held task: one
		// is made only if it is approved (FS-X2).
		PeerRK: m.rk,
	}
	res := d.commitRx(m, func(tx *interactions.Tx) error {
		// The held DelegateReq carries the TaskDoc, which an approval's task
		// stores: named, the held item references it, and the task takes
		// the TaskDoc's item over (connectivity v2 4.4.5 item 10).
		tx.NameParts(m.ix, m.tdBytes)
		if err := tx.PutPending(item, pendingMaxTotal, pendingMaxPerPeer); err != nil {
			if errors.Is(err, interactions.ErrPendingFull) {
				return &rxPermanentErr{reason: dropRefusedPrefix + reasonPendingFull, err: err,
					note: refusalNote(reasonPendingFull, 0, d.nowMS())}
			}
			return err
		}
		return nil
	})
	switch {
	case res.class == rxAccepted:
		// The requester hears that its task waits for approval, through the
		// queue and only under a credential it gave (engine ENG-Q7).
		if body, err := noticeBodyMeta(delegation.StateSubmitted, "this node holds the task for its operator's approval",
			map[string]any{"anet.inbound": "pending_approval"}, d.nowMS()); err == nil {
			d.queueNotice(m.from, m.ix, rowKindPendingApproval, body)
		}
	case res.reason == dropRefusedPrefix+reasonPendingFull:
		// Refused: told in its token (pending_full) once step 11 has
		// recorded it (engine §4.5 row 1).
		d.noteRefused(m.from, m.ix, m.typ, reasonPendingFull, capID)
	}
	return res
}

// routePendingMessage is step 10 for a message whose interaction is held:
// a cancel removes the held item; anything else is appended to it.
func (d *Daemon) routePendingMessage(m *rxMsg) rxResult {
	cm := m.cm
	if cm.Kind == delegation.KindCancel {
		return d.commitRx(m, func(tx *interactions.Tx) error {
			_, err := tx.DeletePending(m.ix)
			return err
		})
	}
	f := interactions.PendingFollowup{Kind: cm.Kind, Body: cm.Body, MsgID: wireMsgID(cm.MsgID, m.mid), At: int64(d.nowMS())}
	if len(cm.Metadata) > 0 && json.Valid(cm.Metadata) {
		f.Metadata = json.RawMessage(cm.Metadata)
	}
	return d.commitRx(m, func(tx *interactions.Tx) error {
		err := tx.AppendPendingFollowup(m.ix, f, pendingFollowupsMax)
		if errors.Is(err, interactions.ErrPendingFollowupsFull) {
			return rxPermanent(dropPendingFollowupsFull, err)
		}
		return err
	})
}

// PendingList returns the held delegations, oldest first, metadata only.
func (d *Daemon) PendingList() ([]PendingView, error) {
	items, err := d.ix.ListPending()
	if err != nil {
		return nil, err
	}
	ttl := pendingTTL.Milliseconds()
	out := make([]PendingView, 0, len(items))
	for _, p := range items {
		out = append(out, PendingView{
			InteractionID: p.IX, Requester: p.FromAID, ArrivedAt: p.ArrivedAt, Bytes: p.Bytes,
			RequestCID: p.RequestCID, Capability: p.Capability, Attachments: len(p.Attachments),
			Followups: len(p.Followups), ExpiresAt: p.ArrivedAt + ttl,
		})
	}
	return out, nil
}

// ApprovePending turns a held delegation into an interaction with
// trust=approved, after verifying it again (see the file comment). The
// requester's KEL and key set are recorded in peer_identity: approval is an
// authorized context (A2A-DESIGN §3.8).
//
// What runs is the request the operator was shown (PendingView's request
// CID and capability), and a requester on the deny list is not approved:
// deny comes first (§5.1) [redteam:F7].
func (d *Daemon) ApprovePending(ixID string) (*interactions.Interaction, error) {
	item, err := d.ix.GetPending(ixID)
	if errors.Is(err, interactions.ErrNotFound) {
		return nil, ErrNotPending
	}
	if err != nil {
		return nil, err
	}
	if d.readPeers().denied(item.FromAID) {
		return nil, fmt.Errorf("anet: %s is from %s, which is on the deny list; not approved", ixID, item.FromAID)
	}
	dr, td, tdBytes, kel, keys, err := d.reverifyPending(item)
	if errors.Is(err, errHeldKeyState) {
		// The task may not be the sender's (KEL D-25): refused and
		// removed, and the sender is told nothing — the real sender ended
		// it when it rotated (E1).
		if _, derr := d.ix.DeletePending(ixID); derr != nil {
			return nil, derr
		}
		d.recordPolicyChange("inbound.pending", ixID, "rejected", map[string]any{"requester_aid": item.FromAID, "reason": "key_state"})
		return nil, a2ashape.Refuse(keyStateApprove, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("anet: %s no longer verifies, not approved: %w", ixID, err)
	}
	requestCID, err := anetcid.Sum(tdBytes)
	if err != nil {
		return nil, err
	}
	if requestCID != item.RequestCID {
		return nil, fmt.Errorf("anet: %s holds request %s, not the %s it was listed with; not approved",
			ixID, requestCID, item.RequestCID)
	}
	capID, _, isCap := capabilityCall(td)
	goal := delegation.TaskGoal(td)
	// E_p, stored with the task the approval makes (FS-X2); the rk the held
	// delegation carried becomes the task's peer_rk in the same transaction
	// (FS-R4).
	ep, err := newOwnIXKey(ixID, item.FromAID)
	if err != nil {
		return nil, err
	}
	defer wipeIXKey(ep)
	var goalSeq int64
	var held []heldMessage
	err = d.ix.Update(func(tx *interactions.Tx) error {
		held = held[:0]
		// The held item's data key becomes the interaction's (FS-L1).
		ok, err := tx.TakePending(ixID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotPending
		}
		if _, err := tx.Get(ixID); err == nil {
			return fmt.Errorf("anet: interaction %s already exists", ixID)
		} else if !errors.Is(err, interactions.ErrNotFound) {
			return err
		}
		if err := tx.Create(interactions.New{ID: ixID, Role: interactions.RoleInbound, PeerAID: item.FromAID,
			Goal: goal, RequestCID: requestCID, RequestDoc: tdBytes, ContextID: item.ContextID,
			Trust: interactions.TrustApproved, IsCapability: isCap, TaskNonce: taskNonce(td),
			PeerRK: item.PeerRK}); err != nil {
			return err
		}
		if err := putOwnIXKeyTx(tx, ep); err != nil {
			return err
		}
		// Under the delegation's envelope id and with the requester's
		// message metadata, as ingestDelegate records an accepted one, so
		// both sides name the goal alike (an internal note item).
		goalSeq, _, err = tx.AddMessageRecord(interactions.MessageRecord{InteractionID: ixID, SenderAID: item.FromAID,
			Kind: interactions.MsgText, Body: goal, MsgID: item.MsgID, Metadata: peerMessageMeta(dr.Metadata)})
		if err != nil {
			return err
		}
		for _, f := range item.Followups {
			m, err := addHeldFollowup(tx, ixID, item.FromAID, isCap, f)
			if err != nil {
				return err
			}
			if m.seq > 0 {
				held = append(held, m)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.publishMessage(ixID, goalSeq, interactions.MsgText)
	for _, m := range held {
		d.publishMessage(ixID, m.seq, m.kind)
	}
	if err := d.notePeer(item.FromAID, kel, keys, "", false); err != nil {
		d.logger().Printf("anet: record %s's identity after approval: %v", item.FromAID, err)
	}
	d.recordReceived(ixID, item.FromAID, interactions.TrustApproved, requestCID, capID, false)
	d.recordPolicyChange("inbound.pending", ixID, "approved", map[string]any{"requester_aid": item.FromAID})
	d.publishState(ixID)
	if isCap {
		_, args, _ := capabilityCall(td)
		d.goBackground(func() {
			if declaresFiles(args) {
				// A held delegation keeps no file bytes (only their
				// metadata), so an approval has nothing to hand the
				// capability: it is told so, not run on nothing.
				if ix, err := d.ix.Get(ixID); err == nil {
					d.deliverCapabilityResult(d.ctx, ixID, capID, ix, capabilityResult{Capability: capID,
						Status: string(effect.Unavailable)}, nil, resultOpts{reason: admitFilesCount})
				}
				return
			}
			d.runCapabilityCall(ixID, capID, args, nil)
		})
	} else {
		d.kickTurns()
		for _, f := range item.Followups {
			if f.Kind == delegation.ChatEndRequest {
				d.goBackground(func() {
					cctx, cancel := context.WithTimeout(d.ctx, hubCallTimeout)
					defer cancel()
					if err := d.CompleteTask(cctx, ixID); err != nil {
						d.logger().Printf("anet: %s: complete on the held end request: %v", ixID, err)
					}
				})
				break
			}
		}
	}
	return d.ix.Get(ixID)
}

// reverifyPending checks a held delegation again at approval time.
func (d *Daemon) reverifyPending(item *interactions.PendingItem) (*delegation.DelegateReq,
	*tsir.TaskDoc, []byte, []identity.SignedEvent, *peerKeySet, error) {
	dr, err := delegation.UnmarshalDelegateReq(item.Delegate)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	carried, err := identity.UnmarshalKEL(item.KEL)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	aid, err := replayedAID(carried)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if aid != item.FromAID {
		return nil, nil, nil, nil, nil, fmt.Errorf("held KEL replays to %s, not %s", aid, item.FromAID)
	}
	var stored []identity.SignedEvent
	if row, rerr := d.ix.PeerIdentity(item.FromAID); rerr == nil && len(row.KEL) > 0 {
		stored, _ = identity.UnmarshalKEL(row.KEL)
	} else if rerr != nil && !errors.Is(rerr, interactions.ErrNotFound) {
		return nil, nil, nil, nil, nil, rerr
	}
	kel, _, err := mergeKEL(stored, carried)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	signer, td, tdBytes, err := delegation.VerifyDelegateReqWithKEL(dr, kel, item.MsgTS)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if signer != item.FromAID {
		return nil, nil, nil, nil, nil, fmt.Errorf("TaskDoc signed by %s", signer)
	}
	// Both of the sender's signatures — the message's (item.KeyState) and
	// the TaskDoc's — are judged at the arrival kept with the item, under
	// the latest KEL this node knows of the sender (KEL D-25).
	arrival := uint64(max(item.ArrivedAt, 0))
	if err := keyStateUsable(kel, item.KeyState, arrival); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if dr.Envelope != nil {
		if err := keyStateUsable(kel, dr.Envelope.KeyStateSeq, arrival); err != nil {
			return nil, nil, nil, nil, nil, err
		}
	}
	var keys *peerKeySet
	if len(item.Keys) > 0 {
		if signed, kerr := seal.UnmarshalSignedEncKeySet(item.Keys); kerr == nil {
			if set, verr := seal.VerifyEncKeySet(signed, item.FromAID, kel, d.nowMS()); verr == nil {
				keys = &peerKeySet{signed: item.Keys, set: set}
			}
		}
	}
	return dr, td, tdBytes, kel, keys, nil
}

// errHeldKeyState is a held delegation whose sender's signing key state
// is no longer usable at the arrival kept with it (KEL D-25): an emergency
// rotation or a deactivation replaced it while the task waited.
var errHeldKeyState = errors.New("the sender's signing key was replaced in an emergency after the task arrived")

// keyStateUsable is KEL D-25: the key state seq of kel — the latest KEL
// this node knows of the sender — must be usable for something that
// arrived at arrival (identity.SenderKeyUsable, C-13). A state an
// emergency rot or a dip replaced never is, whatever arrival says; one a
// scheduled rotation replaced is when the task arrived within the grace,
// however long the operator took to approve it. A seq past the KEL is an
// error of its own; an unusable state is errHeldKeyState.
func keyStateUsable(kel []identity.SignedEvent, seq, arrival uint64) error {
	states, err := identity.Replay(kel)
	if err != nil {
		return err
	}
	if seq >= uint64(len(states)) {
		return fmt.Errorf("key state %d beyond the KEL", seq)
	}
	if !identity.SenderKeyUsable(states[seq], arrival) {
		return fmt.Errorf("%w (key state %d)", errHeldKeyState, seq)
	}
	return nil
}

// keyStateApprove is the refusal of an approval KEL D-25 turns down: code
// key_state, the sentence of its approve variant (ux C).
const keyStateApprove = "key_state.approve"

// RejectPending removes a held delegation and tells the requester
// status{rejected, anet.reason=operator_rejected}.
func (d *Daemon) RejectPending(ixID string) error {
	item, err := d.ix.GetPending(ixID)
	if errors.Is(err, interactions.ErrNotFound) {
		return ErrNotPending
	}
	if err != nil {
		return err
	}
	ok, err := d.ix.DeletePending(ixID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotPending
	}
	d.recordPolicyChange("inbound.pending", ixID, "rejected", map[string]any{"requester_aid": item.FromAID})
	d.tellHeldRequester(item, reasonOperatorRejected)
	return nil
}

// expirePending rejects held items older than the TTL.
func (d *Daemon) expirePending() { d.expirePendingAt(int64(d.nowMS())) }

// expirePendingAt is expirePending with the current time given (unix ms).
func (d *Daemon) expirePendingAt(now int64) {
	ttl := pendingTTL.Milliseconds()
	cutoff := now - ttl
	items, err := d.ix.ExpiredPending(cutoff)
	if err != nil {
		d.logger().Printf("anet: read expired held delegations: %v", err)
		return
	}
	for _, item := range items {
		ok, err := d.ix.DeletePending(item.IX)
		if err != nil || !ok {
			continue
		}
		d.noteRefused(item.FromAID, item.IX, seal.TypeDelegate, reasonPendingExpired, item.Capability)
		d.tellHeldRequester(item, reasonPendingExpired)
	}
}

// tellHeldRequester tells the requester of a held item that it was not
// accepted: status{rejected} with anet.reason, queued under a credential the
// requester gave and within the notice limit (engine ENG-Q1, Q7).
func (d *Daemon) tellHeldRequester(item *interactions.PendingItem, reason string) {
	kind := rowKindPendingExpired
	if reason == reasonOperatorRejected {
		kind = rowKindOperatorReject
	}
	body, err := noticeBody(delegation.StateRejected, "this node did not accept the task: "+reason, reason, d.nowMS())
	if err != nil {
		return
	}
	d.queueNotice(item.FromAID, item.IX, kind, body)
}

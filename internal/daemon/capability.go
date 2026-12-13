// Capability delegation — C1 over the wire (the C1 contract).
//
// Convention (uses only signed, CID-significant TaskDoc fields):
//   - Tasks[0].Requires carries {ID: <capability-id>, Type: "capability",
//     Necessity: "must"} — the capability being invoked;
//   - Tasks[0].Contexts carries {Key: "args", Value: <JSON>, Format: "json"}
//     — the invocation arguments.
//
// A daemon whose provider registry resolves the capability executes it
// deterministically and answers with the effect as the deliverable plus the
// usual signed receipt — no LLM in the loop. Unresolvable capability calls
// fall through to the normal auto-reply path untouched.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ANetResearch/ANetCore/anetcid"
	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/ANetResearch/ANetCore/delegation"
	"github.com/ANetResearch/ANetCore/effect"
	"github.com/ANetResearch/ANetCore/payment"
	"github.com/ANetResearch/ANetCore/seal"
	"github.com/ANetResearch/ANetCore/tsir"

	"github.com/ANetResearch/ANet/internal/a2ashape"
	"github.com/ANetResearch/ANet/internal/pathsafe"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
	"github.com/ANetResearch/ANet/internal/x402a2a"
	"github.com/ANetResearch/ANet/provider"
)

// RequireTypeCapability marks a TaskDoc requirement as a C1 capability call.
const RequireTypeCapability = "capability"

// capabilityInvokeTimeout bounds one provider invocation that does not
// say how long it needs.
//
// The original comment read "providers are local: in-process or a UDS hop
// to anetlinkd", and for the device, storage and blackboard providers it
// was written for, sixty seconds is generous. It stopped being true the
// moment a provider runs an operator's own command: the shell module
// validates timeout_s up to its own ceiling, an operator sets twenty
// minutes, and this constant killed the command at one — two layers each
// holding a timeout, only the shorter one ever visible.
//
// A provider that knows better now says so; see provider.LongRunning.
const capabilityInvokeTimeout = 60 * time.Second

// maxConcurrentLongCalls bounds how many long-running invocations this
// node will have in flight at once.
//
// It exists because running them off the poll loop is what makes
// concurrency possible here at all: while invocations were synchronous
// the loop was the limit, one at a time. Removing that without putting
// something in its place would trade "one long task freezes the node"
// for "twenty long tasks exhaust it", which on the small boards this is
// aimed at is the worse of the two.
//
// Over the limit the caller is told so, rather than queued behind work
// it cannot see: a requester that gets UNAVAILABLE with a reason can
// retry or go elsewhere, and one left waiting cannot tell a busy node
// from a dead one.
const maxConcurrentLongCalls = 4

// invokeBound reports how long p may take for capID, and whether that is
// long enough to run off the poll loop.
func invokeBound(p provider.CapabilityProvider, capID string) (d time.Duration, long bool) {
	lr, ok := p.(provider.LongRunning)
	if !ok {
		return capabilityInvokeTimeout, false
	}
	want, declared := lr.InvokeTimeout(capID)
	if !declared || want <= capabilityInvokeTimeout {
		return capabilityInvokeTimeout, false
	}
	return want, true
}

// Providers exposes the daemon's capability registry (config wires anetlink;
// tests and embedders register their own).
func (d *Daemon) Providers() *provider.Registry { return d.providers }

// capabilityCall detects the capability-delegation convention on a verified
// TaskDoc. Malformed args JSON is NOT a capability call (falls through to
// auto-reply rather than failing a possibly-humane task).
func capabilityCall(td *tsir.TaskDoc) (capID string, args map[string]any, ok bool) {
	if td == nil || len(td.Tasks) == 0 {
		return "", nil, false
	}
	t := td.Tasks[0]
	for _, r := range t.Requires {
		if r.Type == RequireTypeCapability && r.ID != "" {
			capID = r.ID
			break
		}
	}
	if capID == "" {
		return "", nil, false
	}
	args = map[string]any{}
	for _, c := range t.Contexts {
		if c.Key == "args" && c.Value != "" {
			if err := json.Unmarshal([]byte(c.Value), &args); err != nil {
				return "", nil, false
			}
			break
		}
	}
	return capID, args, true
}

// DelegateCapability delegates a capability invocation to providerAID. The
// TaskDoc carries the capability in Requires and args in Contexts — both
// inside the signed canonical preimage. A priced capability answers with a
// quote on the task, and the payment is made on the same task (A2A-DESIGN
// §8.3): nothing is paid in the message that asks for the work.
func (d *Daemon) DelegateCapability(ctx context.Context, providerAID, capID string, args map[string]any) (string, error) {
	return d.DelegateCapabilityIn(ctx, providerAID, capID, args, "")
}

// DelegateCapabilityIn is DelegateCapability under a given A2A context id
// (empty mints one).
func (d *Daemon) DelegateCapabilityIn(ctx context.Context, providerAID, capID string, args map[string]any, contextID string) (string, error) {
	id, err := newInteractionID()
	if err != nil {
		return "", err
	}
	return d.delegateCapabilityCtx(ctx, id, providerAID, capID, args, nil, contextID, nil)
}

// delegateCapabilityCtx sends a capability call as interaction id, with a
// task nonce minted here: the binding its payment, if it is priced, is
// signed over (pay_bind). cm, when the client named a messageId, is stored
// with the call's message, in the same transaction (clientdedupe.go).
//
// atts are the files of the call (CUX-F3): they ride as the DelegateReq's
// attachments, and "$files" in the signed args names each of them, so the
// request CID binds every file's CID. A key of args that starts with "$"
// is anet's and is refused (CUX-F2).
func (d *Daemon) delegateCapabilityCtx(ctx context.Context, id, providerAID, capID string,
	args map[string]any, atts []delegation.Attachment, contextID string, cm *clientMark) (string, error) {
	hub := d.config().HubURL
	if hub == "" {
		return "", fmt.Errorf("anet: no hub configured (run `anet hub-register` first)")
	}
	if providerAID == d.AID() {
		return "", fmt.Errorf("anet: cannot delegate to yourself")
	}
	if k := reservedArgsKey(args); k != "" {
		return "", a2ashape.Refuse("args_reserved_key", nil)
	}
	atts, filesList := filesOfCall(atts)
	if len(atts) > 0 {
		with := make(map[string]any, len(args)+1)
		for k, v := range args {
			with[k] = v
		}
		with[argsFilesKey] = filesList
		args = with
	}
	argsJSON := "{}"
	if len(args) > 0 {
		b, err := json.Marshal(args)
		if err != nil {
			return "", err
		}
		argsJSON = string(b)
	}
	if contextID == "" {
		c, err := newContextID()
		if err != nil {
			return "", err
		}
		contextID = c
	}
	bind, err := d.newTaskBinding()
	if err != nil {
		return "", err
	}
	goal := "invoke capability " + capID
	td := &tsir.TaskDoc{Version: tsir.VersionPair{Major: 1}, Tasks: []tsir.Task{{
		Intent:   tsir.Intent{Summary: goal, Body: goal},
		Requires: []tsir.Require{{ID: capID, Type: RequireTypeCapability, Necessity: "must"}},
		Contexts: append([]tsir.Context{{Key: "args", Value: argsJSON, Format: "json"}}, bind.contexts...),
	}}}
	if err := td.Sign(d.self); err != nil {
		return "", err
	}
	doc, err := coredet.Marshal(td)
	if err != nil {
		return "", err
	}
	requestCID, err := anetcid.Sum(doc)
	if err != nil {
		return "", err
	}
	// The KEL travels in the sealed envelope (inner key 10), not in the body.
	dr := &delegation.DelegateReq{TaskDoc: doc, Envelope: td.Envelope, InteractionID: id, ContextID: contextID,
		Attachments: atts}
	payload, err := dr.Marshal()
	if err != nil {
		return "", err
	}
	// The requester keeps its own files like any it sends (CUX-F5).
	attRows, attErr := receivedAttachments(atts)
	if attErr != nil {
		return "", attErr
	}
	// Recorded and queued together, under the envelope's message id (0017
	// Q5, Q9); see delegateInWithID.
	mid, msgID := newWireMID()
	// E_r, stored with the task in the transaction that queues it (FS-X1).
	er, err := newOwnIXKey(id, providerAID)
	if err != nil {
		return "", err
	}
	defer wipeIXKey(er)
	var seq int64
	// The args travel in the TaskDoc, the first message and the DelegateReq:
	// named, they are stored once, and each of those references them.
	qid, err := d.queueSendAs(ctx, wireSend{to: providerAID, typ: seal.TypeDelegate, ix: id, body: payload, mid: mid,
		pin: interactions.PinOutbound, strict: true, parts: [][]byte{[]byte(argsJSON)}}, func(tx *interactions.Tx) error {
		if err := tx.Create(interactions.New{ID: id, Role: interactions.RoleOutbound, PeerAID: providerAID,
			Goal: goal, RequestCID: requestCID, RequestDoc: doc, ContextID: contextID, IsCapability: true,
			TaskNonce: bind.nonce, ReviewSeed: bind.seed, ReviewRSalt: bind.rsalt}); err != nil {
			return err
		}
		if err := putOwnIXKeyTx(tx, er); err != nil {
			return err
		}
		rec := interactions.MessageRecord{InteractionID: id, SenderAID: d.AID(),
			Kind: interactions.MsgText, Body: goal + " args=" + argsJSON, MsgID: msgID}
		if err := cm.stamp(tx, id, &rec); err != nil {
			return err
		}
		var err error
		seq, _, err = tx.AddMessageRecord(rec)
		if err != nil {
			return err
		}
		return addAttachmentsTx(tx, id, seq, attRows)
	})
	if err != nil {
		return "", err
	}
	d.publishMessage(id, seq, interactions.MsgText)
	d.publishState(id)
	// C5: a requester's chain should show what it asked for, not only what
	// it received.
	//
	// The prose path has recorded this since it existed (relay.go); this
	// one never did. The consequence was not limited to requests still in
	// flight: after a capability call completed successfully, the
	// requester's chain held only anet.result.accepted — interaction id,
	// result CID, receipt, receipt_verified — with no provider, no request
	// CID and no capability id. So a node could prove what it accepted and
	// could not prove, from its own chain, what it had asked whom to do.
	//
	// The capability id is carried in addition to what the prose path
	// records, because "which capability" is the question this path exists
	// to answer. Found by the release matrix.
	if _, lerr := d.ledger.Append(EvDelegationSent, map[string]any{
		"interaction_id": id,
		"provider_aid":   providerAID,
		"request_cid":    requestCID,
		"capability":     capID,
	}); lerr != nil {
		d.logger().Printf("anet: capability delegation evidence ledger: %v", lerr)
	}
	if err := d.firstDelivery(ctx, id, qid); err != nil {
		return "", err
	}
	return id, nil
}

// reservedArgsKey is a top-level key of args that starts with "$" (CUX-F2),
// or "".
func reservedArgsKey(args map[string]any) string {
	for k := range args {
		if strings.HasPrefix(k, "$") {
			return k
		}
	}
	return ""
}

// filesOfCall is the attachments of a call as they are sent, and the
// "$files" list that names them (CUX §2.5): the name through pathsafe.SafeName and
// at most 255 bytes, the declared type lower case and without parameters,
// the size, and the content CID.
func filesOfCall(atts []delegation.Attachment) ([]delegation.Attachment, []any) {
	if len(atts) == 0 {
		return nil, nil
	}
	out := make([]delegation.Attachment, len(atts))
	list := make([]any, len(atts))
	for i, a := range atts {
		name := pathsafe.SafeName(a.Name)
		for len(name) > fileNameMax {
			_, n := utf8.DecodeLastRuneInString(name)
			name = name[:len(name)-n]
		}
		if name == "" {
			name = "file"
		}
		mt := "application/octet-stream"
		if m, _, err := mime.ParseMediaType(a.Mime); err == nil {
			mt = strings.ToLower(m)
		}
		a.Name, a.Mime = name, mt
		out[i] = a
		list[i] = map[string]any{"name": name, "mime": mt, "size": a.Size, "cid": a.CID}
	}
	return out, list
}

// capabilityResult is the deterministic deliverable of a capability call.
//
// Evidence travels with it. It did not, and that made every read in the
// system write-only across the wire: a capability reports what it read in
// Evidence.ObservedState — the CID a store wrote, the bytes it read back,
// the position a camera reported, the org a node serves — and the only
// other channel is Metrics, which is map[string]float64 and cannot hold a
// CID, a blob or a list. So `cas.put` told the caller how many bytes it
// stored but not where, and `cas.get` could not be called at all.
//
// The provenance belongs here for a second reason, which is the one that
// generalises. A provider that corrected a vendor deviation says so in
// Evidence.Quirk, and a corrected reading is not the value the device put
// on the wire. That correction was reaching this node's own chain and
// stopping there — so the peer consuming the result, the one party who
// cannot check for itself, was the only party not told. A correction
// reaches every surface or none.
//
// The deliverable is what the receipt's ResultCID covers, so a provider
// that ships provenance is signing it: claiming V3 for a value it took on
// the device's word is now a signed claim rather than a private note.
type capabilityResult struct {
	Capability string `json:"capability"`
	Status     string `json:"status"`
	// Nonce is the task's anet.nonce (A2A-DESIGN §2 X4): 16 random bytes
	// in the deliverable, so its CID, which the receipt carries, does not
	// identify the result to a party that holds only the receipt.
	Nonce      string             `json:"nonce,omitempty"`
	Verifiable bool               `json:"verifiable"`
	Metrics    map[string]float64 `json:"metrics,omitempty"`
	Message    string             `json:"message,omitempty"`
	Evidence   map[string]any     `json:"evidence,omitempty"`
	// Payment is the x402 402 body when the provider wants paying, so a
	// caller learns the price from the answer rather than from a document.
	Payment *payment.PaymentRequired `json:"payment_required,omitempty"`
	// Paid names the settlement that let this run, so the caller holds a
	// transaction id it can point at.
	Paid *paidView `json:"paid,omitempty"`
	// latencyMS is how long the invocation took; the evidence of a discard
	// capability keeps it (CUX §2.13). Not part of the deliverable.
	latencyMS int64
}

// paidView is the settlement, as the payer sees it in the result.
//
// Receipt is the hub's own signed statement that the credit moved, passed
// through untouched. Without it the payer has a transaction string it
// cannot check — it would be taking the provider's word that the provider
// was paid, which is precisely the word least worth taking. With it, the
// payer can verify against the hub's key history, and so can a stranger
// handed nothing but the receipt.
type paidView struct {
	Transaction string `json:"transaction"`
	Amount      string `json:"amount"`
	Network     string `json:"network"`
	Receipt     string `json:"receipt,omitempty"` // base64 CoreDet-CBOR payment.Receipt
}

// provenanceOf renders an effect's evidence for every surface that
// carries it, with the provider package's one function (provider.Provenance):
// evidence that differs depending on who reads it is worse than no
// evidence, and two field lists that must stay identical are two field
// lists that will not.
func provenanceOf(e *effect.Evidence) map[string]any { return provider.Provenance(e) }

// tryCapability resolves and executes a capability call, answering with the
// effect + signed receipt.
func (d *Daemon) tryCapability(ctx context.Context, interactionID, capID string, args map[string]any) bool {
	return d.tryCapabilityPaid(ctx, interactionID, capID, args, nil)
}

// tryCapabilityPaid is tryCapability with the payment the requester
// submitted on the task after its quote (payment-submitted), if any.
//
// It returns false, having recorded nothing, when the daemon is stopping:
// a call not started, or one whose failure is the stop's rather than its
// own, is left open for the next process (SI-10; see cutOffByStop).
func (d *Daemon) tryCapabilityPaid(ctx context.Context, interactionID, capID string, args map[string]any, paymentRaw []byte) bool {
	if d.providers == nil {
		return false
	}
	if d.ctx.Err() != nil {
		return false
	}
	ix, err := d.ix.Get(interactionID)
	if err != nil {
		d.logger().Printf("anet: capability %s: load interaction: %v", capID, err)
		return false
	}
	if ix.IsTerminal() {
		// Canceled (or otherwise ended) before execution started.
		return true
	}
	p, ok := d.providers.Resolve(capID)
	if !ok {
		// A capability this node has no provider for is answered, not
		// handed to auto-reply. Capability interactions never reach the
		// auto-reply loop (A2A-DESIGN §6), so without an answer the task
		// would stay open with no error and no effect status, and the
		// requester could not tell "does not serve it" from "is down".
		res := capabilityResult{
			Capability: capID,
			Status:     string(effect.Unavailable),
			Message:    "this node does not serve " + capID,
		}
		d.deliverCapabilityResult(ctx, interactionID, capID, ix, res, nil, resultOpts{reason: "capability_not_served"})
		return true
	}
	res := capabilityResult{Capability: capID}

	// Priced work is answered with a price, not attempted and refused
	// (A2A-DESIGN §8.3): the task waits in input-required with the quote,
	// and the payment arrives on the same task.
	//
	// The settle happens before the work. Settling after would mean doing
	// the work and then finding out we cannot be paid; settling before
	// means a payer whose work then fails has paid for a failure, and is
	// shown the receipt with the failure. The second is the one the
	// evidence model can speak about.
	if price, priced := priceOfCapability(p, capID); priced {
		payer := d.payer()
		if payer == nil {
			// Priced work on a build that cannot charge. Refused, not
			// done: "I cannot take your money, so I will not do it" is
			// true, and doing it anyway is a decision nobody made.
			res.Status = string(effect.Unavailable)
			// What the caller is told says nothing of how this build is made.
			res.Message = "this node cannot take payment now, so the paid capability was not run"
			d.deliverCapabilityResult(ctx, interactionID, capID, ix, res, nil, resultOpts{reason: "payments_unavailable"})
			return true
		}
		if d.refuseUnboundPriced(ctx, ix, capID) {
			return true
		}
		switch {
		case ix.PayState == interactions.PayCompleted:
			// Settled: by the retry loop, or before a redelivery.
		case len(paymentRaw) == 0:
			return d.quoteCapability(ctx, ix, capID, price)
		default:
			if !d.takePayment(ctx, ix, capID, price, paymentRaw) {
				return true
			}
			cur, err := d.ix.Get(interactionID)
			if err != nil || cur.IsTerminal() {
				return true
			}
			ix = cur
		}
		res.Paid = paidViewOf(ix)
	}

	// The call's files, held in memory since the delegation was admitted.
	// A call that names files and has none here lost them with a restart:
	// it is not run on what is left (CUX-F13 item 5).
	files := d.callFilesOf(interactionID)
	if declaresFiles(args) {
		if len(files) == 0 {
			d.reportInterrupted(ix, capID)
			return true
		}
		if !d.capAcceptsFiles(capID) {
			res.Status = string(effect.Unavailable)
			d.deliverCapabilityResult(ctx, interactionID, capID, ix, res, nil, resultOpts{reason: admitFilesCount})
			return true
		}
	}
	started := time.Now()
	eff, err := p.Invoke(ctx, provider.Call{Capability: capID, Args: args, CallID: interactionID,
		CallerAID: ix.PeerAID, Via: provider.ViaRelay, Files: files})
	res.latencyMS = time.Since(started).Milliseconds()
	if d.cutOffByStop(err, eff) {
		d.logger().Printf("anet: %s: %s was cut off by the daemon stopping; no result recorded", interactionID, capID)
		return false
	}
	var opts resultOpts
	var refused *provider.RefusalError
	switch unknown, isUnknown := provider.OutcomeOf(err); {
	case errors.As(err, &refused):
		// The far side refused the call, or failed it with nothing to
		// report, and the provider named why in the user's words (LEC CC-4).
		// The task ends as that reason's row says, and the requester is sent
		// the code, no message: its own node renders the sentence. What the
		// far side said (ANetLink's C1 code, the socket it could not reach)
		// stays in this log.
		d.logger().Printf("anet: %q: %q: %v", interactionID, capID, err)
		res.Status, opts = providerRefusalOutcome(refused)
	case isUnknown:
		// Sent, and the answer lost — or the call's deadline passed while
		// it ran, whatever the provider: whether the effect happened is not
		// known. failed + UNVERIFIED, as for a call a restart interrupted
		// (§4.3) — not UNAVAILABLE, which would tell the requester that
		// nothing was attempted and that trying again is safe, nor FAILED,
		// which says the effect did not happen.
		res.Status, res.Message = string(effect.Unverified), provider.OutcomeMessage(err, unknown)
		res.Evidence = provenanceOf(eff.Evidence)
		opts = resultOpts{state: interactions.StateFailed, reason: unknown.Reason}
	case err != nil:
		res.Status, res.Message = "FAILED", err.Error()
	default:
		res.Status, res.Verifiable, res.Message = string(eff.Status), eff.Verifiable(), eff.Message
		res.Evidence = provenanceOf(eff.Evidence)
		if eff.Record != nil {
			res.Metrics = eff.Record.Metrics
		}
	}
	return d.deliverCapabilityResult(ctx, interactionID, capID, ix, res, eff.Evidence, opts)
}

// providerRefusalOutcome is refusalOutcome for a provider's refusal, which may
// also carry a code of the far side's own (CUX-F22: repeated as it is when it
// has the form of CORE-K19 and the reason table has no row for it; the task
// then ends failed) and a wait (anet.retry_after_ms).
func providerRefusalOutcome(r *provider.RefusalError) (string, resultOpts) {
	status, opts := refusalOutcome(r.Reason)
	if _, known := a2ashape.Lookup(r.Reason); !known && r.Verbatim && reasonCodeRe.MatchString(r.Reason) {
		status, opts = string(effect.Failed), resultOpts{state: interactions.StateFailed, reason: r.Reason}
	}
	if r.RetryAfterS > 0 && opts.state != interactions.StateFailed {
		opts.retryAfterMS = int64(r.RetryAfterS) * 1000
	}
	return status, opts
}

// refusalOutcome is how a provider's refusal ends the task: the effect
// status the result carries, and its options, as the reason's row of the
// reason table says. A row of class R (the far side certainly did not run
// the call) ends it rejected, effect UNAVAILABLE (failed once a payment has
// settled, stateForEffect); a row of class F ends it failed with the row's
// effect. A reason with neither is backend_failed.
func refusalOutcome(reason string) (string, resultOpts) {
	row, ok := a2ashape.Lookup(reason)
	switch {
	case ok && row.Class&a2ashape.ClassR != 0 && row.A2A.Effect == string(effect.Unavailable):
		return row.A2A.Effect, resultOpts{reason: reason}
	case ok && row.Class&a2ashape.ClassF != 0 && row.A2A.Effect != "":
		return row.A2A.Effect, resultOpts{state: interactions.StateFailed, reason: reason}
	case reason != reasonBackendFailed:
		return refusalOutcome(reasonBackendFailed)
	}
	return string(effect.Unverified), resultOpts{state: interactions.StateFailed, reason: reasonBackendFailed}
}

// reasonBackendFailed is the reason of a provider whose far side failed
// without a reason this node can repeat.
const reasonBackendFailed = "backend_failed"

// refuseUnboundPriced answers a priced call whose TaskDoc carries no task
// nonce, and reports whether it did. The payment's binding is
// PayBind(ix, anet.nonce) (§2 X4); such a call is rejected with
// task_nonce_required rather than quoted, so the two sides never disagree
// over what an empty nonce binds (an internal note item). A task whose payment flow
// already began (an older row) is left alone.
func (d *Daemon) refuseUnboundPriced(ctx context.Context, ix *interactions.Interaction, capID string) bool {
	if ix.TaskNonce != "" || ix.PayState != interactions.PayNone {
		return false
	}
	res := capabilityResult{Capability: capID, Status: string(effect.Unavailable),
		Message: "a priced call must carry the task nonce (TaskDoc context " + NonceContextKey +
			") its payment is bound to"}
	d.deliverCapabilityResult(ctx, ix.ID, capID, ix, res, nil,
		resultOpts{state: interactions.StateRejected, reason: x402a2a.ReasonTaskNonceRequired})
	return true
}

// stateForEffect maps a capability effect status to the task state and
// the metadata the result carries (A2A-DESIGN §4.3). The effect status is
// carried as anet.effect_status in every case: a completed task does not
// mean the effect was verified (SI-6).
//
//	OK, UNVERIFIED       completed
//	FAILED               failed
//	UNAVAILABLE          rejected (failed once a payment has settled)
//	PAYMENT_REQUIRED     input-required
func stateForEffect(status string, paid bool) (interactions.State, map[string]any) {
	meta := map[string]any{"anet.effect_status": status}
	var st interactions.State
	switch effect.Status(status) {
	case effect.OK, effect.Unverified:
		st = interactions.StateCompleted
	case effect.Unavailable:
		st = interactions.StateRejected
		if paid {
			st = interactions.StateFailed
		}
	case effect.PaymentRequired:
		st = interactions.StateInputRequired
	default:
		st = interactions.StateFailed
	}
	meta["anet.state"] = string(st)
	return st, meta
}

// resultOpts adjusts how a capability result is recorded.
type resultOpts struct {
	// state overrides the state stateForEffect derives.
	state interactions.State
	// reason is carried as anet.reason.
	reason string
	// retryAfterMS is carried as anet.retry_after_ms (a temporary refusal).
	retryAfterMS int64
}

// deliverCapabilityResult signs, stores, records and delivers one answer.
//
// Not used for a quote: a price is a status on the open task
// (quoteCapability), never a result, because a receipted result ends the
// task and the payment arrives on the same task (A2A-DESIGN §8.3). The
// result, its receipt, the state it maps to and the queued delivery commit
// together; the result goes through the retry queue, so a relay failure is
// retried rather than lost. The write is guarded: a task that reached a
// terminal state first (a cancel) is not given a result or a receipt.
func (d *Daemon) deliverCapabilityResult(_ context.Context, interactionID, capID string,
	ix *interactions.Interaction, res capabilityResult, prov *effect.Evidence, opts resultOpts) bool {
	// Sealing and sending run under the daemon's context, not the
	// invocation's: a call stopped by a cancel or by its deadline still has
	// a result to deliver, and its own context is already done.
	ctx, cancel := context.WithTimeout(d.ctx, hubCallTimeout)
	defer cancel()
	if res.Capability == "" {
		res.Capability = capID
	}
	res.Nonce = ix.TaskNonce
	if res.Nonce == "" {
		res.Nonce, _ = newTaskNonce()
	}
	// The payment columns as they stand now: a settlement may have landed
	// since the caller read the row.
	if cur, err := d.ix.Get(interactionID); err == nil {
		ix = cur
	}
	paid := ix.PayState == interactions.PayCompleted
	state, meta := stateForEffect(res.Status, paid)
	paymentResultMeta(ix, meta)
	if opts.state != "" {
		state = opts.state
		meta["anet.state"] = string(state)
	}
	if opts.reason != "" {
		meta["anet.reason"] = opts.reason
	}
	if opts.retryAfterMS > 0 {
		meta["anet.retry_after_ms"] = opts.retryAfterMS
	}
	deliverable, err := json.Marshal(res)
	if err != nil {
		return false
	}
	resultCID, err := anetcid.Sum(deliverable)
	if err != nil {
		return false
	}
	receiptBytes, err := d.signReceipt(ix, resultCID)
	if err != nil {
		d.logger().Printf("anet: capability %s: sign receipt: %v", capID, err)
		return false
	}
	// The key that signed the receipt travels in the sealed envelope (inner
	// key 10), so the requester can check what it accepts.
	status := delegation.StatusDone
	if state == interactions.StateFailed || state == interactions.StateRejected {
		status = delegation.StatusFailed
	}
	metaBytes, _ := json.Marshal(meta)
	payload, err := (&delegation.ResultResp{Status: status, Deliverable: deliverable,
		Receipt: receiptBytes, Metadata: metaBytes}).Marshal()
	if err != nil {
		return false
	}
	// A discard capability's call leaves nothing of its input or result
	// behind: the terminal write clears the args and the result, and no
	// message holds the answer (CUX-F13 item 3).
	discard := d.discardCall(ix, capID)
	var seq int64
	// The deliverable is the result, the answer's message and part of the
	// ResultResp: stored once (connectivity v2 4.4.5 item 10).
	id, err := d.queueSendAs(ctx, wireSend{to: ix.PeerAID, typ: seal.TypeResult, ix: interactionID, body: payload,
		parts: [][]byte{deliverable}}, func(tx *interactions.Tx) error {
		// Signed with this node's own key a few lines up, so there is
		// nothing to take on trust.
		if err := tx.Finish(interactionID, interactions.Finish{State: state, Result: deliverable,
			ResultCID: resultCID, Receipt: receiptBytes, Verified: interactions.VerificationVerified,
			Meta: metaBytes, Scrub: discard && state.IsTerminal()}, interactions.CauseProviderEnd.When(state)); err != nil {
			return err
		}
		if discard {
			return nil
		}
		var err error
		seq, err = tx.AddMessage(interactionID, d.AID(), interactions.MsgText, string(deliverable))
		return err
	})
	if state.IsTerminal() {
		d.dropCallFiles(interactionID)
	}
	if errors.Is(err, interactions.ErrTerminal) {
		d.logger().Printf("anet: capability %s: %s ended before its result; no result or receipt recorded", capID, interactionID)
		return true
	}
	if err != nil {
		d.logger().Printf("anet: capability %s: store result: %v", capID, err)
		return false
	}
	// The chain records the provenance, not just the outcome — the same
	// provenance the requester was sent, from the same value, so the two
	// accounts of one effect cannot disagree.
	ev := map[string]any{
		"interaction_id": interactionID, "capability": capID, "caller_aid": ix.PeerAID,
		"status": res.Status, "verifiable": res.Verifiable, "metrics": res.Metrics,
		"result_cid": resultCID, "state": string(state),
	}
	// Only how the effect was checked is kept, not what it produced
	// (evidence_mode.go).
	if prov := d.effectEvidence(ix, res.Evidence); prov != nil {
		ev["evidence"] = prov
	}
	if discard {
		// A discard capability keeps the outcome and the two CIDs, and how
		// long it took (CUX §2.13).
		ev = map[string]any{
			"interaction_id": interactionID, "capability": capID, "caller_aid": ix.PeerAID,
			"status": res.Status, "latency_ms": res.latencyMS, "request_cid": ix.RequestCID,
			"result_cid": resultCID, "state": string(state),
		}
	}
	if _, lerr := d.ledger.Append(EvCapabilityEffect, ev); lerr != nil {
		d.logger().Printf("anet: capability %s: evidence ledger: %v", capID, lerr)
	}
	if !discard {
		d.publishMessage(interactionID, seq, interactions.MsgText)
	}
	d.publishResult(interactionID)
	if err := d.deliverQueued(ctx, id); err != nil {
		d.logger().Printf("anet: capability %s: result for %s queued for delivery: %v", capID, interactionID, err)
	}
	return true
}

// discardCall reports whether the capability call of ix leaves nothing of
// its input or result behind (CUX-F13): the capability is configured
// discard, and the call is one a stranger could make (trust public_cap,
// which every discard call is: it is never held). A call of a capability
// since removed from the list is read from its own request: one that
// carried files is scrubbed too, so that removing the setting does not
// leave what it was there to keep off the disk.
func (d *Daemon) discardCall(ix *interactions.Interaction, capID string) bool {
	if ix.Trust != interactions.TrustPublicCap {
		return false
	}
	if pc, ok := d.config().inbound().publicCapability(capID); ok {
		return pc.Discard
	}
	_, args := storedCall(ix)
	return declaresFiles(args)
}

// filesLost reports whether the call of ix named files and was cut off
// before it answered: the bytes were in memory only, so it cannot be run
// again (CUX-F13 item 5).
func filesLost(ix *interactions.Interaction) bool {
	if !ix.IsCapability || ix.IsTerminal() || len(ix.Receipt) > 0 {
		return false
	}
	switch ix.PayState {
	case interactions.PayNone, interactions.PayCompleted:
	default:
		return false
	}
	_, args := storedCall(ix)
	return declaresFiles(args)
}

// recoverInterrupted runs at start (A2A-DESIGN §3.6, startup recovery): an
// inbound capability call the previous process left open with no result is
// dealt with before any mail is read (leftoverAction).
//
//   - A long call, working or only recorded (the process stopped between
//     committing the delegation and marking it working), is set failed,
//     with effect UNVERIFIED and anet.reason=interrupted, and the
//     requester is told through the retry queue. Whether the effect
//     happened is not known; the result says so rather than guessing
//     either way. Long calls are not run twice (at-most-once).
//   - A short call that was working is run again (at-least-once, §3.6
//     step 10). One whose payment was taken has no redelivery to bring it
//     back: its delegation and its payment were acknowledged. Nor has one
//     that arrived over a direct transport: it was acknowledged at its
//     step-10 commit and recorded working then (an internal note item).
//   - A short call only recorded is left for the redelivery of its
//     delegation, which was not acknowledged and runs it again; an
//     approved one, whose delegation was acknowledged when it was held,
//     is run again here.
//   - A call waiting on a payment (quoted, submitted, or received and not
//     taken) is the payment flow's (startPayments, §8.3).
//   - Unpaid work for a peer now on the deny list is not run again: the
//     revocation sweep cancels it (§5.1). Paid work is (an internal note item). Nor is
//     unpaid work accepted because its peer was on the allow list
//     (trust=peer) once the peer is off it: revocation reaches existing
//     interactions, as it does a redelivery of the same call (§5.1,
//     authorizeRedelivery) [redteam:F7].
//
// Short or long is the provider's answer, so it is read from the registry,
// which the modules have filled by now. A recorded call whose provider is
// not there cannot be told apart and is left (a redelivery decides); a
// working one is reported interrupted.
func (d *Daemon) recoverInterrupted() {
	list, err := d.ix.ListAll(interactions.ListFilter{Role: interactions.RoleInbound,
		States: []interactions.State{interactions.StateSubmitted, interactions.StateWorking}})
	if err != nil {
		d.logger().Printf("anet: startup recovery: %v", err)
		return
	}
	ps := d.readPeers()
	for _, ix := range list {
		if !ix.IsCapability || len(ix.Receipt) > 0 {
			continue
		}
		if _, running := d.running.Load(ix.ID); running {
			// Running in this process, so not a leftover. Nothing is
			// delivered before recovery (awaitReady), but a call already
			// running is never the previous process's to report
			// ([redteam:F30]).
			continue
		}
		capID, args := storedCall(ix)
		act := d.leftoverAction(ix, capID)
		if filesLost(ix) && (ix.State == interactions.StateSubmitted || ix.State == interactions.StateWorking) {
			// The files were held in memory: not run again, whatever the
			// provider's bound (CUX-F13 item 5).
			act = leftoverInterrupted
		}
		switch act {
		case leftoverRerun:
			if ix.PayState != interactions.PayCompleted {
				if ps.denied(ix.PeerAID) {
					d.logger().Printf("anet: %s: %s was cut off by a restart; its peer is denied, so it is not run again", ix.ID, capID)
					continue
				}
				if ix.Trust == interactions.TrustPeer && !ps.allowed(ix.PeerAID) {
					d.logger().Printf("anet: %s: %s was cut off by a restart; its peer is no longer allowed, so it is not run again", ix.ID, capID)
					continue
				}
			}
			ix, capID, args := ix, capID, args
			d.logger().Printf("anet: %s: %s was cut off by a restart; running it again", ix.ID, capID)
			d.goBackground(func() { d.runCapabilityCall(ix.ID, capID, args, nil) })
		case leftoverInterrupted:
			d.reportInterrupted(ix, capID)
		}
	}
}

// reportInterrupted answers a long capability call that stopped, or never
// started, in an earlier process: failed, effect UNVERIFIED,
// anet.reason=interrupted, through the retry queue.
func (d *Daemon) reportInterrupted(ix *interactions.Interaction, capID string) {
	ctx, cancel := context.WithTimeout(d.ctx, hubCallTimeout)
	defer cancel()
	d.deliverCapabilityResult(ctx, ix.ID, capID, ix, capabilityResult{
		Capability: capID,
		Status:     string(effect.Unverified),
		Message:    "the provider stopped while this call was running; whether its effect happened is not known",
	}, nil, resultOpts{state: interactions.StateFailed, reason: "interrupted"})
	d.logger().Printf("anet: %s: %s was interrupted by a restart; reported as failed, effect unverified", ix.ID, capID)
}

// decodeTaskDoc decodes stored TaskDoc bytes (the request of an
// interaction). The signature is not checked here; it was checked when the
// delegation was accepted.
func decodeTaskDoc(b []byte) (*tsir.TaskDoc, error) {
	var td tsir.TaskDoc
	if err := coredet.Unmarshal(b, &td); err != nil {
		return nil, err
	}
	return &td, nil
}

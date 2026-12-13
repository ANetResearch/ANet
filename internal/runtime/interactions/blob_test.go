package interactions_test

// blob_test.go: one stored copy of each payload per node (connectivity v2 4.4.5 items 8-12,
// schema 5). A delegation's payload is held once on the sender and once on the receiver, a state
// or status update of a task with a 4 MiB payload writes at most 64 KiB, an item goes with its last
// reference in the same transaction, a held delegation's items pass to the task its approval
// makes, and a read refuses an item that does not match its digest.

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ANetResearch/ANetCore/coredet"

	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// itemStats returns the number of task ix's payload items and the sum of their stored lengths.
func itemStats(t *testing.T, db *sql.DB, ix string) (n int, size int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(length(data)), 0) FROM ix_blob WHERE ix=?`, ix).Scan(&n, &size); err != nil {
		t.Fatal(err)
	}
	return n, size
}

// payloadText is n bytes of JSON-safe text that no shorter run repeats.
func payloadText(n int, seed byte) []byte {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, n)
	x := uint32(seed) + 1
	for i := range out {
		x = x*1664525 + 1013904223
		out[i] = alphabet[(x>>24)%uint32(len(alphabet))]
	}
	return out
}

// delegation is a capability call as the requester builds it: the args JSON, the signed TaskDoc
// that carries it (a CBOR text string), the one attachment and the DelegateReq that carries the
// TaskDoc and the attachment (CBOR byte strings).
type delegation struct {
	goal              string
	args, doc, att    []byte
	delegate, message []byte
}

func newDelegation(t *testing.T, argsSize, attSize int) delegation {
	t.Helper()
	d := delegation{goal: "invoke capability cap.sink"}
	d.args = append(append([]byte(`{"data":"`), payloadText(argsSize, 1)...), `"}`...)
	d.att = payloadText(attSize, 2)
	var err error
	if d.doc, err = coredet.Marshal(map[uint64]any{1: d.goal, 2: string(d.args), 3: []byte("a signature of 64 bytes or so")}); err != nil {
		t.Fatal(err)
	}
	if d.delegate, err = coredet.Marshal(map[uint64]any{1: d.doc, 2: []any{map[uint64]any{1: "a.bin", 2: d.att}}, 3: "ix"}); err != nil {
		t.Fatal(err)
	}
	d.message = append([]byte(d.goal+" args="), d.args...)
	return d
}

// send records d as the requester's daemon does, in one transaction: the args named, the task, its
// first message, its attachment and its outbox row.
func (d delegation) send(t *testing.T, s *interactions.Store, ix string) int64 {
	t.Helper()
	var id int64
	it := interactions.OutboxItem{IX: ix, ToAID: "provider", Type: "anet.delegate/1", Body: d.delegate}
	fillOutboxItem(&it)
	if err := s.Update(func(tx *interactions.Tx) error {
		tx.NameParts(ix, d.args)
		if err := tx.Create(interactions.New{ID: ix, Role: interactions.RoleOutbound, PeerAID: "provider", Goal: d.goal,
			RequestDoc: d.doc, IsCapability: true}); err != nil {
			return err
		}
		seq, _, err := tx.AddMessageRecord(interactions.MessageRecord{InteractionID: ix, SenderAID: "me",
			Kind: interactions.MsgText, Body: string(d.message), MsgID: "m1"})
		if err != nil {
			return err
		}
		if err := tx.AddAttachment(ix, seq, interactions.Attachment{Name: "a.bin", Mime: "application/octet-stream",
			Size: int64(len(d.att)), CID: "cid-a", Data: d.att}); err != nil {
			return err
		}
		id, _, err = tx.EnqueueOutbox(it)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// receive records d as the provider's daemon does: the task with the TaskDoc, the goal as its first
// message and the attachment, in one transaction.
func (d delegation) receive(t *testing.T, s *interactions.Store, ix string) {
	t.Helper()
	if err := s.Update(func(tx *interactions.Tx) error {
		if err := tx.Create(interactions.New{ID: ix, Role: interactions.RoleInbound, PeerAID: "requester", Goal: d.goal,
			RequestDoc: d.doc, IsCapability: true}); err != nil {
			return err
		}
		seq, _, err := tx.AddMessageRecord(interactions.MessageRecord{InteractionID: ix, SenderAID: "requester",
			Kind: interactions.MsgText, Body: d.goal, MsgID: "m1"})
		if err != nil {
			return err
		}
		return tx.AddAttachment(ix, seq, interactions.Attachment{Name: "a.bin", Mime: "application/octet-stream",
			Size: int64(len(d.att)), CID: "cid-a", Data: d.att})
	}); err != nil {
		t.Fatal(err)
	}
}

// check reads every value of d's task ix back.
func (d delegation) check(t *testing.T, s *interactions.Store, ix string, sender bool, outboxID int64) {
	t.Helper()
	ixr, err := s.Get(ix)
	if err != nil || ixr.Goal != d.goal || !bytes.Equal(ixr.RequestDoc, d.doc) {
		t.Fatalf("%s: Get: goal %q, request_doc %d bytes (%v)", ix, ixr.Goal, len(ixr.RequestDoc), err)
	}
	msgs, err := s.Messages(ix)
	want := d.goal
	if sender {
		want = string(d.message)
	}
	if err != nil || len(msgs) != 1 || msgs[0].Body != want {
		t.Fatalf("%s: Messages: %d (%v)", ix, len(msgs), err)
	}
	a, err := s.AttachmentData(ix, "cid-a")
	if err != nil || !bytes.Equal(a.Data, d.att) {
		t.Fatalf("%s: AttachmentData: %v", ix, err)
	}
	if outboxID != 0 {
		body, _, err := s.OutboxContent(outboxID)
		if err != nil || !bytes.Equal(body, d.delegate) {
			t.Fatalf("%s: OutboxContent: %d bytes (%v)", ix, len(body), err)
		}
	}
}

// Connectivity v2 4.4.5 acceptance: after a 4 MiB delegation with one attachment, the sum of
// ix_blob.data of the task is at most the payload plus 64 KiB on the sender (whose args travel in
// the TaskDoc, the first message and the outbox body) and on the receiver; the sealed envelope in
// outbox_blob is the one other copy, while the row is queued.
func TestEachSideHoldsThePayloadOnce(t *testing.T) {
	const slack = 64 << 10
	d := newDelegation(t, 4<<20, 256<<10)
	payload := int64(len(d.args) + len(d.att))

	dir := t.TempDir()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := d.send(t, s, "ix_send")
	db := rawDB(t, dir)
	n, size := itemStats(t, db, "ix_send")
	t.Logf("sender: %d items, %d bytes for a payload of %d", n, size, payload)
	if size > payload+slack {
		t.Fatalf("the sender stores %d bytes of items for a payload of %d", size, payload)
	}
	d.check(t, s, "ix_send", true, id)
	sealEnvelope(t, s, id, "ack", bytes.Repeat([]byte{7}, len(d.delegate)+1024))
	// The confirmation takes the row, its envelope and the outbox body's item; the task keeps its
	// items, whose sum does not grow.
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeleteOutboxRow(id); return err }); err != nil {
		t.Fatal(err)
	}
	n2, size2 := itemStats(t, db, "ix_send")
	if n2 != n-1 || size2 > size {
		t.Fatalf("after the confirmation: %d items (%d before), %d bytes (%d before)", n2, n, size2, size)
	}
	var parts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox_blob`).Scan(&parts); err != nil || parts != 0 {
		t.Fatalf("%d envelopes left (%v)", parts, err)
	}
	d.check(t, s, "ix_send", true, 0)

	rdir := t.TempDir()
	r, err := interactions.Open(rdir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	d.receive(t, r, "ix_recv")
	n, size = itemStats(t, rawDB(t, rdir), "ix_recv")
	t.Logf("receiver: %d items, %d bytes", n, size)
	if size > payload+slack {
		t.Fatalf("the receiver stores %d bytes of items for a payload of %d", size, payload)
	}
	d.check(t, r, "ix_recv", false, 0)
}

// A natural-language delegation: the goal is the payload, carried twice in the TaskDoc, once as the
// first message and inside the outbox body. It is stored once.
func TestALargeGoalIsStoredOnce(t *testing.T) {
	s, dir := openDir(t)
	goal := string(payloadText(1<<20, 3))
	doc, err := coredet.Marshal(map[uint64]any{1: goal, 2: goal, 3: "sig"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := coredet.Marshal(map[uint64]any{1: doc, 3: "ix"})
	if err != nil {
		t.Fatal(err)
	}
	it := interactions.OutboxItem{IX: "ix", ToAID: "provider", Type: "anet.delegate/1", Body: body}
	fillOutboxItem(&it)
	var id int64
	if err := s.Update(func(tx *interactions.Tx) error {
		if err := tx.Create(interactions.New{ID: "ix", Role: interactions.RoleOutbound, PeerAID: "provider", Goal: goal,
			RequestDoc: doc}); err != nil {
			return err
		}
		if _, _, err := tx.AddMessageRecord(interactions.MessageRecord{InteractionID: "ix", SenderAID: "me",
			Kind: interactions.MsgText, Body: goal}); err != nil {
			return err
		}
		var err error
		id, _, err = tx.EnqueueOutbox(it)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, size := itemStats(t, rawDB(t, dir), "ix"); size > int64(len(goal))+64<<10 {
		t.Fatalf("%d bytes of items for a goal of %d", size, len(goal))
	}
	got, err := s.Get("ix")
	if err != nil || got.Goal != goal || !bytes.Equal(got.RequestDoc, doc) {
		t.Fatalf("Get: %v", err)
	}
	if b, _, err := s.OutboxContent(id); err != nil || !bytes.Equal(b, body) {
		t.Fatalf("OutboxContent: %v", err)
	}
}

func openDir(t *testing.T) (*interactions.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// Connectivity v2 4.4.5 acceptance: a status or state update of a task with a 4 MiB payload — its
// interaction row, its message row — writes at most 64 KiB to the database and its log.
func TestATaskUpdateWritesAtMost64KiB(t *testing.T) {
	const limit = 64 << 10
	s, dir := openDir(t)
	d := newDelegation(t, 4<<20, 64<<10)
	d.send(t, s, "ix")
	steps := []struct {
		name string
		fn   func(tx *interactions.Tx) error
	}{
		{"state working", func(tx *interactions.Tx) error {
			_, err := tx.SetState("ix", interactions.StateWorking, interactions.CauseNotTerminal)
			return err
		}},
		{"message metadata", func(tx *interactions.Tx) error {
			return tx.MergeMessageMetaByID("ix", "m1", map[string]any{"anet.delivery": "confirmed"})
		}},
		{"a short message", func(tx *interactions.Tx) error {
			_, _, err := tx.AddMessageRecord(interactions.MessageRecord{InteractionID: "ix", SenderAID: "provider",
				Kind: interactions.MsgStatus, Body: "working on it"})
			return err
		}},
		{"updated_at", func(tx *interactions.Tx) error { return tx.TouchUpdatedAt("ix", "2026-12-13T00:00:00Z") }},
		{"a quote", func(tx *interactions.Tx) error {
			return tx.Finish("ix", interactions.Finish{State: interactions.StateInputRequired, Result: []byte("a quote"),
				Verified: interactions.VerificationUnknown, Meta: []byte(`{"x402":1}`)}, interactions.CauseNotTerminal)
		}},
		{"completed", func(tx *interactions.Tx) error {
			return tx.Finish("ix", interactions.Finish{State: interactions.StateCompleted, Result: []byte("done"),
				ResultCID: "cid-r", Receipt: []byte("receipt"), Verified: interactions.VerificationVerified},
				interactions.CausePeerEnded)
		}},
	}
	for _, st := range steps {
		if err := s.CheckpointTruncate(); err != nil {
			t.Fatal(err)
		}
		if n := walBytes(t, dir); n != 0 {
			t.Fatalf("%s: the log holds %d bytes before the update", st.name, n)
		}
		if err := s.Update(st.fn); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if n := walBytes(t, dir); n > limit {
			t.Errorf("%s wrote %d bytes, more than %d", st.name, n, limit)
		} else {
			t.Logf("%s: %d bytes", st.name, n)
		}
	}
	got, err := s.Get("ix")
	if err != nil || !bytes.Equal(got.RequestDoc, d.doc) || string(got.Result) != "done" {
		t.Fatalf("after the updates: %v", err)
	}
}

// itemRefs returns the count of every item of task ix, by id.
func itemRefs(t *testing.T, db *sql.DB, ix string) map[int64]int64 {
	t.Helper()
	rows, err := db.Query(`SELECT id, refs FROM ix_blob WHERE ix=?`, ix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, refs int64
		if err := rows.Scan(&id, &refs); err != nil {
			t.Fatal(err)
		}
		out[id] = refs
	}
	return out
}

// countRefs is the number of references to each item of task ix that the rows and the segment lists
// hold, read through the store: it must equal the stored counts.
func checkCounts(t *testing.T, s *interactions.Store, db *sql.DB, ix string) {
	t.Helper()
	got := itemRefs(t, db, ix)
	want, err := s.ItemReferences(ix)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: stored counts %v, references %v", ix, got, want)
	}
	for id, n := range got {
		if n <= 0 {
			t.Fatalf("%s: item %d is stored with %d references", ix, id, n)
		}
	}
}

// Connectivity v2 4.4.5 items 11 and 12: a count changes in the transaction that adds or removes a
// reference, and an item at 0 is deleted in it, with the references its segment list holds: the
// outbox body at the confirmation, a result replaced, a scrub's request document and result, and
// every item with the task's data key.
func TestAnItemGoesWithItsLastReference(t *testing.T) {
	s, dir := openDir(t)
	db := rawDB(t, dir)
	d := newDelegation(t, 64<<10, 8<<10)
	id := d.send(t, s, "ix")
	checkCounts(t, s, db, "ix")
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeleteOutboxRow(id); return err }); err != nil {
		t.Fatal(err)
	}
	checkCounts(t, s, db, "ix")
	quote := payloadText(16<<10, 4)
	if err := s.Finish("ix", interactions.Finish{State: interactions.StateInputRequired, Result: quote,
		Verified: interactions.VerificationUnknown}, interactions.CauseNotTerminal); err != nil {
		t.Fatal(err)
	}
	before, _ := itemStats(t, db, "ix")
	if err := s.Finish("ix", interactions.Finish{State: interactions.StateCompleted, Result: payloadText(16<<10, 5),
		Verified: interactions.VerificationUnknown, Scrub: false}, interactions.CausePeerEnded); err != nil {
		t.Fatal(err)
	}
	if after, _ := itemStats(t, db, "ix"); after != before {
		t.Fatalf("a replaced result left %d items, %d before", after, before)
	}
	checkCounts(t, s, db, "ix")

	// A scrub releases the request document and the result: the TaskDoc goes, and the args with
	// it only when nothing else names them (the first message still does).
	d.send(t, s, "ix_scrub")
	if err := s.Finish("ix_scrub", interactions.Finish{State: interactions.StateCompleted, Result: payloadText(4<<10, 6),
		Verified: interactions.VerificationUnknown, Scrub: true}, interactions.CausePeerEnded); err != nil {
		t.Fatal(err)
	}
	checkCounts(t, s, db, "ix_scrub")
	if got, err := s.Get("ix_scrub"); err != nil || got.RequestDoc != nil || got.Result != nil {
		t.Fatalf("after the scrub: %v", err)
	}
	if msgs, err := s.Messages("ix_scrub"); err != nil || msgs[0].Body != string(d.message) {
		t.Fatalf("the first message after the scrub: %v", err)
	}

	// The data key's deletion takes every item of the task (FS-L8).
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeleteDEK("ix"); return err }); err != nil {
		t.Fatal(err)
	}
	if n, _ := itemStats(t, db, "ix"); n != 0 {
		t.Fatalf("%d items left without their data key", n)
	}
	if _, err := s.Get("ix"); !errors.Is(err, interactions.ErrContentGone) {
		t.Fatalf("Get without the key: %v", err)
	}
}

// Connectivity v2 4.4.5 item 10: a held delegation references the TaskDoc named with it, its
// approval's task takes the TaskDoc's item over (the same item, not a copy), and the held
// delegation's own item goes; a follow-up list replaced is freed; a refusal takes every item.
func TestAHeldDelegationPassesItsItemsToItsTask(t *testing.T) {
	s, dir := openDir(t)
	db := rawDB(t, dir)
	d := newDelegation(t, 256<<10, 0)
	hold := func(ix string) {
		if err := s.Update(func(tx *interactions.Tx) error {
			tx.NameParts(ix, d.doc)
			return tx.PutPending(interactions.PendingItem{IX: ix, FromAID: "requester", ArrivedAt: 1, Delegate: d.delegate,
				Attachments: []interactions.PendingAttachment{{Name: "a.bin", Size: 3, CID: "cid-a"}}}, 0, 0)
		}); err != nil {
			t.Fatal(err)
		}
	}
	hold("ix")
	if _, size := itemStats(t, db, "ix"); size > int64(len(d.doc))+64<<10 {
		t.Fatalf("the held delegation stores %d bytes for a TaskDoc of %d", size, len(d.doc))
	}
	var docItem int64
	if err := db.QueryRow(`SELECT id FROM ix_blob WHERE ix='ix' ORDER BY length(data) DESC LIMIT 1`).Scan(&docItem); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := s.Update(func(tx *interactions.Tx) error {
			return tx.AppendPendingFollowup("ix", interactions.PendingFollowup{Kind: "text", Body: fmt.Sprintf("follow-up %d", i),
				MsgID: fmt.Sprint(i), At: int64(i)}, 10)
		}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.GetPending("ix")
	if err != nil || !bytes.Equal(p.Delegate, d.delegate) || len(p.Followups) != 3 || len(p.Attachments) != 1 {
		t.Fatalf("GetPending: %+v %v", p, err)
	}
	checkCounts(t, s, db, "ix")
	if err := s.Update(func(tx *interactions.Tx) error {
		if ok, err := tx.TakePending("ix"); err != nil || !ok {
			return fmt.Errorf("take: %v %v", ok, err)
		}
		return tx.Create(interactions.New{ID: "ix", Role: interactions.RoleInbound, PeerAID: "requester", Goal: d.goal,
			RequestDoc: d.doc, Trust: interactions.TrustApproved})
	}); err != nil {
		t.Fatal(err)
	}
	var ref int64
	if err := db.QueryRow(`SELECT request_doc_ref FROM interaction WHERE id='ix'`).Scan(&ref); err != nil || ref != docItem {
		t.Fatalf("the approved task's request_doc is item %d, the held TaskDoc was %d (%v)", ref, docItem, err)
	}
	checkCounts(t, s, db, "ix")
	if _, size := itemStats(t, db, "ix"); size > int64(len(d.doc))+64<<10 {
		t.Fatalf("the approved task stores %d bytes for a TaskDoc of %d", size, len(d.doc))
	}

	hold("ix_refused")
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeletePending("ix_refused"); return err }); err != nil {
		t.Fatal(err)
	}
	if n, _ := itemStats(t, db, "ix_refused"); n != 0 {
		t.Fatalf("%d items left of a refused delegation", n)
	}
}

// Connectivity v2 4.4.5 item 8: a read recomputes the digest over the expanded bytes and refuses a
// mismatch (ErrContentGone); an item another task's row names is refused, and never ErrNotFound.
func TestAReadRefusesAnItemThatDoesNotMatch(t *testing.T) {
	s, dir := openDir(t)
	d := newDelegation(t, 8<<10, 0)
	d.receive(t, s, "ix")
	db := rawDB(t, dir)
	// Two items of the same task under the same label: the AEAD opens either in the other's row.
	if _, err := db.Exec(`UPDATE ix_blob SET data = (SELECT b.data FROM ix_blob b JOIN interaction i ON b.id = i.goal_ref)
	   WHERE id = (SELECT request_doc_ref FROM interaction WHERE id='ix')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("ix"); !errors.Is(err, interactions.ErrContentGone) {
		t.Fatalf("an item that does not match its digest: %v", err)
	}
	d.receive(t, s, "ix_2")
	if _, err := db.Exec(`UPDATE message SET body_ref = (SELECT request_doc_ref FROM interaction WHERE id='ix_2')
	   WHERE interaction_id='ix'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Messages("ix"); err == nil || errors.Is(err, interactions.ErrNotFound) {
		t.Fatalf("another task's item: %v", err)
	}
}

// A part named and not found, and a value equal to a named part: the store keeps the bytes, so what
// is read back never depends on the splicing.
func TestNamedPartsNeverChangeTheBytes(t *testing.T) {
	s, dir := openDir(t)
	part := payloadText(8<<10, 7)
	other := payloadText(8<<10, 8)
	value := append(append([]byte("head "), part...), " tail"...)
	if err := s.Update(func(tx *interactions.Tx) error {
		tx.NameParts("ix", other, part, []byte("short"))
		if err := tx.Create(interactions.New{ID: "ix", Role: interactions.RoleOutbound, PeerAID: "p", Goal: string(value),
			RequestDoc: part}); err != nil {
			return err
		}
		_, _, err := tx.AddMessageRecord(interactions.MessageRecord{InteractionID: "ix", SenderAID: "me",
			Kind: interactions.MsgText, Body: strings.Repeat(string(part), 3)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("ix")
	if err != nil || got.Goal != string(value) || !bytes.Equal(got.RequestDoc, part) {
		t.Fatalf("Get: %v", err)
	}
	if msgs, err := s.Messages("ix"); err != nil || msgs[0].Body != strings.Repeat(string(part), 3) {
		t.Fatalf("Messages: %v", err)
	}
	db := rawDB(t, dir)
	// The part, the goal that embeds it and the message that embeds it three times; the part not
	// found is not stored.
	if n, size := itemStats(t, db, "ix"); n != 3 || size > int64(len(part))+4<<10 {
		t.Fatalf("%d items, %d bytes", n, size)
	}
	checkCounts(t, s, db, "ix")
}

// Head, MessageHeads and MessageHeadByMsgID read a task's metadata without its payloads
// (connectivity v2 4.4.5): the capability id, the state and the result metadata, the log's
// senders, ids and metadata, and no payload item at all, so a damaged one goes unnoticed there while
// Get and Messages refuse it.
func TestHeadsReadNoPayload(t *testing.T) {
	s, dir := openDir(t)
	d := newDelegation(t, 64<<10, 0)
	d.send(t, s, "ix")
	if err := s.Update(func(tx *interactions.Tx) error {
		return tx.MergeMessageMetaByID("ix", "m1", map[string]any{"anet.delivery": "confirmed"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(interactions.New{ID: "text", Role: interactions.RoleOutbound, PeerAID: "provider",
		Goal: string(payloadText(64<<10, 5))}); err != nil {
		t.Fatal(err)
	}
	db := rawDB(t, dir)
	// The TaskDoc and the first message's body now hold the goal's bytes: a read refuses them.
	if _, err := db.Exec(`UPDATE ix_blob SET data = (SELECT b.data FROM ix_blob b JOIN interaction i ON b.id = i.goal_ref WHERE i.id='ix')
	   WHERE id IN ((SELECT request_doc_ref FROM interaction WHERE id='ix'), (SELECT body_ref FROM message WHERE interaction_id='ix'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("ix"); !errors.Is(err, interactions.ErrContentGone) {
		t.Fatalf("Get of a damaged TaskDoc: %v", err)
	}
	h, err := s.Head("ix")
	if err != nil || h.Goal != d.goal || h.RequestDoc != nil || h.Result != nil || !h.IsCapability || h.PeerAID != "provider" {
		t.Fatalf("Head: %+v (%v)", h, err)
	}
	if err := s.Update(func(tx *interactions.Tx) error {
		h, err := tx.Head("ix")
		if err == nil && (h.Goal != d.goal || h.RequestDoc != nil) {
			err = fmt.Errorf("Tx.Head: %+v", h)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if h, err := s.Head("text"); err != nil || h.Goal != "" || h.IsCapability {
		t.Fatalf("Head of a text task: goal %d bytes (%v)", len(h.Goal), err)
	}
	if _, err := s.Messages("ix"); err == nil {
		t.Fatal("Messages read a damaged body")
	}
	msgs, err := s.MessageHeads("ix")
	if err != nil || len(msgs) != 1 || msgs[0].Body != "" || msgs[0].MsgID != "m1" || !strings.Contains(msgs[0].Metadata, "confirmed") {
		t.Fatalf("MessageHeads: %+v (%v)", msgs, err)
	}
	m, err := s.MessageHeadByMsgID("ix", "m1")
	if err != nil || m.Body != "" || m.SenderAID != "me" || !strings.Contains(m.Metadata, "confirmed") {
		t.Fatalf("MessageHeadByMsgID: %+v (%v)", m, err)
	}
	if _, err := s.MessageByMsgID("ix", "m1"); err == nil {
		t.Fatal("MessageByMsgID read a damaged body")
	}
	if _, err := s.Head("none"); !errors.Is(err, interactions.ErrNotFound) {
		t.Fatalf("Head of no task: %v", err)
	}
}

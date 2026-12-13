package interactions

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

// noise is n bytes in which no run of a few bytes repeats.
func noise(n int) []byte {
	out := make([]byte, n)
	x := uint32(7)
	for i := range out {
		x = x*1664525 + 1013904223
		out[i] = byte(x >> 24)
	}
	return out
}

// Connectivity v2 4.4.5 item 8: an item's bytes are expanded at most four items deep. Each value
// of a chain embeds the one before; once a value is nested three lists deep, the next references an
// item less deep instead, and every value reads back.
func TestSegmentListsNestAtMostFourItemsDeep(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	vals := [][]byte{noise(4 << 10)}
	for i := 1; i < 7; i++ {
		vals = append(vals, append(bytes.Clone(vals[i-1]), fmt.Sprintf(" and level %d", i)...))
	}
	if err := s.Update(func(t *Tx) error {
		if err := t.Create(New{ID: "ix", Role: RoleOutbound, PeerAID: "p", Goal: "g"}); err != nil {
			return err
		}
		for _, v := range vals {
			if _, _, err := t.AddMessageRecord(MessageRecord{InteractionID: "ix", SenderAID: "me", Kind: MsgText,
				Body: string(v)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.Messages("ix")
	if err != nil || len(msgs) != len(vals) {
		t.Fatalf("Messages: %d (%v)", len(msgs), err)
	}
	want := []int{0, 1, 2, 3, 3, 3, 3}
	for i, m := range msgs {
		if m.Body != string(vals[i]) {
			t.Fatalf("message %d reads back %d bytes, want %d", i, len(m.Body), len(vals[i]))
		}
		d, err := s.BlobDepth("ix", m.bodyRef.Int64)
		if err != nil || d != want[i] {
			t.Errorf("message %d: depth %d (%v), want %d", i, d, err, want[i])
		}
	}
	var size int64
	if err := s.db.QueryRow(`SELECT SUM(length(data)) FROM ix_blob WHERE ix='ix'`).Scan(&size); err != nil || size > 8<<10 {
		t.Fatalf("the chain stores %d bytes (%v)", size, err)
	}
}

// The stored form is CoreDet: heads in their shortest form, an array of byte strings and ids above
// 0, nothing after it.
func TestStoredFormsAreCoreDet(t *testing.T) {
	v := noise(300)
	form, depth := encodeForm(v, []span{{start: 10, end: 20, p: &piece{id: 3}}, {start: 20, end: 290, p: &piece{id: 300, depth: 1}}})
	if depth != 2 {
		t.Fatalf("depth %d", depth)
	}
	raw, segs, err := decodeForm(form)
	if err != nil || raw != nil || len(segs) != 4 || !bytes.Equal(segs[0].lit, v[:10]) || segs[1].ref != 3 || segs[2].ref != 300 ||
		!bytes.Equal(segs[3].lit, v[290:]) {
		t.Fatalf("decode: %v %+v", err, segs)
	}
	whole, _ := encodeForm(v, nil)
	if raw, segs, err := decodeForm(whole); err != nil || segs != nil || !bytes.Equal(raw, v) {
		t.Fatalf("whole: %v", err)
	}
	for _, bad := range [][]byte{
		{0x18, 0x05},             // 5 in a one-byte head
		{0x59, 0x00, 0x10},       // 16 in a two-byte head
		{0x81, 0x00},             // id 0
		{0x81, 0x61, 0x61},       // a text string
		{0x82, 0x41, 0x61},       // one element of two
		{0x41, 0x61, 0x62},       // bytes after the item
		{0x9f, 0x41, 0x61, 0xff}, // an indefinite array
		{},
	} {
		if _, _, err := decodeForm(bad); err == nil {
			t.Errorf("decodeForm(%x) accepted", bad)
		}
	}
}

// A count reaching 0 deletes the item before the commit, not at once: a write later in the same
// transaction that stores the same bytes takes the item over.
func TestAnItemAtZeroIsTakenOverInItsTransaction(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	doc := noise(64 << 10)
	if err := s.Create(New{ID: "ix", Role: RoleInbound, PeerAID: "p", Goal: "g", RequestDoc: doc}); err != nil {
		t.Fatal(err)
	}
	var before sql.NullInt64
	if err := s.db.QueryRow(`SELECT request_doc_ref FROM interaction WHERE id='ix'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(t *Tx) error {
		if err := t.tx.releaseBlob("ix", before.Int64); err != nil {
			return err
		}
		id, err := t.tx.putBlob(mustBox(s, "ix"), doc)
		if err == nil && id != before.Int64 {
			err = fmt.Errorf("stored again as %d, not taken over (%d)", id, before.Int64)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var refs int64
	if err := s.db.QueryRow(`SELECT refs FROM ix_blob WHERE id=?`, before.Int64).Scan(&refs); err != nil || refs != 1 {
		t.Fatalf("refs %d (%v)", refs, err)
	}
}

func mustBox(s *Store, ix string) *fieldBox {
	b, err := boxOf(s.db, ix)
	if err != nil {
		panic(err)
	}
	return b
}

// An UPDATE of an item's row rewrites the whole row, its bytes included, so a transaction writes
// each item's count once, whatever number of references it adds and removes (connectivity v2 4.4.5;
// the cost the outbox had in ENG-S1): three values that embed one part are four inserts and one
// count, and a reference removed and added again in one transaction writes nothing.
func TestACountIsWrittenOncePerTransaction(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Create(New{ID: "ix", Role: RoleOutbound, PeerAID: "p", Goal: "g"}); err != nil {
		t.Fatal(err)
	}
	part := noise(256 << 10)
	b := mustBox(s, "ix")
	changes := func(tx *sql.Tx) int64 {
		var n int64
		if err := tx.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	run := func(fn func(w *wtx) error) int64 {
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		w := newWtx(tx)
		c0 := changes(tx)
		if err := fn(w); err != nil {
			t.Fatal(err)
		}
		if err := w.sweepBlobs(); err != nil {
			t.Fatal(err)
		}
		n := changes(tx) - c0
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var ids []int64
	n := run(func(w *wtx) error {
		w.remember("ix", &piece{data: part})
		for i := range 3 {
			id, err := w.putBlob(b, append(append([]byte{byte(i)}, part...), byte(i)))
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if n != 5 {
		t.Fatalf("three values that embed one part made %d row writes, want 4 inserts and 1 count", n)
	}
	var partID, refs int64
	if err := s.db.QueryRow(`SELECT id, refs FROM ix_blob WHERE id < ? ORDER BY id DESC LIMIT 1`, ids[0]).Scan(&partID, &refs); err != nil || refs != 3 {
		t.Fatalf("the part has %d references (%v), want 3", refs, err)
	}
	if n := run(func(w *wtx) error {
		if err := w.releaseBlob("ix", ids[0]); err != nil {
			return err
		}
		_, err := w.putBlob(b, append(append([]byte{0}, part...), 0))
		return err
	}); n != 0 {
		t.Fatalf("a reference removed and added again made %d row writes", n)
	}
}

// Item ids are not AUTOINCREMENT, so a freed item's id goes to the next item stored, of any task.
// Every statement that names an item by id names its task too: a reference of task A that outlived
// its item is refused as damaged (never task B's bytes, never ErrNotFound) and neither frees nor
// counts task B's item under the same id.
func TestAReusedIDNeverReachesAnotherTask(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, ix := range []string{"a", "b"} {
		if err := s.Create(New{ID: ix, Role: RoleOutbound, PeerAID: "p", Goal: "g"}); err != nil {
			t.Fatal(err)
		}
	}
	boxA, boxB := mustBox(s, "a"), mustBox(s, "b")
	var stale, reused int64
	if err := s.Update(func(t *Tx) error {
		var err error
		stale, err = t.tx.putBlob(boxA, noise(4<<10))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(t *Tx) error { return t.tx.releaseBlob("a", stale) }); err != nil {
		t.Fatal(err)
	}
	bBytes := append([]byte("b "), noise(4<<10)...)
	if err := s.Update(func(t *Tx) error {
		var err error
		reused, err = t.tx.putBlob(boxB, bBytes)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if reused != stale {
		t.Fatalf("the store gave task b id %d, not the freed %d: the case this test is about does not arise", reused, stale)
	}
	if _, err := newBlobReader(s.db, boxA).value(stale); !errors.Is(err, errFieldCorrupt) {
		t.Fatalf("task a's stale reference reads %v, want a damaged reference", err)
	}
	// Task a's stale reference is released twice and counted once: task b's item is untouched.
	if err := s.Update(func(t *Tx) error {
		if err := t.tx.releaseBlob("a", stale); err != nil {
			return err
		}
		return t.tx.releaseBlob("a", stale)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(t *Tx) error { return t.tx.addRefs("a", stale, 1) }); err == nil {
		t.Fatal("a reference added to task a's freed item")
	}
	var refs int64
	if err := s.db.QueryRow(`SELECT refs FROM ix_blob WHERE id=? AND ix='b'`, reused).Scan(&refs); err != nil || refs != 1 {
		t.Fatalf("task b's item: refs %d (%v), want 1", refs, err)
	}
	if v, err := newBlobReader(s.db, boxB).value(reused); err != nil || !bytes.Equal(v, bBytes) {
		t.Fatalf("task b's item reads %d bytes (%v)", len(v), err)
	}
}

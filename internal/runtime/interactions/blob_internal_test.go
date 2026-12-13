package interactions

import (
	"bytes"
	"database/sql"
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

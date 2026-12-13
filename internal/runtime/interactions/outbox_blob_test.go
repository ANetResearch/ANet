package interactions_test

// outbox_blob_test.go: the outbox payloads (connectivity v2 4.4.5): the body a payload item of
// ix_blob, the envelope part 2 of outbox_blob, each written once with its row or version, read
// through OutboxContent, deleted with the row, never rewritten by a status or outcome update. The
// migrations of version-3 and version-4 stores are migrate_test.go's.

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// rawDB opens dir's store file for a test's own reads (the store may be open too: WAL readers do
// not block it).
func rawDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "interactions.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// blobParts returns row id's parts in outbox_blob, by part number.
func blobParts(t *testing.T, db *sql.DB, id int64) map[int][]byte {
	t.Helper()
	rows, err := db.Query(`SELECT part, data FROM outbox_blob WHERE row_id=?`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int][]byte{}
	for rows.Next() {
		var p int
		var d []byte
		if err := rows.Scan(&p, &d); err != nil {
			t.Fatal(err)
		}
		out[p] = d
	}
	return out
}

// columnsNull reports whether row id's outbox.body and outbox.envelope are both NULL.
func columnsNull(t *testing.T, db *sql.DB, id int64) bool {
	t.Helper()
	var nulls int
	if err := db.QueryRow(`SELECT (body IS NULL) + (envelope IS NULL) FROM outbox WHERE id=?`, id).Scan(&nulls); err != nil {
		t.Fatal(err)
	}
	return nulls == 2
}

func sealEnvelope(t *testing.T, s *interactions.Store, id int64, ack string, env []byte) uint64 {
	t.Helper()
	var ver uint64
	if err := s.Update(func(tx *interactions.Tx) error {
		var err error
		ver, _, err = tx.SealOutboxVersion(id, interactions.OutboxSeal{AckKey: []byte(ack), Envelope: env})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return ver
}

// The body is a payload item (data-key ciphertext, so its plaintext is not in the file) named by
// body_ref, the envelope part 2 of outbox_blob, both columns of the row stay NULL, a reseal
// replaces part 2, and the row's deletion takes the part and the item, whose bytes secure_delete
// overwrites.
func TestOutboxPayloadsLiveInOutboxBlob(t *testing.T) {
	dir := t.TempDir()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := []byte("outbox-body-canary-0123456789abcdef")
	id := enqueueOutbox(t, s, interactions.OutboxItem{IX: "ix", ToAID: "peer", Type: "anet.result/1", Body: body})
	db := rawDB(t, dir)
	var item []byte
	if err := db.QueryRow(`SELECT b.data FROM ix_blob b JOIN outbox o ON o.body_ref = b.id WHERE o.id=?`, id).Scan(&item); err != nil {
		t.Fatalf("the body's item: %v", err)
	}
	if p := blobParts(t, db, id); len(p) != 0 || len(item) == 0 || bytes.Contains(item, body) || !columnsNull(t, db, id) {
		t.Fatalf("after the enqueue: parts %d, body in clear %v, columns NULL %v", len(p), bytes.Contains(item, body), columnsNull(t, db, id))
	}
	if got, env, err := s.OutboxContent(id); err != nil || !bytes.Equal(got, body) || env != nil {
		t.Fatalf("OutboxContent before sealing: %q %q %v", got, env, err)
	}
	env1 := []byte("outbox-envelope-canary-one-0123456789")
	env2 := []byte("outbox-envelope-canary-two-0123456789")
	sealEnvelope(t, s, id, "ack-one", env1)
	sealEnvelope(t, s, id, "ack-two", env2)
	if p := blobParts(t, db, id); len(p) != 1 || !bytes.Equal(p[2], env2) || !columnsNull(t, db, id) {
		t.Fatalf("after two sealings: %d parts, part 2 %q", len(p), p[2])
	}
	if got, env, err := s.OutboxContent(id); err != nil || !bytes.Equal(got, body) || !bytes.Equal(env, env2) {
		t.Fatalf("OutboxContent after sealing: %q %q %v", got, env, err)
	}
	if err := s.CheckpointTruncate(); err != nil {
		t.Fatal(err)
	}
	if hits := dbHits(t, dir, env1); len(hits) != 0 {
		t.Fatalf("the replaced envelope is still in %v", hits)
	}
	if len(dbHits(t, dir, env2)) == 0 {
		t.Fatal("the current envelope is not in the file: the next check would prove nothing")
	}
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeleteOutboxRow(id); return err }); err != nil {
		t.Fatal(err)
	}
	// The purge of a row (here an expired queue) takes its parts as well.
	other := enqueueOutbox(t, s, interactions.OutboxItem{IX: "ix2", ToAID: "peer", Type: "anet.text/1", Body: []byte("b")})
	sealEnvelope(t, s, other, "ack-x", []byte("e"))
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeleteOutboxQueue("ix2", "peer"); return err }); err != nil {
		t.Fatal(err)
	}
	var left, items int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM outbox_blob), (SELECT COUNT(*) FROM ix_blob)`).Scan(&left, &items); err != nil ||
		left != 0 || items != 0 {
		t.Fatalf("%d parts and %d items left after the deletions (%v)", left, items, err)
	}
	if err := s.CheckpointTruncate(); err != nil {
		t.Fatal(err)
	}
	if hits := dbHits(t, dir, env2); len(hits) != 0 {
		t.Fatalf("a deleted row's envelope is still in %v", hits)
	}
}

// walBytes is the size of dir's write-ahead log: after a checkpoint that truncated it, every page
// a transaction writes (secure_delete's overwrites included) lands there until the next
// checkpoint, and nothing reaches the database file before.
func walBytes(t *testing.T, dir string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, "interactions.db-wal"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// Connectivity v2 4.4.5 acceptance: a status or outcome update of a row with a 4 MiB body and a
// 4 MiB envelope writes at most 64 KiB to the database and its log, whatever the payload size.
func TestAnOutboxUpdateWritesAtMost64KiB(t *testing.T) {
	const limit = 64 << 10
	dir := t.TempDir()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	big := bytes.Repeat([]byte{0x5a}, 4<<20)
	id := enqueueOutbox(t, s, interactions.OutboxItem{IX: "ix", ToAID: "peer", Type: "anet.delegate/1", Body: big})
	ver := sealEnvelope(t, s, id, "ack", big)
	steps := []struct {
		name string
		fn   func(tx *interactions.Tx) error
	}{
		{"begin attempt", func(tx *interactions.Tx) error { return tx.BeginOutboxAttempt(id) }},
		{"end attempt, handed and accepted", func(tx *interactions.Tx) error {
			return tx.EndOutboxAttempt(id, interactions.OutboxEnd{At: 1767225600000, Handed: []uint64{ver},
				Accepted: &interactions.OutboxAccepted{Ver: ver, RID: bytes.Repeat([]byte{1}, 16), Hub: "hub", ViaHub: "hub"},
				Attempts: 1, NextAt: 1767225660000, LastError: "an error text", CheckAt: 1767225700000, CheckN: 1})
		}},
		{"status check", func(tx *interactions.Tx) error {
			return tx.NoteOutboxCheck(id, interactions.OutboxCheck{States: map[uint64]string{ver: interactions.OutboxQueued},
				CheckAt: 1767229200000, CheckN: 2, SetNext: true, Attempts: 2, NextAt: 1767229300000})
		}},
		{"next_at", func(tx *interactions.Tx) error { return tx.SetOutboxNextAt(id, 1767232800000) }},
		{"hurry", func(tx *interactions.Tx) error { _, err := tx.HurryOutbox("ix", "peer", 1767225600000); return err }},
		{"freeze", func(tx *interactions.Tx) error { _, err := tx.FreezeOutboxDelegation("ix", "peer"); return err }},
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
	if got, env, err := s.OutboxContent(id); err != nil || !bytes.Equal(got, big) || !bytes.Equal(env, big) {
		t.Fatalf("the payloads after the updates: %d %d %v", len(got), len(env), err)
	}
}

// userVersion reads dir's user_version through the write-ahead log.
func userVersion(t *testing.T, dir string) int {
	t.Helper()
	db := rawDB(t, dir)
	defer db.Close()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

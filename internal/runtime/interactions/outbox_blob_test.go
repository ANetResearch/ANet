package interactions_test

// outbox_blob_test.go: the outbox payloads in outbox_blob (connectivity v2 4.4.5): written once
// with their row or version, read through OutboxContent, deleted with the row, never rewritten by a
// status or outcome update; and the one-transaction migration of a version-3 store.

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

// The body is part 1 (data-key ciphertext, so its plaintext is not in the file) and the envelope
// part 2 of outbox_blob, both columns of the row stay NULL, a reseal replaces part 2, and the
// row's deletion takes both parts, whose bytes secure_delete overwrites.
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
	if p := blobParts(t, db, id); len(p) != 1 || len(p[1]) == 0 || bytes.Contains(p[1], body) || !columnsNull(t, db, id) {
		t.Fatalf("after the enqueue: parts %d, body in clear %v, columns NULL %v", len(p), bytes.Contains(p[1], body), columnsNull(t, db, id))
	}
	if got, env, err := s.OutboxContent(id); err != nil || !bytes.Equal(got, body) || env != nil {
		t.Fatalf("OutboxContent before sealing: %q %q %v", got, env, err)
	}
	env1 := []byte("outbox-envelope-canary-one-0123456789")
	env2 := []byte("outbox-envelope-canary-two-0123456789")
	sealEnvelope(t, s, id, "ack-one", env1)
	sealEnvelope(t, s, id, "ack-two", env2)
	if p := blobParts(t, db, id); len(p) != 2 || !bytes.Equal(p[2], env2) || !columnsNull(t, db, id) {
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
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox_blob`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d parts left after the deletions (%v)", left, err)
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

// v3Rows queues, in a fresh store, a row never attempted, one sealed and not handed, and one
// handed and accepted, and returns their ids with their bodies and envelopes.
type v3Row struct {
	id        int64
	body, env []byte
}

func writeV3Store(t *testing.T, dir string) []v3Row {
	t.Helper()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var rows []v3Row
	for i, kind := range []string{"queued", "sealed", "handed"} {
		body := []byte(fmt.Sprintf("body of the %s row %d", kind, i))
		id := enqueueOutbox(t, s, interactions.OutboxItem{IX: "ix_" + kind, ToAID: "peer", Type: "anet.text/1", Body: body})
		r := v3Row{id: id, body: body}
		if kind != "queued" {
			r.env = []byte("envelope of the " + kind + " row")
			ver := sealEnvelope(t, s, id, "ack-"+kind, r.env)
			if kind == "handed" {
				endAttempt(t, s, id, interactions.OutboxEnd{At: 1767225600000, Handed: []uint64{ver},
					Accepted: &interactions.OutboxAccepted{Ver: ver, Hub: "hub", ViaHub: "hub"}, Attempts: 1, NextAt: 1})
			}
		}
		rows = append(rows, r)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := interactions.DowngradeToVersion3(dir); err != nil {
		t.Fatal(err)
	}
	return rows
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

// checkMigrated checks dir's store after the migration: version 4, each row's payloads in
// outbox_blob and NULL in its columns, the same content through OutboxContent, and each row still
// delivered: sealed again, handed, accepted and deleted.
func checkMigrated(t *testing.T, dir string, rows []v3Row) {
	t.Helper()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v := userVersion(t, dir); v != interactions.SchemaVersion {
		t.Fatalf("user_version %d after the migration", v)
	}
	db := rawDB(t, dir)
	for _, r := range rows {
		if !columnsNull(t, db, r.id) {
			t.Errorf("row %d keeps a payload column", r.id)
		}
		body, env, err := s.OutboxContent(r.id)
		if err != nil || !bytes.Equal(body, r.body) || !bytes.Equal(env, r.env) {
			t.Fatalf("row %d after the migration: %q %q %v", r.id, body, env, err)
		}
		ver := sealEnvelope(t, s, r.id, "ack-after", append([]byte("resealed "), r.body...))
		endAttempt(t, s, r.id, interactions.OutboxEnd{At: 1767229200000, Handed: []uint64{ver},
			Accepted: &interactions.OutboxAccepted{Ver: ver, Hub: "hub", ViaHub: "hub"}, Attempts: 2, NextAt: 2})
		if err := s.Update(func(tx *interactions.Tx) error {
			ok, err := tx.DeleteOutboxRow(r.id)
			if err == nil && !ok {
				err = errors.New("gone")
			}
			return err
		}); err != nil {
			t.Fatalf("row %d: %v", r.id, err)
		}
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox_blob`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d parts left (%v)", left, err)
	}
}

// Connectivity v2 4.4.5 item 6: a version-3 store with a queued, a sealed and a handed row is
// accepted by CheckStore, migrated at open in one transaction, and every row is delivered after.
func TestMigrationFromVersion3(t *testing.T) {
	dir := t.TempDir()
	rows := writeV3Store(t, dir)
	if v := userVersion(t, dir); v != 3 {
		t.Fatalf("the downgraded store has user_version %d", v)
	}
	if err := interactions.CheckStore(dir); err != nil {
		t.Fatalf("CheckStore refuses a version-3 store: %v", err)
	}
	checkMigrated(t, dir, rows)
}

// A migration that fails at any step leaves the version-3 store exactly as it was, and the next
// open migrates it.
func TestMigrationFailureRollsBack(t *testing.T) {
	for step := range 5 {
		t.Run(strconv.Itoa(step), func(t *testing.T) {
			dir := t.TempDir()
			rows := writeV3Store(t, dir)
			restore := interactions.SetMigrateStepDone(func(i int) error {
				if i == step {
					return errors.New("cut short")
				}
				return nil
			})
			s, err := interactions.Open(dir)
			restore()
			if err == nil {
				s.Close()
				t.Fatal("the migration did not fail")
			}
			if v := userVersion(t, dir); v != 3 {
				t.Fatalf("user_version %d after a failed migration", v)
			}
			db := rawDB(t, dir)
			var tables int
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='outbox_blob'`).Scan(&tables); err != nil || tables != 0 {
				t.Fatalf("outbox_blob after a failed migration: %d (%v)", tables, err)
			}
			if columnsNull(t, db, rows[2].id) {
				t.Fatal("a failed migration cleared the payload columns")
			}
			db.Close()
			checkMigrated(t, dir, rows)
		})
	}
}

// A process that dies in the middle of the migration (here: it exits between two steps, with the
// transaction open) leaves the version-3 store, and the next open migrates it.
func TestMigrationCrashRunsAgain(t *testing.T) {
	if dir := os.Getenv("ANET_TEST_MIGRATE_CRASH_DIR"); dir != "" {
		step, _ := strconv.Atoi(os.Getenv("ANET_TEST_MIGRATE_CRASH_STEP"))
		interactions.SetMigrateStepDone(func(i int) error {
			if i == step {
				os.Exit(7) // no rollback, no close: as a crash
			}
			return nil
		})
		_, _ = interactions.Open(dir)
		os.Exit(0)
	}
	for _, step := range []int{1, 2, 3, 4} {
		t.Run(strconv.Itoa(step), func(t *testing.T) {
			dir := t.TempDir()
			rows := writeV3Store(t, dir)
			cmd := exec.Command(os.Args[0], "-test.run=^TestMigrationCrashRunsAgain$")
			cmd.Env = append(os.Environ(), "ANET_TEST_MIGRATE_CRASH_DIR="+dir, "ANET_TEST_MIGRATE_CRASH_STEP="+strconv.Itoa(step))
			err := cmd.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 7 {
				t.Fatalf("the migrating process did not stop at step %d: %v", step, err)
			}
			if v := userVersion(t, dir); v != 3 {
				t.Fatalf("user_version %d after the crash", v)
			}
			checkMigrated(t, dir, rows)
		})
	}
}

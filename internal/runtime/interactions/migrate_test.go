package interactions_test

// migrate_test.go: the migration of version-3 and version-4 stores to schema 5 (connectivity v2
// 4.4.5 items 6 and 13): in one transaction, after a free-space check; every task, message,
// attachment, held delegation and queued row reads and delivers afterwards; a failure or a crash at
// any step leaves the store as it was, and the next open migrates it.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// oldStore is what writeOldTasks put in a store, to check after the migration.
type oldStore struct {
	d      delegation
	task   int64 // the delegation's queued row
	rows   map[int64][]byte
	envs   map[int64][]byte
	result []byte
	held   []byte
}

// writeOldTasks writes, in a fresh store, a delegation sent (task, first message, attachment,
// queued row), one received (whose first message is its goal), a completed task, a held delegation
// with a follow-up, a sealed and a handed row, and a task whose data key is gone; and turns the
// store into one of version v (3 or 4).
func writeOldTasks(t *testing.T, dir string, v int) oldStore {
	t.Helper()
	s, err := interactions.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	o := oldStore{d: newDelegation(t, 8<<10, 2<<10), rows: map[int64][]byte{}, envs: map[int64][]byte{}}
	o.task = o.d.send(t, s, "ix_task")
	o.rows[o.task] = o.d.delegate
	o.d.receive(t, s, "ix_recv")
	o.result = payloadText(3<<10, 9)
	if err := s.Create(interactions.New{ID: "ix_done", Role: interactions.RoleInbound, PeerAID: "requester", Goal: "a goal",
		RequestDoc: []byte("a request")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish("ix_done", interactions.Finish{State: interactions.StateCompleted, Result: o.result,
		Verified: interactions.VerificationVerified}, interactions.CauseProviderEnd); err != nil {
		t.Fatal(err)
	}
	o.held = payloadText(5<<10, 10)
	if err := s.Update(func(tx *interactions.Tx) error {
		if err := tx.PutPending(interactions.PendingItem{IX: "ix_held", FromAID: "requester", ArrivedAt: 1, Delegate: o.held,
			Attachments: []interactions.PendingAttachment{{Name: "f", Size: 1, CID: "c"}}}, 0, 0); err != nil {
			return err
		}
		return tx.AppendPendingFollowup("ix_held", interactions.PendingFollowup{Kind: "text", Body: "later", MsgID: "f1", At: 2}, 5)
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"sealed", "handed"} {
		body := []byte("body of the " + kind + " row")
		id := enqueueOutbox(t, s, interactions.OutboxItem{IX: "ix_" + kind, ToAID: "peer", Type: "anet.text/1", Body: body})
		o.rows[id] = body
		o.envs[id] = []byte("envelope of the " + kind + " row")
		ver := sealEnvelope(t, s, id, "ack-"+kind, o.envs[id])
		if kind == "handed" {
			endAttempt(t, s, id, interactions.OutboxEnd{At: 1767225600000, Handed: []uint64{ver},
				Accepted: &interactions.OutboxAccepted{Ver: ver, Hub: "hub", ViaHub: "hub"}, Attempts: 1, NextAt: 1})
		}
	}
	if err := s.Create(interactions.New{ID: "ix_gone", Role: interactions.RoleOutbound, PeerAID: "p", Goal: "gone",
		RequestDoc: []byte("gone doc")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(tx *interactions.Tx) error { _, err := tx.DeleteDEK("ix_gone"); return err }); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	switch v {
	case 3:
		err = interactions.DowngradeToVersion3(dir)
	case 4:
		err = interactions.DowngradeToVersion4(dir)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := userVersion(t, dir); got != v {
		t.Fatalf("the downgraded store has user_version %d", got)
	}
	return o
}

// unmigrated checks that dir's store is still of version v, as writeOldTasks left it.
func unmigrated(t *testing.T, dir string, v int) {
	t.Helper()
	if got := userVersion(t, dir); got != v {
		t.Fatalf("user_version %d, want %d", got, v)
	}
	db := rawDB(t, dir)
	var tables, held int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='ix_blob'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("ix_blob in a store not migrated: %d (%v)", tables, err)
	}
	if err := db.QueryRow(`SELECT length(request_doc) FROM interaction WHERE id='ix_task'`).Scan(&held); err != nil || held == 0 {
		t.Fatalf("the request document left its column: %d (%v)", held, err)
	}
	db.Close()
}

// checkMigrated opens dir's store, which migrates it, and checks it: version 5, every moved column
// cleared, the outbox bodies out of outbox_blob, identical values of a task one item, every count
// right; every value reads back, the task without a data key reads as gone, and every queued row
// is delivered: sealed again, handed, accepted and deleted.
func checkMigrated(t *testing.T, dir string, o oldStore) {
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
	var left int
	if err := db.QueryRow(`SELECT
	   (SELECT COUNT(*) FROM interaction WHERE length(goal) > 0 OR length(request_doc) > 0 OR length(result) > 0) +
	   (SELECT COUNT(*) FROM message WHERE length(body) > 0) + (SELECT COUNT(*) FROM attachment WHERE length(data) > 0) +
	   (SELECT COUNT(*) FROM pending WHERE length(delegate) > 0 OR length(attachments) > 0 OR length(followups) > 0) +
	   (SELECT COUNT(*) FROM outbox WHERE body IS NOT NULL OR envelope IS NOT NULL) +
	   (SELECT COUNT(*) FROM outbox_blob WHERE part <> 2)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d values left in place (%v)", left, err)
	}
	if n, _ := itemStats(t, db, "ix_recv"); n != 3 {
		t.Errorf("the received task has %d items, want 3 (its goal and first message are one)", n)
	}
	if n, _ := itemStats(t, db, "ix_gone"); n != 0 {
		t.Errorf("the task without a data key has %d items", n)
	}
	for _, ix := range []string{"ix_task", "ix_recv", "ix_done", "ix_held", "ix_sealed", "ix_handed"} {
		checkCounts(t, s, db, ix)
	}
	o.d.check(t, s, "ix_task", true, o.task)
	o.d.check(t, s, "ix_recv", false, 0)
	if got, err := s.Get("ix_done"); err != nil || !bytes.Equal(got.Result, o.result) || string(got.RequestDoc) != "a request" {
		t.Fatalf("the completed task: %v", err)
	}
	if p, err := s.GetPending("ix_held"); err != nil || !bytes.Equal(p.Delegate, o.held) || len(p.Followups) != 1 ||
		p.Followups[0].Body != "later" || len(p.Attachments) != 1 {
		t.Fatalf("the held delegation: %+v %v", p, err)
	}
	if _, err := s.Get("ix_gone"); !errors.Is(err, interactions.ErrContentGone) {
		t.Fatalf("the task without a data key: %v", err)
	}
	for id, body := range o.rows {
		got, env, err := s.OutboxContent(id)
		if err != nil || !bytes.Equal(got, body) || !bytes.Equal(env, o.envs[id]) {
			t.Fatalf("row %d after the migration: %q %q %v", id, got, env, err)
		}
		ver := sealEnvelope(t, s, id, "ack-after", append([]byte("resealed "), body...))
		endAttempt(t, s, id, interactions.OutboxEnd{At: 1767229200000, Handed: []uint64{ver},
			Accepted: &interactions.OutboxAccepted{Ver: ver, Hub: "hub", ViaHub: "hub"}, Attempts: 2, NextAt: 2})
		if err := s.Update(func(tx *interactions.Tx) error {
			ok, err := tx.DeleteOutboxRow(id)
			if err == nil && !ok {
				err = errors.New("gone")
			}
			return err
		}); err != nil {
			t.Fatalf("row %d: %v", id, err)
		}
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox_blob`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d envelopes left (%v)", left, err)
	}
	for _, ix := range []string{"ix_task", "ix_sealed", "ix_handed"} {
		checkCounts(t, s, db, ix)
	}
}

// Connectivity v2 4.4.5 item 13: version-3 and version-4 stores are accepted by CheckStore,
// migrated at open in one transaction, and every task, message, attachment, held delegation and
// queued row reads and delivers afterwards.
func TestMigrationToVersion5(t *testing.T) {
	for _, v := range []int{3, 4} {
		t.Run(fmt.Sprintf("from %d", v), func(t *testing.T) {
			dir := t.TempDir()
			o := writeOldTasks(t, dir, v)
			if err := interactions.CheckStore(dir); err != nil {
				t.Fatalf("CheckStore refuses a version-%d store: %v", v, err)
			}
			checkMigrated(t, dir, o)
		})
	}
}

// migrationSteps are the steps of a migration from v, for the test hook.
func migrationSteps(v int) []int {
	var out []int
	if v == 3 {
		for i := range interactions.LastStep3 + 1 {
			out = append(out, i)
		}
	}
	for i := interactions.StepBlobTable; i <= interactions.StepVersion5; i++ {
		out = append(out, i)
	}
	return out
}

// A migration that fails at any step leaves the store exactly as it was, and the next open
// migrates it.
func TestMigrationFailureRollsBack(t *testing.T) {
	for _, v := range []int{3, 4} {
		for _, step := range migrationSteps(v) {
			t.Run(fmt.Sprintf("from %d step %d", v, step), func(t *testing.T) {
				dir := t.TempDir()
				o := writeOldTasks(t, dir, v)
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
				unmigrated(t, dir, v)
				checkMigrated(t, dir, o)
			})
		}
	}
}

// A process that dies in the middle of the migration (here: it exits between two steps, with the
// transaction open) leaves the store as it was, and the next open migrates it.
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
	for _, c := range []struct{ v, step int }{
		{3, 1}, {3, interactions.LastStep3}, {3, interactions.StepBlobTable + 2}, {3, interactions.StepVersion5},
		{4, interactions.StepBlobTable}, {4, interactions.StepBlobTable + 1}, {4, interactions.StepVersion5 - 1},
		{4, interactions.StepVersion5},
	} {
		t.Run(fmt.Sprintf("from %d step %d", c.v, c.step), func(t *testing.T) {
			dir := t.TempDir()
			o := writeOldTasks(t, dir, c.v)
			cmd := exec.Command(os.Args[0], "-test.run=^TestMigrationCrashRunsAgain$")
			cmd.Env = append(os.Environ(), "ANET_TEST_MIGRATE_CRASH_DIR="+dir, "ANET_TEST_MIGRATE_CRASH_STEP="+strconv.Itoa(c.step))
			err := cmd.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 7 {
				t.Fatalf("the migrating process did not stop at step %d: %v", c.step, err)
			}
			unmigrated(t, dir, c.v)
			checkMigrated(t, dir, o)
		})
	}
}

// Connectivity v2 4.4.5 item 13: before a migration starts, the free disk space must be at least
// twice the store's size; otherwise Open refuses, names the space needed and converts nothing.
func TestMigrationNeedsTwiceTheStoreFree(t *testing.T) {
	dir := t.TempDir()
	o := writeOldTasks(t, dir, 4)
	restore := interactions.SetFreeSpace(1000)
	s, err := interactions.Open(dir)
	restore()
	if err == nil {
		s.Close()
		t.Fatal("a migration without the space for it started")
	}
	if !errors.Is(err, interactions.ErrMigrationSpace) {
		t.Fatalf("Open: %v, want ErrMigrationSpace", err)
	}
	var size int64
	for _, f := range []string{"interactions.db", "interactions.db-wal"} {
		if st, serr := os.Stat(filepath.Join(dir, f)); serr == nil {
			size += st.Size()
		}
	}
	if need := strconv.FormatInt(2*size, 10); !strings.Contains(err.Error(), need+" bytes free") || !strings.Contains(err.Error(), "1000 are") {
		t.Fatalf("the refusal does not name the %s bytes needed and the 1000 free: %v", need, err)
	}
	unmigrated(t, dir, 4)
	restore = interactions.SetFreeSpace(uint64(2 * size))
	defer restore()
	checkMigrated(t, dir, o)
}

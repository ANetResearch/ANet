package interactions

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
)

// SetPruneBatch sets the batch size of PruneTerminal for a test and returns
// the function that restores it.
func SetPruneBatch(n int) (restore func()) {
	old := pruneBatch
	pruneBatch = n
	return func() { pruneBatch = old }
}

// ExplainList is the query plan of the id query ListPage runs for f; ExplainCount
// that of Count. They let a test see that a listing reads an index, not the rows
// (whose goal, request_doc and result may be megabytes each).
func (s *Store) ExplainList(f ListFilter, limit int) ([]string, error) {
	q, args, err := f.pageSQL(limit)
	if err != nil {
		return nil, err
	}
	return s.explain(q, args)
}

func (s *Store) ExplainCount(f ListFilter) ([]string, error) {
	q, args, err := f.countSQL()
	if err != nil {
		return nil, err
	}
	return s.explain(q, args)
}

func (s *Store) explain(q string, args []any) ([]string, error) {
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		out = append(out, detail)
	}
	return out, rows.Err()
}

// ExplainFindByClientKey is the query plan of FindByClientKey for q.
func (s *Store) ExplainFindByClientKey(q ClientKeyQuery) ([]string, error) {
	sql, args := q.findSQL()
	return s.explain(sql, args)
}

// ExplainWaiting is the query plan of Waiting.
func (s *Store) ExplainWaiting() ([]string, error) {
	return s.explain(waitingSQL, []any{string(RoleOutbound), string(StateSubmitted), int64(1), int64(0), "", 10})
}

// ExplainContextPeers is the query plan of ContextPeers.
func (s *Store) ExplainContextPeers() ([]string, error) {
	return s.explain(contextPeersSQL, []any{string(RoleOutbound), "c"})
}

// SetBetweenListSteps runs fn between the two reads of ListPage.
func SetBetweenListSteps(fn func()) (restore func()) {
	old := betweenListSteps
	betweenListSteps = fn
	return func() { betweenListSteps = old }
}

// CheckpointTruncate runs PRAGMA wal_checkpoint(TRUNCATE), as the daemon does
// after it deletes a key (FS-L8), so a test can read what the files hold.
func (s *Store) CheckpointTruncate() error {
	var busy, frames, done int
	if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("wal checkpoint: busy")
	}
	return nil
}

// SetCancelTombCaps lowers the cancel tombstone bounds for a test and
// returns the function that restores them.
func SetCancelTombCaps(perSender, total int) (restore func()) {
	old := cancelTombCaps
	cancelTombCaps.perSender, cancelTombCaps.total = perSender, total
	return func() { cancelTombCaps = old }
}

// CancelTombCount is the number of cancel tombstones stored, expired or not.
func (s *Store) CancelTombCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM cancel_tomb`).Scan(&n)
	return n, err
}

// DowngradeToVersion4 turns the closed store in dir (version 5) into the version-4 store: each
// payload back in its column under its own label (the outbox body as part 1 of outbox_blob), no
// _ref columns, no ix_blob, user_version 4. Version 4's schema is version 5's without them, so the
// result is what a version-4 binary would have left.
func DowngradeToVersion4(dir string) error {
	db, err := sql.Open("sqlite", filepath.Join(dir, storeFile))
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	type moved struct {
		table, key, ix, name string
		col                  Column
	}
	for _, m := range []moved{
		{"interaction", "seq", "id", "goal", ColGoal},
		{"interaction", "seq", "id", "request_doc", ColRequestDoc},
		{"interaction", "seq", "id", "result", ColResult},
		{"message", "seq", "interaction_id", "body", ColMessageBody},
		{"attachment", "seq", "interaction_id", "data", ColAttachmentData},
		{"pending", "rowid", "ix", "delegate", ColPendingDelegate},
		{"pending", "rowid", "ix", "attachments", ColPendingAttachments},
		{"pending", "rowid", "ix", "followups", ColPendingFollowups},
		{"outbox", "id", "ix", "body", ColOutboxBody},
	} {
		if err := downgradeColumn(tx, m.table, m.key, m.ix, m.name, m.col); err != nil {
			return fmt.Errorf("%s.%s: %w", m.table, m.name, err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO outbox_blob(row_id,part,data) SELECT id, %d, body FROM outbox
	   WHERE body IS NOT NULL`, blobBody)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE outbox SET body=NULL`); err != nil {
		return err
	}
	for _, c := range refColumns {
		if _, err := tx.Exec(`ALTER TABLE ` + c[0] + ` DROP COLUMN ` + c[1]); err != nil {
			return err
		}
	}
	for _, q := range []string{`DROP TABLE ix_blob`, `PRAGMA user_version = 4`} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// downgradeColumn writes every value of table.name that names an item back into the column,
// sealed under col.
func downgradeColumn(tx *sql.Tx, table, key, ixCol, name string, col Column) error {
	rows, err := tx.Query(`SELECT ` + key + `, ` + ixCol + `, ` + name + `_ref FROM ` + table + ` WHERE ` + name + `_ref IS NOT NULL`)
	if err != nil {
		return err
	}
	type row struct {
		key int64
		ix  string
		ref int64
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.key, &r.ix, &r.ref); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	for _, r := range all {
		b, err := boxOf(tx, r.ix)
		if errors.Is(err, ErrContentGone) {
			// A field under a key that is gone, as a version-4 store holds it.
			gone := make([]byte, FieldOverhead+8)
			gone[0] = fieldVersion
			if _, err := tx.Exec(`UPDATE `+table+` SET `+name+`=? WHERE `+key+`=?`, gone, r.key); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		v, err := newBlobReader(tx, b).value(r.ref)
		if err != nil {
			return err
		}
		sealed, err := b.sealField(col, v)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE `+table+` SET `+name+`=? WHERE `+key+`=?`, sealed, r.key); err != nil {
			return err
		}
	}
	return nil
}

// DowngradeToVersion3 turns the closed store in dir (version 5) into the version-3 store 0.3.x
// writes: DowngradeToVersion4, then each outbox payload back in its column, no outbox_blob,
// user_version 3. Version 3's schema is version 4's without outbox_blob, so the result is what
// 0.3.x would have left.
func DowngradeToVersion3(dir string) error {
	if err := DowngradeToVersion4(dir); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, storeFile))
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		fmt.Sprintf(`UPDATE outbox SET body=(SELECT data FROM outbox_blob WHERE row_id=outbox.id AND part=%d),
		   envelope=(SELECT data FROM outbox_blob WHERE row_id=outbox.id AND part=%d)`, blobBody, blobEnvelope),
		`DROP TABLE outbox_blob`,
		`PRAGMA user_version = 3`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetFreeSpace makes the migration's free-space check see free bytes and returns the function that
// restores it.
func SetFreeSpace(free uint64) (restore func()) {
	old := freeSpace
	freeSpace = func(string) (uint64, bool, error) { return free, true, nil }
	return func() { freeSpace = old }
}

// The steps of a migration (SetMigrateStepDone): migrate3's are 0 to 4.
const (
	StepBlobTable = stepBlobTable
	StepVersion5  = stepVersion5
	LastStep3     = 4
)

// BlobDepth is how many segment lists deep item id is nested.
func (s *Store) BlobDepth(ix string, id int64) (int, error) {
	b, err := boxOf(s.db, ix)
	if err != nil {
		return 0, err
	}
	return depthOf(s.db, b, id, 0)
}

// SetMigrateStepDone runs fn after each step of the version-3 migration and returns the function
// that restores the hook.
func SetMigrateStepDone(fn func(step int) error) (restore func()) {
	old := migrateStepDone
	migrateStepDone = fn
	return func() { migrateStepDone = old }
}

// ItemReferences counts the references to each payload item of task ix that the rows (their _ref
// columns) and the items' segment lists hold.
func (s *Store) ItemReferences(ix string) (map[int64]int64, error) {
	out := map[int64]int64{}
	for _, q := range []string{
		`SELECT goal_ref FROM interaction WHERE id=?`, `SELECT request_doc_ref FROM interaction WHERE id=?`,
		`SELECT result_ref FROM interaction WHERE id=?`, `SELECT body_ref FROM message WHERE interaction_id=?`,
		`SELECT data_ref FROM attachment WHERE interaction_id=?`, `SELECT body_ref FROM outbox WHERE ix=?`,
		`SELECT delegate_ref FROM pending WHERE ix=?`, `SELECT attachments_ref FROM pending WHERE ix=?`,
		`SELECT followups_ref FROM pending WHERE ix=?`,
	} {
		ids, err := s.refIDs(q, ix)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out[id]++
		}
	}
	items, err := s.refIDs(`SELECT id FROM ix_blob WHERE ix=?`, ix)
	if err != nil || len(items) == 0 {
		return out, err
	}
	b, err := boxOf(s.db, ix)
	if err != nil {
		return nil, err
	}
	for _, id := range items {
		form, _, err := readForm(s.db, b, id)
		if err != nil {
			return nil, err
		}
		_, segs, err := decodeForm(form)
		if err != nil {
			return nil, err
		}
		for _, sg := range segs {
			if sg.ref != 0 {
				out[sg.ref]++
			}
		}
	}
	return out, nil
}

func (s *Store) refIDs(q string, args ...any) ([]int64, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	var out []int64
	for rows.Next() {
		var id sql.NullInt64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if id.Valid {
			out = append(out, id.Int64)
		}
	}
	return out, closeRows(rows)
}

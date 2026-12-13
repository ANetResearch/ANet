package interactions

// blob.go holds a task's payloads (connectivity v2 4.4.5 items 8-12, schema 5). Every
// payload-sized value of a task is an item of ix_blob, and the row that holds the value keeps the
// item's id in a <column>_ref column: interaction goal, request_doc and result, message body,
// attachment data, the outbox body, and a held delegation's delegate, attachments and followups.
// The old column holds NULL for a NULL value and the empty value otherwise.
//
//   - An item is stored once per task. Writing bytes whose (ix, digest) is stored already counts
//     one more reference to that item and writes nothing else.
//   - A value that embeds items is stored as a segment list that references them: the TaskDoc
//     the goal it carries, the outbox body the TaskDoc and the attachments, a result body the
//     result. The candidates are the items this transaction wrote for the task before the value
//     and the parts its writer named (Tx.NameParts); each is looked for verbatim in the value
//     (CBOR byte and text strings are raw), and one that is not found is not referenced, so the
//     bytes read back never depend on the splicing.
//   - digest is HMAC-SHA256(mac_key, "ix_blob" || 0x00 || bytes) under the task's mac_key, as
//     outbox.digest is: it says nothing without the key (FS-L3).
//   - data is the stored form, a field under the task's data key with the label ix_blob (FS-L2):
//     one CoreDet item, either a byte string (the bytes themselves) or an array whose elements
//     are byte strings (literal bytes) and unsigned integers (the id of a lower item of the same
//     task, whose bytes stand at that place). An item's bytes are its segments concatenated and
//     expanded recursively, at most four items deep (maxBlobDepth lists); a read recomputes the
//     digest over them and refuses a mismatch (ErrContentGone).
//   - refs counts the references: the _ref columns and the segment lists that name the item. A
//     count changes only in the transaction that adds or removes a reference. An item whose count
//     reaches 0 is deleted before that transaction commits (sweepBlobs), with the references its
//     segment list holds; a write later in the same transaction that stores the same bytes takes
//     it over instead.
//   - Deleting a task's data key deletes all of its items in the same transaction (purgeBlobs).

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
)

// ColBlob is the label of an item's stored form (connectivity v2 4.4.5 item 8).
const ColBlob Column = "ix_blob"

// blobSchema is the payload table of schema 5. The unique index over (ix, digest) finds an item by
// its bytes and every item of a task; digest is a keyed hash, not content (FS-L3).
var blobSchema = []string{
	`CREATE TABLE ix_blob (
	   id INTEGER PRIMARY KEY,
	   ix TEXT NOT NULL,
	   digest BLOB NOT NULL,
	   refs INTEGER NOT NULL,
	   data BLOB NOT NULL,
	   UNIQUE (ix, digest)
	 )`,
}

const (
	// maxBlobDepth is how many segment lists deep an item may be nested: an item read, and at most
	// three levels of items below it (four in all).
	maxBlobDepth = 3
	// minSplice is the length of the shortest item another value references; a shorter one is
	// copied into the value, where it costs less than a reference would save.
	minSplice = 1024
	// maxSegments bounds the references of one segment list.
	maxSegments = 4096
)

// piece is an item, or a part named for one, that values written later in the same transaction
// may embed.
type piece struct {
	id     int64 // the item's id; 0 for a named part not stored yet
	data   []byte
	digest []byte // nil until computed
	// depth is how many segment lists deep the item's form is nested: 0 for one stored as its
	// bytes, -1 while not known (an item an earlier transaction stored).
	depth int
}

// blobState is what a write transaction keeps of the items it wrote.
type blobState struct {
	pieces map[string][]*piece // by task
	zero   map[int64]string    // items whose count reached 0, with their task
	// delta is the change of each item's count that the transaction has not written yet: a count
	// is written once per transaction (flushRefs), because an UPDATE of an item's row rewrites
	// the whole row, its bytes included.
	delta map[int64]refDelta
}

// refDelta is a change of an item's count, with the item's task.
type refDelta struct {
	ix string
	n  int64
}

// wtx is a write transaction: the database transaction and the items written in it.
type wtx struct {
	*sql.Tx
	blobs blobState
	// migrating: a migration stores items whole and keeps none of their bytes (migrate4).
	migrating bool
}

func newWtx(tx *sql.Tx) *wtx {
	return &wtx{Tx: tx, blobs: blobState{pieces: map[string][]*piece{}, zero: map[int64]string{}, delta: map[int64]refDelta{}}}
}

// NameParts names bytes that values written later in this transaction for task ix embed
// (connectivity v2 4.4.5 item 10): such a value references the part where it carries it instead of
// holding a copy, and a value equal to a part is the same item. A part that no value embeds or
// equals is not stored. Parts shorter than minSplice bytes are ignored.
func (t *Tx) NameParts(ix string, parts ...[]byte) {
	for _, p := range parts {
		if len(p) >= minSplice {
			t.tx.remember(ix, &piece{data: p})
		}
	}
}

func (w *wtx) remember(ix string, p *piece) {
	if !w.migrating {
		w.blobs.pieces[ix] = append(w.blobs.pieces[ix], p)
	}
}

// blobDigest is the digest of an item of b's task with the bytes v.
func (b *fieldBox) blobDigest(v []byte) []byte {
	m := hmac.New(sha256.New, b.mac)
	m.Write([]byte(ColBlob))
	m.Write([]byte{0})
	m.Write(v)
	return m.Sum(nil)
}

// putBlob stores v as an item of b's task and returns its id, which carries one new reference for
// the caller to store in a _ref column; an empty or nil value has no item (0).
func (w *wtx) putBlob(b *fieldBox, v []byte) (int64, error) {
	if len(v) == 0 {
		return 0, nil
	}
	d := b.blobDigest(v)
	ps := w.blobs.pieces[b.ix]
	for _, p := range ps {
		if p.id != 0 && bytes.Equal(p.digest, d) {
			return p.id, w.addRefs(b.ix, p.id, 1)
		}
	}
	var id int64
	switch err := w.QueryRow(`SELECT id FROM ix_blob WHERE ix=? AND digest=?`, b.ix, d).Scan(&id); {
	case err == nil:
		if err := w.addRefs(b.ix, id, 1); err != nil {
			return 0, err
		}
		w.remember(b.ix, &piece{id: id, data: v, digest: d, depth: -1})
		return id, nil
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	var p *piece
	for _, q := range ps {
		if q.id == 0 && len(q.data) == len(v) && bytes.Equal(q.data, v) {
			p = q
			break
		}
	}
	if p == nil {
		p = &piece{data: v}
		w.remember(b.ix, p)
	}
	p.digest = d
	if err := w.storePiece(b, p, 1); err != nil {
		return 0, err
	}
	return p.id, nil
}

// addRefs adds n references to item id of task ix, written before the transaction commits
// (flushRefs).
func (w *wtx) addRefs(ix string, id, n int64) error {
	d := w.blobs.delta[id]
	w.blobs.delta[id] = refDelta{ix: ix, n: d.n + n}
	return nil
}

// flushRefs writes the counts the transaction changed, each item's once, and records the items
// whose count is then 0. A change that nets to nothing writes nothing: an approval that takes a
// held delegation's items over, for one, leaves them untouched.
func (w *wtx) flushRefs() error {
	if len(w.blobs.delta) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(w.blobs.delta))
	for id := range w.blobs.delta {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	delta := w.blobs.delta
	w.blobs.delta = map[int64]refDelta{}
	for _, id := range ids {
		d := delta[id]
		if d.n == 0 {
			continue
		}
		var refs int64
		switch err := w.QueryRow(`UPDATE ix_blob SET refs=refs+? WHERE id=? AND ix=? RETURNING refs`, d.n, id, d.ix).Scan(&refs); {
		case errors.Is(err, sql.ErrNoRows):
			if d.n > 0 {
				return fmt.Errorf("interactions: payload item %d is gone", id)
			}
			continue // gone with its task's data key
		case err != nil:
			return err
		}
		if refs <= 0 {
			w.blobs.zero[id] = d.ix
		}
	}
	return nil
}

// span is where a candidate stands in a value.
type span struct {
	start, end int
	p          *piece
}

// storePiece inserts p, whose digest is set, as a new item with refs references: as a segment list
// when it embeds candidates of its task, whose items go in first (a list names lower ids only).
func (w *wtx) storePiece(b *fieldBox, p *piece, refs int64) error {
	spans := w.spansOf(b.ix, p)
	kept := spans[:0]
	for _, s := range spans {
		if err := w.ready(b, s.p); err != nil {
			return err
		}
		if s.p.depth >= 0 && s.p.depth < maxBlobDepth {
			kept = append(kept, s)
		}
	}
	form, depth := encodeForm(p.data, kept)
	sealed, err := b.sealField(ColBlob, form)
	if err != nil {
		return err
	}
	res, err := w.Exec(`INSERT INTO ix_blob(ix,digest,refs,data) VALUES(?,?,?,?)`, b.ix, p.digest, refs, sealed)
	if err != nil {
		return err
	}
	if p.id, err = res.LastInsertId(); err != nil {
		return err
	}
	p.depth = depth
	if refs == 0 {
		w.blobs.zero[p.id] = b.ix
	}
	counts := map[int64]int64{}
	for _, s := range kept {
		counts[s.p.id]++
	}
	for id, n := range counts {
		if err := w.addRefs(b.ix, id, n); err != nil {
			return err
		}
	}
	return nil
}

// ready makes candidate p an item whose depth is known: a named part is stored (with no reference
// yet: the list that embeds it adds them), or found under its digest when an earlier transaction
// stored the same bytes; an item of unknown depth has it read.
func (w *wtx) ready(b *fieldBox, p *piece) error {
	if p.id == 0 {
		if p.digest == nil {
			p.digest = b.blobDigest(p.data)
		}
		switch err := w.QueryRow(`SELECT id FROM ix_blob WHERE ix=? AND digest=?`, b.ix, p.digest).Scan(&p.id); {
		case errors.Is(err, sql.ErrNoRows):
			p.id = 0
			return w.storePiece(b, p, 0)
		case err != nil:
			return err
		}
		p.depth = -1
	}
	if p.depth < 0 {
		d, err := depthOf(w, b, p.id, 0)
		if err != nil {
			return err
		}
		p.depth = d
	}
	return nil
}

// spansOf finds the candidates of task ix in p's bytes: the pieces shorter than p, at least
// minSplice long and not nested too deep, longest first, every occurrence that overlaps none found
// before, in the order they stand.
func (w *wtx) spansOf(ix string, p *piece) []span {
	var cands []*piece
	for _, q := range w.blobs.pieces[ix] {
		// One nested as deep as an item may be cannot be referenced; one of unknown depth is
		// read when it is found (ready).
		if q != p && len(q.data) >= minSplice && len(q.data) < len(p.data) && q.depth < maxBlobDepth {
			cands = append(cands, q)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool { return len(cands[i].data) > len(cands[j].data) })
	var spans []span
	for _, c := range cands {
		for off := 0; off+len(c.data) <= len(p.data) && len(spans) < maxSegments; {
			i := bytes.Index(p.data[off:], c.data)
			if i < 0 {
				break
			}
			s, e := off+i, off+i+len(c.data)
			if end := overlapEnd(spans, s, e); end > 0 {
				// Every occurrence that starts before end overlaps the same span.
				off = end
				continue
			}
			spans = append(spans, span{start: s, end: e, p: c})
			off = e
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	return spans
}

// overlapEnd is the furthest end of the spans that [s, e) overlaps, or 0 when it overlaps none.
func overlapEnd(spans []span, s, e int) int {
	end := 0
	for _, x := range spans {
		if s < x.end && x.start < e && x.end > end {
			end = x.end
		}
	}
	return end
}

// encodeForm is the stored form of v with the spans (sorted, not overlapping, their items stored)
// replaced by references, and its depth.
func encodeForm(v []byte, spans []span) ([]byte, int) {
	if len(spans) == 0 {
		out := appendHead(make([]byte, 0, len(v)+9), cborBytes, uint64(len(v)))
		return append(out, v...), 0
	}
	n, pos, depth := 0, 0, 0
	for _, s := range spans {
		if s.start > pos {
			n++
		}
		n++
		pos = s.end
		depth = max(depth, s.p.depth+1)
	}
	if pos < len(v) {
		n++
	}
	out := appendHead(nil, cborArray, uint64(n))
	pos = 0
	for _, s := range spans {
		if s.start > pos {
			out = appendHead(out, cborBytes, uint64(s.start-pos))
			out = append(out, v[pos:s.start]...)
		}
		out = appendHead(out, cborUint, uint64(s.p.id))
		pos = s.end
	}
	if pos < len(v) {
		out = appendHead(out, cborBytes, uint64(len(v)-pos))
		out = append(out, v[pos:]...)
	}
	return out, depth
}

// The CBOR major types of a stored form.
const (
	cborUint  = 0
	cborBytes = 2
	cborArray = 4
)

// appendHead appends a CBOR head of a definite length in its shortest form, as CoreDet writes it.
func appendHead(b []byte, major byte, n uint64) []byte {
	m := major << 5
	switch {
	case n < 24:
		return append(b, m|byte(n))
	case n <= math.MaxUint8:
		return append(b, m|24, byte(n))
	case n <= math.MaxUint16:
		return append(b, m|25, byte(n>>8), byte(n))
	case n <= math.MaxUint32:
		return append(b, m|26, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	return append(b, m|27, byte(n>>56), byte(n>>48), byte(n>>40), byte(n>>32), byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
}

// errBlobForm is a stored form that is not one this package writes.
var errBlobForm = errors.New("interactions: payload item has no valid stored form")

// readHead reads a CBOR head of a definite length in its shortest form.
func readHead(b []byte) (major byte, n uint64, rest []byte, err error) {
	if len(b) == 0 {
		return 0, 0, nil, errBlobForm
	}
	major, ai := b[0]>>5, b[0]&0x1f
	var size int
	var min uint64
	switch {
	case ai < 24:
		return major, uint64(ai), b[1:], nil
	case ai == 24:
		size, min = 1, 24
	case ai == 25:
		size, min = 2, math.MaxUint8+1
	case ai == 26:
		size, min = 4, math.MaxUint16+1
	case ai == 27:
		size, min = 8, math.MaxUint32+1
	default:
		return 0, 0, nil, errBlobForm
	}
	if len(b) < 1+size {
		return 0, 0, nil, errBlobForm
	}
	for _, c := range b[1 : 1+size] {
		n = n<<8 | uint64(c)
	}
	if n < min {
		return 0, 0, nil, errBlobForm
	}
	return major, n, b[1+size:], nil
}

// segment is one element of a segment list: literal bytes, or the id of an item.
type segment struct {
	lit []byte
	ref int64
}

// decodeForm splits a stored form into the bytes of an item stored as its bytes, or its segments.
func decodeForm(form []byte) (raw []byte, segs []segment, err error) {
	major, n, rest, err := readHead(form)
	if err != nil {
		return nil, nil, err
	}
	switch major {
	case cborBytes:
		if uint64(len(rest)) != n {
			return nil, nil, errBlobForm
		}
		return rest, nil, nil
	case cborArray:
		if n > uint64(len(rest)) {
			return nil, nil, errBlobForm
		}
		segs = make([]segment, 0, n)
		for range n {
			m, k, r, err := readHead(rest)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case m == cborUint && k > 0 && k <= math.MaxInt64:
				segs = append(segs, segment{ref: int64(k)})
				rest = r
			case m == cborBytes && k <= uint64(len(r)):
				segs = append(segs, segment{lit: r[:k]})
				rest = r[k:]
			default:
				return nil, nil, errBlobForm
			}
		}
		if len(rest) != 0 {
			return nil, nil, errBlobForm
		}
		return nil, segs, nil
	}
	return nil, nil, errBlobForm
}

// errBlobGone is the error of an item that is gone or does not match its digest: ErrContentGone to
// a caller (connectivity v2 4.4.5 item 8).
func errBlobGone(id int64, why string) error {
	return fmt.Errorf("%w: payload item %d %s", ErrContentGone, id, why)
}

// errBlobCorrupt is the error of an item that is not one of this task's as this package writes it:
// another task's, nested too deep, naming a later item, or of no valid form. Like a field that does
// not open, it is never another task's content and never ErrNotFound.
func errBlobCorrupt(id int64, why string) error {
	return fmt.Errorf("%w: payload item %d %s", errFieldCorrupt, id, why)
}

// readForm reads and opens item id of b's task: its stored form and digest.
//
// Every statement that names an item by id names its task too: ids are not AUTOINCREMENT (item 8
// gives id INTEGER PRIMARY KEY), so the id of a freed item can be given to another task's next one,
// and a reference that outlived its item, or was moved, must never read, count or free that item.
// Only the error tells the two apart: an id another task holds is a damaged reference
// (errFieldCorrupt), one no task holds is gone.
func readForm(e execer, b *fieldBox, id int64) (form, digest []byte, err error) {
	var data []byte
	switch err := e.QueryRow(`SELECT digest, data FROM ix_blob WHERE id=? AND ix=?`, id, b.ix).Scan(&digest, &data); {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if e.QueryRow(`SELECT COUNT(*) FROM ix_blob WHERE id=?`, id).Scan(&n) == nil && n > 0 {
			return nil, nil, errBlobCorrupt(id, "belongs to another task")
		}
		return nil, nil, errBlobGone(id, "is gone")
	case err != nil:
		return nil, nil, err
	}
	form, err = b.openField(ColBlob, data)
	return form, digest, err
}

// depthOf is how many segment lists deep item id is nested, read from the store; level is how deep
// the read is already.
func depthOf(e execer, b *fieldBox, id int64, level int) (int, error) {
	if level > maxBlobDepth {
		return 0, errBlobCorrupt(id, "is nested too deep")
	}
	form, _, err := readForm(e, b, id)
	if err != nil {
		return 0, err
	}
	_, segs, err := decodeForm(form)
	if err != nil {
		return 0, errBlobCorrupt(id, err.Error())
	}
	if segs == nil {
		return 0, nil
	}
	d := 1
	for _, s := range segs {
		if s.ref == 0 {
			continue
		}
		if s.ref >= id {
			return 0, errBlobCorrupt(id, "names a later item")
		}
		cd, err := depthOf(e, b, s.ref, level+1)
		if err != nil {
			return 0, err
		}
		d = max(d, cd+1)
	}
	return d, nil
}

// blobReader reads the items of one task for one read: an item several values embed is read once.
type blobReader struct {
	e    execer
	b    *fieldBox
	seen map[int64][]byte // the bytes expanded so far
	ok   map[int64]bool   // the items whose digest was checked
}

func newBlobReader(e execer, b *fieldBox) *blobReader {
	return &blobReader{e: e, b: b, seen: map[int64][]byte{}, ok: map[int64]bool{}}
}

// value returns the bytes of item id, checked against its digest.
func (r *blobReader) value(id int64) ([]byte, error) {
	v, digest, err := r.expand(id, 0)
	if err != nil {
		return nil, err
	}
	if !r.ok[id] {
		if digest == nil {
			if err := r.e.QueryRow(`SELECT digest FROM ix_blob WHERE id=? AND ix=?`, id, r.b.ix).Scan(&digest); err != nil {
				return nil, errBlobGone(id, "is gone")
			}
		}
		if !hmac.Equal(r.b.blobDigest(v), digest) {
			return nil, errBlobGone(id, "does not match its digest")
		}
		r.ok[id] = true
	}
	return v, nil
}

// expand returns the bytes of item id, level lists below the item read, and its digest when it was
// read now.
func (r *blobReader) expand(id int64, level int) (v, digest []byte, err error) {
	if v, ok := r.seen[id]; ok {
		return v, nil, nil
	}
	if level > maxBlobDepth {
		return nil, nil, errBlobCorrupt(id, "is nested too deep")
	}
	form, digest, err := readForm(r.e, r.b, id)
	if err != nil {
		return nil, nil, err
	}
	raw, segs, err := decodeForm(form)
	if err != nil {
		return nil, nil, errBlobCorrupt(id, err.Error())
	}
	if segs == nil {
		r.seen[id] = raw
		return raw, digest, nil
	}
	parts := make([][]byte, len(segs))
	total := 0
	for i, s := range segs {
		if s.ref == 0 {
			parts[i] = s.lit
		} else {
			if s.ref >= id {
				return nil, nil, errBlobCorrupt(id, "names a later item")
			}
			if parts[i], _, err = r.expand(s.ref, level+1); err != nil {
				return nil, nil, err
			}
		}
		total += len(parts[i])
	}
	v = make([]byte, 0, total)
	for _, p := range parts {
		v = append(v, p...)
	}
	r.seen[id] = v
	return v, digest, nil
}

// releaseBlob removes one reference to item id of task ix (0: none). An item whose count reaches 0
// is deleted before the transaction commits (sweepBlobs). An item gone already went with its
// task's data key.
func (w *wtx) releaseBlob(ix string, id int64) error {
	if id == 0 {
		return nil
	}
	return w.addRefs(ix, id, -1)
}

// releaseRefs is releaseBlob for every id of refs.
func (w *wtx) releaseRefs(ix string, refs ...sql.NullInt64) error {
	for _, r := range refs {
		if r.Valid {
			if err := w.releaseBlob(ix, r.Int64); err != nil {
				return err
			}
		}
	}
	return nil
}

// sweepBlobs deletes the items whose count is 0 at the end of the transaction, and removes the
// references their segment lists hold, until no such item is left (connectivity v2 4.4.5 item 12).
// The caller commits next.
func (w *wtx) sweepBlobs() error {
	boxes := map[string]*fieldBox{}
	for {
		if err := w.flushRefs(); err != nil {
			return err
		}
		if len(w.blobs.zero) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(w.blobs.zero))
		for id := range w.blobs.zero {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
		zero := w.blobs.zero
		w.blobs.zero = map[int64]string{}
		for _, id := range ids {
			ix := zero[id]
			var refs int64
			switch err := w.QueryRow(`SELECT refs FROM ix_blob WHERE id=? AND ix=?`, id, ix).Scan(&refs); {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			case refs > 0:
				continue
			}
			b, ok := boxes[ix]
			if !ok {
				var err error
				if b, err = boxOf(w, ix); err != nil && !errors.Is(err, ErrContentGone) {
					return err
				}
				boxes[ix] = b
			}
			var segs []segment
			if b != nil {
				// Without the task's key, or from a damaged item, the references cannot be read:
				// the items they name go when the key's deletion purges the task's items.
				form, _, err := readForm(w, b, id)
				switch {
				case err == nil:
					_, segs, _ = decodeForm(form)
				case !errors.Is(err, errFieldCorrupt) && !errors.Is(err, ErrContentGone):
					return err
				}
			}
			if _, err := w.Exec(`DELETE FROM ix_blob WHERE id=? AND ix=?`, id, ix); err != nil {
				return err
			}
			for _, s := range segs {
				if err := w.releaseBlob(ix, s.ref); err != nil {
					return err
				}
			}
		}
	}
}

// purgeBlobs deletes every item of task ix, in the transaction that deletes its data key: none of
// them can be read any more (connectivity v2 4.4.5 item 12).
func (w *wtx) purgeBlobs(ix string) error {
	delete(w.blobs.pieces, ix)
	for id, x := range w.blobs.zero {
		if x == ix {
			delete(w.blobs.zero, id)
		}
	}
	for id, d := range w.blobs.delta {
		if d.ix == ix {
			delete(w.blobs.delta, id)
		}
	}
	_, err := w.Exec(`DELETE FROM ix_blob WHERE ix=?`, ix)
	return err
}

// refArg is what a _ref column stores for item id: NULL for none.
func refArg(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// marker is what the old column of a moved value stores (connectivity v2 4.4.5 item 9): NULL for a
// NULL value, the empty value otherwise; the bytes are the item's.
func marker(v []byte) any {
	if v == nil {
		return nil
	}
	return []byte{}
}

// readRef returns the value a moved column holds: the item's bytes when ref names one; otherwise
// the old column's value as stored, NULL, empty or a field under its own label.
func (r *blobReader) readRef(col Column, ref sql.NullInt64, old []byte) ([]byte, error) {
	if ref.Valid {
		return r.value(ref.Int64)
	}
	return r.b.get(col, old)
}

// readRefText is readRef for a text column.
func (r *blobReader) readRefText(col Column, ref sql.NullInt64, old string) (string, error) {
	if ref.Valid {
		v, err := r.value(ref.Int64)
		return string(v), err
	}
	return r.b.getText(col, old)
}

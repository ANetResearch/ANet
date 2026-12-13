package daemon

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ANetResearch/ANetCore/delegation"
)

// storedItemBytes is the sum of the stored lengths of task ix's payload items in d's store
// (connectivity v2 4.4.5 item 8).
func storedItemBytes(t *testing.T, d *Daemon, ix string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(d.layout.InteractionsDir(), "interactions.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int64
	if err := db.QueryRow(`SELECT COALESCE(SUM(length(data)), 0) FROM ix_blob WHERE ix=?`, ix).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// payloadLetters is n bytes of text that no shorter run repeats.
func payloadLetters(n int, seed uint32) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b strings.Builder
	b.Grow(n)
	x := seed + 1
	for range n {
		x = x*1664525 + 1013904223
		b.WriteByte(alphabet[(x>>24)%uint32(len(alphabet))])
	}
	return b.String()
}

// pngOf is a file that sniffs as image/png, n bytes long.
func pngOf(n int, seed uint32) []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), payloadLetters(n-8, seed)...)
}

// Connectivity v2 4.4.5 items 10 and 11 through the daemon: a capability call's args travel in
// the TaskDoc, the first message and the DelegateReq, and its file in the DelegateReq and the
// attachment row; the requester stores each once. The provider stores the TaskDoc once.
func TestACallsPayloadIsStoredOnceOnEachSide(t *testing.T) {
	const slack = 64 << 10
	req, prov, _ := filesFixture(t, false)
	onePNG := CapFilesConfig{Count: 1, MaxBytes: 1 << 20, Types: []string{"image/png"}}
	if err := prov.SetPublicCapabilities([]PublicCapability{{ID: filesCap, Files: &onePNG, MaxArgsBytes: 4 << 20}}); err != nil {
		t.Fatal(err)
	}
	args := payloadLetters(2<<20, 1)
	file := attOf(t, "a.png", pngOf(512<<10, 2))
	id, err := newInteractionID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := req.delegateCapabilityCtx(context.Background(), id, prov.AID(), filesCap, map[string]any{"k": args},
		[]delegation.Attachment{file}, "", nil); err != nil {
		t.Fatal(err)
	}
	payload := int64(len(args) + len(file.Data))
	if n := storedItemBytes(t, req, id); n > payload+slack {
		t.Fatalf("the requester stores %d bytes of items for a payload of %d", n, payload)
	}
	if err := prov.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := storedItemBytes(t, prov, id); n == 0 || n > payload+slack {
		t.Fatalf("the provider stores %d bytes of items for a payload of %d", n, payload)
	}
	ix, err := req.ix.Get(id)
	if err != nil || !strings.Contains(string(ix.RequestDoc), args) {
		t.Fatalf("the requester's TaskDoc: %v", err)
	}
}

// A natural-language delegation stores its file in the transaction of the task and its outbox row,
// so the DelegateReq references the file's item, and the goal once; a conversation message's text
// and file are stored once with the ChatMsg that carries them.
func TestATextTasksPayloadIsStoredOnce(t *testing.T) {
	const slack = 64 << 10
	srv := newFakeHub(t)
	req := registered(t, srv.URL, "req")
	prov := registered(t, srv.URL, "prov")
	goal := payloadLetters(1<<20, 3)
	file := attOf(t, "a.png", pngOf(256<<10, 4))
	id, err := req.DelegateAtts(context.Background(), prov.AID(), goal, []delegation.Attachment{file})
	if err != nil {
		t.Fatal(err)
	}
	payload := int64(len(goal) + len(file.Data))
	after := storedItemBytes(t, req, id)
	if after > payload+slack {
		t.Fatalf("the requester stores %d bytes of items for a payload of %d", after, payload)
	}
	if a, err := req.ix.AttachmentData(id, file.CID); err != nil || len(a.Data) != len(file.Data) {
		t.Fatalf("the delegation's file: %v", err)
	}
	body := payloadLetters(512<<10, 5)
	file2 := attOf(t, "b.png", pngOf(128<<10, 6))
	if _, err := req.sendMessage(context.Background(), id, body, []delegation.Attachment{file2}, nil); err != nil {
		t.Fatal(err)
	}
	more := int64(len(body) + len(file2.Data))
	if n := storedItemBytes(t, req, id); n > after+more+slack {
		t.Fatalf("the message added %d bytes of items for %d", n-after, more)
	}
	if a, err := req.ix.AttachmentData(id, file2.CID); err != nil || len(a.Data) != len(file2.Data) {
		t.Fatalf("the message's file: %v", err)
	}
}

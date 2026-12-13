package daemon

// hubpool_watch.go: the delivery status of a handed version over the hub's watch channel
// (connectivity v2 3.2, through the node's hub pool). At the first status check after the
// hand-over (2 s), a row whose versions one hub holds is watched instead of asked: the status
// schedule waits while the watch is open (at most 15 minutes after the hand-over); a done with
// a token that checks confirms the row and is answered with got; when the watch ends without a
// confirmation, the schedule resumes, and after a refusal or an early close (4503, rev 5) one
// POST /relay/status follows within 60 s.

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// watchLifeMS is how long after the hand-over a version is watched (3.2: 15 minutes).
const watchLifeMS = 15 * 60 * 1000

// watchFallbackSpreadMS: after a watch ended early, the one status query comes within this
// (a variable for tests).
var watchFallbackSpreadMS uint64 = 60 * 1000

// Counters of the watch.
const (
	cntDAckConfirmedWatch = "dack-confirmed-watch" // a done over a watch confirmed the row
	cntWatchFallback      = "watch-fallback"       // a watch was refused or ended early: /relay/status
)

// outboxWatches are the open watches by outbox row, and the newest version each row was watched
// for (a version is watched once).
type outboxWatches struct {
	mu    sync.Mutex
	open  map[int64]nodesvc.Watch
	tried map[int64]uint64
}

// watchOutbox is called by queryOutbox before it asks: true when a watch carries the row's
// status now, and no query is made.
func (d *Daemon) watchOutbox(row *interactions.OutboxRow, stored []interactions.OutboxVer, hub string) bool {
	v := d.poolView()
	if v == nil || hub == "" {
		return false
	}
	now := d.nowMS()
	views := d.verViews(row.ID, stored, hub, now)
	groups := statusGroups(views, stored)
	if len(groups) != 1 {
		return false
	}
	q := groups[0]
	var newest uint64
	var handedAt uint64
	for _, ver := range q.vers {
		if ver.Ver > newest {
			newest, handedAt = ver.Ver, uint64(max(ver.HandedAt, 0))
		}
	}
	w := &d.watches
	w.mu.Lock()
	if w.open == nil {
		w.open, w.tried = map[int64]nodesvc.Watch{}, map[int64]uint64{}
	}
	if _, ok := w.open[row.ID]; ok {
		w.mu.Unlock()
		return true
	}
	if w.tried[row.ID] >= newest || handedAt == 0 || now >= handedAt+watchLifeMS {
		w.mu.Unlock()
		return false
	}
	w.tried[row.ID] = newest
	w.mu.Unlock()
	items := make([]nodesvc.WatchItem, 0, len(q.vers))
	for _, ver := range q.vers {
		var k seal.AckKey
		copy(k[:], ver.AckKey)
		h := k.Handle()
		clear(k[:])
		items = append(items, nodesvc.WatchItem{RID: hubapi.B64(ver.RID), Handle: hubapi.B64(h[:])})
	}
	deadline := handedAt + watchLifeMS
	watch, err := v.Watch(d.ctx, nodesvc.WatchRequest{Hub: hub, Items: items, ViaHub: q.viaHub,
		Deadline: time.UnixMilli(int64(deadline))})
	if err != nil {
		d.count(cntWatchFallback)
		return false // the status query goes now
	}
	w.mu.Lock()
	w.open[row.ID] = watch
	w.mu.Unlock()
	// The schedule waits for the watch.
	d.setCheckAt(row.ID, row.CheckN, deadline)
	keys := ackKeysOf(q.vers)
	vers := append([]interactions.OutboxVer(nil), q.vers...)
	d.goBackground(func() { d.followWatch(row.ID, row.CheckN, vers, keys, watch) })
	return true
}

// followWatch applies a watch's status frames to row id until the watch ends.
func (d *Daemon) followWatch(id int64, checkN int, vers []interactions.OutboxVer, keys []seal.AckKey, watch nodesvc.Watch) {
	defer clearAckKeys(keys)
	byRID := map[string]uint64{}
	for _, v := range vers {
		byRID[hubapi.B64(v.RID)] = v.Ver
	}
	confirmed := false
	unknown := map[uint64]bool{}
	for {
		var items []nodesvc.WatchStatusItem
		var open bool
		select {
		case items, open = <-watch.Status():
		case <-d.ctx.Done():
			// The identity stops: the pool closes its watches spread over time (SR-22) when it
			// detaches; the row's status is asked again at the next start.
			return
		}
		if !open {
			break
		}
		now := d.nowMS()
		states := map[uint64]string{}
		for _, it := range items {
			ver, ok := byRID[it.RID]
			if !ok || confirmed {
				continue
			}
			switch it.State {
			case hubapi.RelayStatusDone:
				dack, err := hubapi.DecodeB64(it.DAck, -1)
				if err == nil && len(dack) == seal.DAckLen {
					if _, o, n, noteOK, ok := seal.VerifyDAck(keys, dack); ok {
						if !noteOK {
							d.count(cntDAckNoteInvalid)
						}
						if err := d.confirmOutbox(id, o, n, cntDAckConfirmedWatch); err != nil && !errors.Is(err, interactions.ErrNotFound) {
							d.countErr(cntDAckStatusError, err)
							continue
						}
						confirmed = true
						watch.Got([]string{it.RID})
						continue
					}
				}
				d.count(cntDAckInvalid)
				states[ver], unknown[ver] = interactions.OutboxUnknown, true
			case hubapi.RelayStatusQueued:
				states[ver] = interactions.OutboxQueued
				delete(unknown, ver)
			case hubapi.RelayStatusUnknown:
				states[ver], unknown[ver] = interactions.OutboxUnknown, true
			}
		}
		for ver, st := range states {
			d.outboxMem.noteQuery(id, ver, st, false, now)
		}
		if !confirmed && len(unknown) == len(vers) {
			// The hub holds none of the versions: the schedule decides (sent again after the
			// backoff), at once.
			watch.Close()
		}
	}
	end := watch.End()
	w := &d.watches
	w.mu.Lock()
	delete(w.open, id)
	w.mu.Unlock()
	if confirmed {
		return
	}
	at := d.nowMS()
	if end.Fallback {
		d.count(cntWatchFallback)
		at += randUint64(watchFallbackSpreadMS)
	}
	d.setCheckAt(id, checkN, at)
	d.kickOutbox()
}

// setCheckAt moves row id's next status check to at (unix ms).
func (d *Daemon) setCheckAt(id int64, checkN int, at uint64) {
	err := d.ix.Update(func(tx *interactions.Tx) error {
		return tx.NoteOutboxCheck(id, interactions.OutboxCheck{CheckAt: int64(at), CheckN: checkN})
	})
	if err != nil && !errors.Is(err, interactions.ErrNotFound) {
		d.countErr(cntDAckStatusError, err)
	}
}

// randUint64 is uniform in [0, n).
func randUint64(n uint64) uint64 {
	if n == 0 {
		return 0
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint64(b[:]) % n
}

// outboxHub is the hub the outbox's next attempt goes through and whose versions it asks about
// ("ask before you send again" holds per hub, 3.3.4): the pool's choice for a send under a
// capability, the configured hub outside a pool.
func (d *Daemon) outboxHub() string {
	if h, err := d.sendHub(seal.AccessKindCap); err == nil && h != "" {
		return h
	}
	return d.configuredHub()
}

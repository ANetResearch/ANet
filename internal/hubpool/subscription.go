package hubpool

import (
	"sync"
	"time"
)

// rowState is where one offered mailbox row stands.
type rowState uint8

const (
	rowPending  rowState = iota + 1 // offered, the pipeline has not decided yet
	rowAcking                       // acknowledged, the hub has not confirmed (acked) yet
	rowDeferred                     // deferred: it stays in the mailbox and is offered again by redo
)

// subscription is one identity at one hub, across connections: its resume cursor (3.1.5) and the
// rows offered to it that are not yet confirmed gone.
type subscription struct {
	h    *hub
	m    *member
	role string
	// pinRefused: the identity's join pin differs from the hub's (logged once, review L-4).
	pinRefused bool

	mu        sync.Mutex
	loaded    bool
	doneTo    uint64 // every row up to it was acked (confirmed) or deferred
	persisted uint64 // the cursor last handed to SetCursor
	rows      map[uint64]rowState
	maxSeen   uint64
	lastDrain time.Time
	// A redo round (review R-2): the deferred rows when it began, which of them the hub offered
	// again, and how many rounds in a row missed each. A deferred row two rounds miss is gone.
	redoRows    map[uint64]bool
	redoOffered map[uint64]bool
	redoMissed  map[uint64]int
}

func newSubscription(h *hub, m *member, role string) *subscription {
	return &subscription{h: h, m: m, role: role, rows: map[uint64]rowState{}}
}

// load reads the persisted cursor once the hub's AID is known.
func (s *subscription) load(hubAID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded || hubAID == "" {
		return
	}
	s.loaded = true
	c := s.m.id.Cursor(hubAID)
	s.doneTo, s.persisted = max(s.doneTo, c), c
}

// after is the cursor a sub (or a long poll) starts after.
func (s *subscription) after() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.doneTo
}

// offer records that the hub offered row id. It reports false for a row the pipeline is still
// deciding or whose ack is unconfirmed (a second offer of it, after a redo, is dropped); a
// deferred row offered again is decided again.
func (s *subscription) offer(id uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.rows[id] {
	case rowPending, rowAcking:
		return false
	}
	s.rows[id] = rowPending
	s.maxSeen = max(s.maxSeen, id)
	if s.redoRows[id] {
		s.redoOffered[id] = true
	}
	return true
}

// redoMissLimit is how many redo rounds in a row a deferred row may miss before it is forgotten.
const redoMissLimit = 2

// startRedo begins a redo round: the deferred rows now are the ones the hub should offer again.
func (s *subscription) startRedo() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redoRows, s.redoOffered = map[uint64]bool{}, map[uint64]bool{}
	for id, st := range s.rows {
		if st == rowDeferred {
			s.redoRows[id] = true
		}
	}
}

// abandonRedo ends a redo round without a verdict.
func (s *subscription) abandonRedo() {
	s.mu.Lock()
	s.redoRows, s.redoOffered = nil, nil
	s.mu.Unlock()
}

// endRedo ends a redo round once the hub has had the time to offer everything after its start:
// a poll page without more, or on the push channel the next redo, RedoEvery later (a hub that
// holds no row after the redo's after sends no frame at all). A deferred row the round did not
// offer again counts a miss; one that misses redoMissLimit rounds in a row is gone (a large row
// the poll no longer returns, SR-23) and is forgotten, so that it holds neither the cursor, the
// drained round nor the epoch keys (review R-2). It returns the forgotten ids, which the caller
// releases.
func (s *subscription) endRedo() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.redoRows == nil {
		return nil
	}
	if s.redoMissed == nil {
		s.redoMissed = map[uint64]int{}
	}
	var gone []uint64
	for id := range s.redoRows {
		if s.redoOffered[id] || s.rows[id] != rowDeferred {
			delete(s.redoMissed, id)
			continue
		}
		s.redoMissed[id]++
		if s.redoMissed[id] >= redoMissLimit {
			delete(s.redoMissed, id)
			delete(s.rows, id)
			gone = append(gone, id)
		}
	}
	s.redoRows, s.redoOffered = nil, nil
	if len(gone) > 0 {
		s.recomputeLocked()
	}
	return gone
}

// decided records the pipeline's decision on row id.
func (s *subscription) decided(id uint64, deferred bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[id]; !ok {
		return
	}
	if deferred {
		s.rows[id] = rowDeferred
	} else {
		s.rows[id] = rowAcking
	}
	s.recomputeLocked()
}

// confirmed records that the hub confirmed the acks of ids (acked frame, or a 200 /relay/ack).
func (s *subscription) confirmed(ids []uint64) {
	s.mu.Lock()
	for _, id := range ids {
		delete(s.rows, id)
	}
	s.recomputeLocked()
	s.mu.Unlock()
	hubAID := s.h.pinned()
	for _, id := range ids {
		s.m.id.Released(hubAID, id)
	}
}

// connLost forgets the rows that were being decided or acked on a connection that ended: the hub
// offers them again, and the receive pipeline answers a second copy as it answered the first.
func (s *subscription) connLost() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, st := range s.rows {
		if st != rowDeferred {
			delete(s.rows, id)
		}
	}
	// What was offered above the cursor is offered again; until then nothing above it counts
	// as seen, so the cursor cannot pass a row that was never decided.
	s.maxSeen = s.doneTo
	// A redo round whose answer may have been lost gives no verdict.
	s.redoRows, s.redoOffered = nil, nil
}

// recomputeLocked moves doneTo and the persisted cursor forward. Rows reach a subscription in
// ascending id order, so every row below the lowest undecided one was offered and decided.
func (s *subscription) recomputeLocked() {
	var low uint64
	var minDeferred uint64
	for id, st := range s.rows {
		switch st {
		case rowPending, rowAcking:
			if low == 0 || id < low {
				low = id
			}
		case rowDeferred:
			if minDeferred == 0 || id < minDeferred {
				minDeferred = id
			}
		}
	}
	cand := s.maxSeen
	if low != 0 {
		cand = low - 1
	}
	s.doneTo = max(s.doneTo, cand)
	persist := s.doneTo
	if minDeferred != 0 && minDeferred-1 < persist {
		persist = minDeferred - 1
	}
	if persist > s.persisted {
		s.persisted = persist
		hubAID := s.h.pinned()
		if hubAID != "" {
			if err := s.m.id.SetCursor(hubAID, persist); err != nil {
				s.h.p.logf("hubpool: %s: the resume cursor for %s: %v", s.m.name, hostOf(s.h.url), err)
			}
		}
	}
}

// idle reports whether no row is pending, being acked or deferred.
func (s *subscription) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows) == 0
}

// lowestDeferred is the lowest deferred row id (0 for none).
func (s *subscription) lowestDeferred() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var low uint64
	for id, st := range s.rows {
		if st == rowDeferred && (low == 0 || id < low) {
			low = id
		}
	}
	return low
}

// decidedUpTo reports whether every offered row up to id was decided (acked and confirmed, or
// deferred).
func (s *subscription) decidedUpTo(id uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for rid, st := range s.rows {
		if rid <= id && st != rowDeferred {
			return false
		}
	}
	return true
}

// drained hands the identity a drained round at this hub as of asOf (FS-K9).
func (s *subscription) drained(asOf uint64) {
	s.mu.Lock()
	s.lastDrain = s.h.p.now()
	s.mu.Unlock()
	if aid := s.h.pinned(); aid != "" {
		s.m.id.Drained(aid, asOf)
	}
}

// drainDue reports whether an idle drained round may be recorded now.
func (s *subscription) drainDue(now time.Time, every time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows) == 0 && now.Sub(s.lastDrain) >= every
}

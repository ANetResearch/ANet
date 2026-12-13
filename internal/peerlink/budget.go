package peerlink

// budget.go: the responder's limits of 4.1.7 (SR-14, SR-23): streams being read per remote
// endpoint, per node and per hosted identity; unprocessed body bytes per remote endpoint, per
// hosted identity and per node; and the token bucket per (remote endpoint, to).
//
// Only the endpoint's stream slots are taken before the header: they bound what one admitted
// endpoint can hold open before AdmittedPair, over all its connections (at most
// MaxConnsPerEndpoint). The node's slots, the identity's slots, the byte budgets and the bucket are
// consulted and charged only after AdmittedPair(from, to) is true (rev 3), so that busy versus
// unknown_to is no oracle, the maps never take attacker-chosen keys, and the contacts of one
// identity cannot take every node-wide slot or byte (SR-14, security review H-1 and L-1).
//
// The byte budgets hold the body bytes received and not yet decided: a delivery is charged as its
// bytes arrive, not by the size its header declares (review R-3), so a stream that declares a large
// body and sends nothing holds a slot until its body deadline but no bytes. Admission still
// requires that the declared size fit in what the budgets have free at that moment, so a body that
// cannot fit is refused before any byte is read; a body whose bytes find the budget full mid-way
// (other deliveries took it meanwhile) is refused busy at that point.

import (
	"errors"
	"io"
	"sync"
	"time"
)

// limits holds the node-wide responder state.
type limits struct {
	mu        sync.Mutex
	epSlots   map[EndpointID]int // streams before and during reading, by admitted remote endpoint
	nodeSlots int
	idSlots   map[string]int // by hosted AID
	nodeBytes uint64
	idBytes   map[string]uint64
	epBytes   map[EndpointID]uint64
	buckets   map[pairKey]*bucket
	order     []pairKey // insertion order of buckets, for the bound

	// Bounds (the constants; tests lower them).
	maxEPSlots, maxNodeSlots, maxIDSlots int
	maxNodeBytes, maxIDBytes, maxEPBytes uint64
}

type pairKey struct {
	from EndpointID
	to   string
}

// maxBuckets bounds the bucket map; past it the oldest bucket is dropped (it refills anyway).
const maxBuckets = 4096

func newLimits() *limits {
	return &limits{epSlots: map[EndpointID]int{}, idSlots: map[string]int{}, idBytes: map[string]uint64{},
		epBytes: map[EndpointID]uint64{}, buckets: map[pairKey]*bucket{},
		maxEPSlots: StreamsPerEndpoint, maxNodeSlots: StreamsPerNode, maxIDSlots: StreamsPerIdentity,
		maxNodeBytes: BytesPerNode, maxIDBytes: BytesPerIdentity, maxEPBytes: BytesPerEndpoint}
}

// endpointSlot takes one of the stream slots of the authenticated remote endpoint from, shared by
// all its connections; false when all are taken. from passed AdmittedConn (the handshake hook), so
// the map holds admitted endpoints only.
func (l *limits) endpointSlot(from EndpointID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.epSlots[from] >= l.maxEPSlots {
		return false
	}
	l.epSlots[from]++
	return true
}

func (l *limits) releaseEndpointSlot(from EndpointID) {
	l.mu.Lock()
	if l.epSlots[from]--; l.epSlots[from] <= 0 {
		delete(l.epSlots, from)
	}
	l.mu.Unlock()
}

// bodyHold is one admitted delivery's hold on the limits: its two stream slots and the body bytes
// charged so far.
type bodyHold struct {
	l    *limits
	from EndpointID
	to   string
	n    uint64 // bytes charged
	once sync.Once
}

// admitted admits a delivery of size bytes from `from` to the identity `to`: it takes one of the
// node's and one of the identity's stream slots and one token of the pair's bucket, when size fits
// in what the endpoint's, the identity's and the node's byte budgets have free now. It charges no
// bytes: charge does, as they arrive. All or nothing: on false nothing is taken. release undoes the
// slots and the bytes charged (the token is spent).
func (l *limits) admitted(from EndpointID, to string, size uint64, now time.Time) (*bodyHold, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nodeSlots >= l.maxNodeSlots || l.idSlots[to] >= l.maxIDSlots {
		return nil, false
	}
	if l.nodeBytes+size > l.maxNodeBytes || l.idBytes[to]+size > l.maxIDBytes || l.epBytes[from]+size > l.maxEPBytes {
		return nil, false
	}
	k := pairKey{from, to}
	b := l.buckets[k]
	if b == nil {
		b = newBucket(PairRate, PairBurst, now)
		l.buckets[k] = b
		l.order = append(l.order, k)
		if len(l.order) > maxBuckets {
			delete(l.buckets, l.order[0])
			l.order = l.order[1:]
		}
	}
	if !b.take(now) {
		return nil, false
	}
	l.nodeSlots++
	l.idSlots[to]++
	return &bodyHold{l: l, from: from, to: to}, true
}

// charge adds k received body bytes to the three budgets; false, charging nothing, when one of
// them has no room for them.
func (a *bodyHold) charge(k uint64) bool {
	l := a.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nodeBytes+k > l.maxNodeBytes || l.idBytes[a.to]+k > l.maxIDBytes || l.epBytes[a.from]+k > l.maxEPBytes {
		return false
	}
	l.nodeBytes += k
	l.idBytes[a.to] += k
	l.epBytes[a.from] += k
	a.n += k
	return true
}

// release gives back the slots and the bytes charged; a second call does nothing.
func (a *bodyHold) release() {
	a.once.Do(func() {
		l := a.l
		l.mu.Lock()
		defer l.mu.Unlock()
		l.nodeSlots--
		if l.idSlots[a.to]--; l.idSlots[a.to] <= 0 {
			delete(l.idSlots, a.to)
		}
		l.nodeBytes -= a.n
		if l.idBytes[a.to] -= a.n; l.idBytes[a.to] == 0 {
			delete(l.idBytes, a.to)
		}
		if l.epBytes[a.from] -= a.n; l.epBytes[a.from] == 0 {
			delete(l.epBytes, a.from)
		}
	})
}

// chargedReader charges every byte read from r to adm; a read that finds no room fails with
// errBudget (the bytes already read stay charged until release).
type chargedReader struct {
	r   io.Reader
	adm *bodyHold
}

// errBudget: the body's bytes found a byte budget full.
var errBudget = errors.New("peerlink: the byte budget is full")

func (c chargedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && !c.adm.charge(uint64(n)) {
		return 0, errBudget
	}
	return n, err
}

// bucket is a token bucket: rate tokens per second up to burst.
type bucket struct {
	tokens float64
	rate   float64
	burst  float64
	last   time.Time
}

func newBucket(rate, burst float64, now time.Time) *bucket {
	return &bucket{tokens: burst, rate: rate, burst: burst, last: now}
}

func (b *bucket) take(now time.Time) bool {
	if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens = min(b.burst, b.tokens+dt*b.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

package peerlink

// budget.go: the responder's limits of 4.1.7 (SR-14, SR-23): streams being read per connection,
// per node and per hosted identity; unprocessed body bytes per remote endpoint and per node; and
// the token bucket per (remote endpoint, to).
//
// (rev 3) The per-identity slots, the byte budgets and the bucket are consulted and charged only
// after AdmittedPair(from, to) is true, so that busy versus unknown_to is no oracle and the maps
// never take attacker-chosen keys: their keys are admitted pairs and admitted endpoints only.

import (
	"sync"
	"time"
)

// limits holds the node-wide responder state.
type limits struct {
	mu        sync.Mutex
	nodeSlots int
	idSlots   map[string]int // by hosted AID
	nodeBytes uint64
	epBytes   map[EndpointID]uint64
	buckets   map[pairKey]*bucket
	order     []pairKey // insertion order of buckets, for the bound

	// Bounds (the constants; tests lower them).
	maxNodeSlots, maxIDSlots int
	maxNodeBytes, maxEPBytes uint64
}

type pairKey struct {
	from EndpointID
	to   string
}

// maxBuckets bounds the bucket map; past it the oldest bucket is dropped (it refills anyway).
const maxBuckets = 4096

func newLimits() *limits {
	return &limits{idSlots: map[string]int{}, epBytes: map[EndpointID]uint64{}, buckets: map[pairKey]*bucket{},
		maxNodeSlots: StreamsPerNode, maxIDSlots: StreamsPerIdentity, maxNodeBytes: BytesPerNode, maxEPBytes: BytesPerEndpoint}
}

// nodeSlot takes one of the node's stream slots; false when all are taken.
func (l *limits) nodeSlot() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nodeSlots >= l.maxNodeSlots {
		return false
	}
	l.nodeSlots++
	return true
}

func (l *limits) releaseNodeSlot() {
	l.mu.Lock()
	l.nodeSlots--
	l.mu.Unlock()
}

// admitted charges an admitted delivery of size bytes from `from` to the identity `to`: one of
// the identity's stream slots, one token of the pair's bucket and size bytes of the endpoint's and
// the node's budgets. All or nothing: on false nothing is charged. release undoes the slot and the
// bytes (the token is spent).
func (l *limits) admitted(from EndpointID, to string, size uint64, now time.Time) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.idSlots[to] >= l.maxIDSlots {
		return nil, false
	}
	if l.nodeBytes+size > l.maxNodeBytes || l.epBytes[from]+size > l.maxEPBytes {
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
	l.idSlots[to]++
	l.nodeBytes += size
	l.epBytes[from] += size
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.idSlots[to]--; l.idSlots[to] <= 0 {
				delete(l.idSlots, to)
			}
			l.nodeBytes -= size
			if l.epBytes[from] -= size; l.epBytes[from] == 0 {
				delete(l.epBytes, from)
			}
		})
	}, true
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

// connSlots counts the streams being read on one connection.
type connSlots struct {
	mu sync.Mutex
	n  int
}

func (c *connSlots) take() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n >= StreamsPerConn {
		return false
	}
	c.n++
	return true
}

func (c *connSlots) release() {
	c.mu.Lock()
	c.n--
	c.mu.Unlock()
}

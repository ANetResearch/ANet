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

import (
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

// admitted charges an admitted delivery of size bytes from `from` to the identity `to`: one of
// the node's and one of the identity's stream slots, one token of the pair's bucket and size bytes
// of the endpoint's, the identity's and the node's budgets. All or nothing: on false nothing is
// charged. release undoes the slots and the bytes (the token is spent).
func (l *limits) admitted(from EndpointID, to string, size uint64, now time.Time) (release func(), ok bool) {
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
	l.nodeBytes += size
	l.idBytes[to] += size
	l.epBytes[from] += size
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.nodeSlots--
			if l.idSlots[to]--; l.idSlots[to] <= 0 {
				delete(l.idSlots, to)
			}
			l.nodeBytes -= size
			if l.idBytes[to] -= size; l.idBytes[to] == 0 {
				delete(l.idBytes, to)
			}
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

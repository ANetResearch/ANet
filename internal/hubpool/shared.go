package hubpool

// shared.go: anonymous answers that every identity at a hub shares (idle cost per node, 3.1,
// 8.4). GET /hub/kels (the hub key histories, KEL H-16) and GET /x402/issuance/head (the hub's
// supply head, PAY-S9) are unsigned and the same for every caller; each identity's daemon read
// them itself, so a node with 16 identities asked 16 times. The pool fetches each once per hub,
// keeps the 200 answer, and serves it to every identity whose home is that hub for the age the
// caller accepts; concurrent callers share one fetch.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

var _ nodesvc.SharedFetch = (*identityView)(nil)

// sharedRoutes are the routes SharedGet serves; any other is refused.
var sharedRoutes = map[string]bool{"/hub/kels": true, "/x402/issuance/head": true}

// Counters of the shared answers.
const (
	cntSharedFetch = "shared-fetch" // a shared answer fetched from a hub
	cntSharedHit   = "shared-hit"   // a shared answer served from the pool's copy
)

// sharedAnswers are the kept answers by hub key and route.
type sharedAnswers struct {
	mu      sync.Mutex
	kept    map[string]sharedAnswer
	flights map[string]*sharedFlight
}

type sharedAnswer struct {
	at   time.Time
	body []byte
}

type sharedFlight struct {
	done   chan struct{}
	status int
	body   []byte
	err    error
}

// SharedGet serves route at the identity's home hub.
func (v *identityView) SharedGet(ctx context.Context, route string, maxAge time.Duration) (int, []byte, error) {
	if !sharedRoutes[route] {
		return 0, nil, errors.New("hubpool: not a shared route")
	}
	return v.m.p.sharedGet(ctx, v.m.homeKey, route, maxAge)
}

func (p *Pool) sharedGet(ctx context.Context, key, route string, maxAge time.Duration) (int, []byte, error) {
	s := &p.shared
	id := key + " " + route
	now := p.now()
	s.mu.Lock()
	if a, ok := s.kept[id]; ok && now.Sub(a.at) <= maxAge {
		s.mu.Unlock()
		p.cnt.inc(cntSharedHit)
		return 200, a.body, nil
	}
	f := s.flights[id]
	if f == nil {
		if s.flights == nil {
			s.flights, s.kept = map[string]*sharedFlight{}, map[string]sharedAnswer{}
		}
		f = &sharedFlight{done: make(chan struct{})}
		s.flights[id] = f
		s.mu.Unlock()
		p.cnt.inc(cntSharedFetch)
		// The fetch runs on its own, under the pool's context, and every caller (the first one
		// too) waits on it with its own context: a caller's deadline is kept (review S-2).
		safego.Go(p.ctx, "hubpool.shared", func() { p.sharedFetch(f, id, key, route) })
	} else {
		s.mu.Unlock()
		p.cnt.inc(cntSharedHit)
	}
	select {
	case <-f.done:
		return f.status, f.body, f.err
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

// sharedFetch makes the request of flight f and keeps a 200 answer.
func (p *Pool) sharedFetch(f *sharedFlight, id, key, route string) {
	s := &p.shared
	cctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
	rep, err := p.httpc.anonGet(cctx, key, route, nil)
	cancel()
	f.status, f.body, f.err = rep.Status, rep.Body, err
	if err != nil && rep.Status != 0 {
		f.err = nil // a refusal is an answer: the caller reads its status
	}
	s.mu.Lock()
	delete(s.flights, id)
	if f.err == nil && f.status == 200 {
		s.kept[id] = sharedAnswer{at: p.now(), body: f.body}
	}
	s.mu.Unlock()
	close(f.done)
}

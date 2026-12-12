package node

// admission.go is the node's side of peer admission (4.1.4): per running identity, the admitted
// endpoints it reports (nodesvc.PeerIdentity.PeerAdmitted), and from them the two decisions the
// peer stack asks for — AdmittedConn (the union over running identities) and AdmittedPair (SR-3) —
// and the dispatch of a delivered envelope to the identity it names. An identity that stops is
// removed before its daemon closes (3.5.1), so nothing is delivered to a closing identity.

import (
	"context"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// peerDeliverLimit is the receive pipeline's limit for one peer delivery (2.2.1 step 4).
const peerDeliverLimit = 10 * time.Second

type admission struct {
	mu     sync.RWMutex
	byName map[string]*admitted
	byAID  map[string]*admitted
	union  map[nodesvc.EndpointID]int
}

type admitted struct {
	name string
	aid  string
	p    nodesvc.PeerIdentity
	set  map[nodesvc.EndpointID]bool
}

func newAdmission() *admission {
	return &admission{byName: map[string]*admitted{}, byAID: map[string]*admitted{}, union: map[nodesvc.EndpointID]int{}}
}

// attach registers the running identity name; a second attach replaces the first.
func (a *admission) attach(name string, p nodesvc.PeerIdentity) {
	e := &admitted{name: name, aid: p.AID(), p: p, set: toSet(p.PeerAdmitted())}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removeLocked(name)
	a.byName[name] = e
	a.byAID[e.aid] = e
	for id := range e.set {
		a.union[id]++
	}
}

// detach removes the identity name; idempotent.
func (a *admission) detach(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removeLocked(name)
}

func (a *admission) removeLocked(name string) {
	e := a.byName[name]
	if e == nil {
		return
	}
	delete(a.byName, name)
	if a.byAID[e.aid] == e {
		delete(a.byAID, e.aid)
	}
	for id := range e.set {
		if a.union[id]--; a.union[id] <= 0 {
			delete(a.union, id)
		}
	}
}

// changed recomputes the admitted set of name from its PeerIdentity.
func (a *admission) changed(name string) {
	a.mu.RLock()
	e := a.byName[name]
	a.mu.RUnlock()
	if e == nil {
		return
	}
	set := toSet(e.p.PeerAdmitted()) // outside the lock: it calls into the identity
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byName[name] != e {
		return // detached or replaced meanwhile
	}
	for id := range e.set {
		if a.union[id]--; a.union[id] <= 0 {
			delete(a.union, id)
		}
	}
	e.set = set
	for id := range set {
		a.union[id]++
	}
}

// conn is AdmittedConn: some running identity admits from.
func (a *admission) conn(from nodesvc.EndpointID) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.union[from] > 0
}

// pair is AdmittedPair: the identity whose AID is to runs here and admits from.
func (a *admission) pair(from nodesvc.EndpointID, to string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	e := a.byAID[to]
	return e != nil && e.set[from]
}

// inbound dispatches one delivered envelope to the identity to; a pair that is not admitted (any
// more) is a temporary refusal, so the sender falls back to the hub.
func (a *admission) inbound(ctx context.Context, from nodesvc.EndpointID, to string, env []byte) ([]byte, error) {
	a.mu.RLock()
	e := a.byAID[to]
	ok := e != nil && e.set[from]
	a.mu.RUnlock()
	if !ok {
		return nil, nodesvc.ErrTemporary
	}
	ctx, cancel := context.WithTimeout(ctx, peerDeliverLimit)
	defer cancel()
	return e.p.PeerReceive(ctx, from, env)
}

// running counts the attached identities.
func (a *admission) running() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.byName)
}

func toSet(ids []nodesvc.EndpointID) map[nodesvc.EndpointID]bool {
	s := make(map[nodesvc.EndpointID]bool, len(ids))
	for _, id := range ids {
		s[id] = true
	}
	return s
}

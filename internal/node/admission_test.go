package node

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

type fakePeerIdentity struct {
	aid   string
	mu    sync.Mutex
	set   []nodesvc.EndpointID
	got   []string
	panic bool // PeerReceive panics
}

// recOwner records the panics of an identity's code.
type recOwner struct {
	name string
	mu   sync.Mutex
	recs []safego.Record
}

func (o *recOwner) OwnerName() string { return o.name }
func (o *recOwner) Panicked(r safego.Record) {
	o.mu.Lock()
	o.recs = append(o.recs, r)
	o.mu.Unlock()
}

func ownerCtx(o safego.Owner) context.Context { return safego.WithOwner(context.Background(), o) }

func (f *fakePeerIdentity) AID() string { return f.aid }
func (f *fakePeerIdentity) PeerAdmitted() []nodesvc.EndpointID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]nodesvc.EndpointID(nil), f.set...)
}
func (f *fakePeerIdentity) PeerReceive(ctx context.Context, from nodesvc.EndpointID, env []byte) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("no deadline")
	}
	if f.panic {
		panic("receive pipeline of " + f.aid)
	}
	f.mu.Lock()
	f.got = append(f.got, string(env))
	f.mu.Unlock()
	return []byte("dack"), nil
}

func ep(b byte) nodesvc.EndpointID { var e nodesvc.EndpointID; e[0] = b; return e }

// AdmittedConn is the union over running identities; AdmittedPair is per identity (SR-3); a
// stopped identity leaves both at once (3.5.1).
func TestAdmission(t *testing.T) {
	a := newAdmission()
	alpha := &fakePeerIdentity{aid: "aid-alpha", set: []nodesvc.EndpointID{ep(1), ep(2)}}
	beta := &fakePeerIdentity{aid: "aid-beta", set: []nodesvc.EndpointID{ep(2), ep(3)}}
	a.attach("alpha", alpha, ownerCtx(&recOwner{name: "alpha"}))
	a.attach("beta", beta, ownerCtx(&recOwner{name: "beta"}))
	for _, c := range []struct {
		from nodesvc.EndpointID
		conn bool
		toA  bool
		toB  bool
	}{{ep(1), true, true, false}, {ep(2), true, true, true}, {ep(3), true, false, true}, {ep(4), false, false, false}} {
		if a.conn(c.from) != c.conn || a.pair(c.from, "aid-alpha") != c.toA || a.pair(c.from, "aid-beta") != c.toB {
			t.Errorf("endpoint %d: conn %v pairA %v pairB %v", c.from[0], a.conn(c.from), a.pair(c.from, "aid-alpha"), a.pair(c.from, "aid-beta"))
		}
	}
	if a.pair(ep(1), "aid-unknown") {
		t.Error("a pair for an identity not hosted")
	}
	// An endpoint admitted by alpha only cannot deliver to beta (SR-3), and is answered as a
	// temporary refusal by the dispatch too.
	if _, err := a.inbound(context.Background(), ep(1), "aid-beta", []byte("x")); !errors.Is(err, nodesvc.ErrTemporary) {
		t.Fatalf("inbound across identities: %v", err)
	}
	if d, err := a.inbound(context.Background(), ep(1), "aid-alpha", []byte("env")); err != nil || string(d) != "dack" || len(alpha.got) != 1 {
		t.Fatalf("inbound: %q %v", d, err)
	}
	// A change of alpha's set is seen after changed().
	alpha.mu.Lock()
	alpha.set = []nodesvc.EndpointID{ep(5)}
	alpha.mu.Unlock()
	a.changed("alpha")
	if a.conn(ep(1)) || !a.conn(ep(2)) || !a.conn(ep(5)) || a.pair(ep(1), "aid-alpha") {
		t.Error("after a change of alpha's set")
	}
	// beta stops: its endpoints leave the union, ep(2) included.
	a.detach("beta")
	a.detach("beta")
	if a.conn(ep(2)) || a.conn(ep(3)) || a.pair(ep(2), "aid-beta") || a.running() != 1 {
		t.Error("after beta stopped")
	}
	a.changed("beta") // a late change of a stopped identity changes nothing
	if a.conn(ep(3)) {
		t.Error("a stopped identity came back")
	}
	a.detach("alpha")
	if a.conn(ep(5)) || len(a.union) != 0 {
		t.Errorf("union left %v", a.union)
	}
}

// A panic in one identity's receive pipeline, which an admitted remote contact may cause, is that
// identity's: its owner gets it, the delivery is a temporary refusal, and the node (the caller,
// here this test's goroutine) goes on (security review F-6).
func TestInboundPanicIsTheIdentitys(t *testing.T) {
	a := newAdmission()
	gamma := &fakePeerIdentity{aid: "aid-gamma", set: []nodesvc.EndpointID{ep(9)}, panic: true}
	o := &recOwner{name: "gamma"}
	a.attach("gamma", gamma, ownerCtx(o))
	// The caller is the peer stack: its context has the node's owner, which must not be told.
	node := &recOwner{name: "node"}
	if _, err := a.inbound(ownerCtx(node), ep(9), "aid-gamma", []byte("x")); !errors.Is(err, nodesvc.ErrTemporary) {
		t.Fatalf("inbound after a panic: %v", err)
	}
	if len(o.recs) != 1 || o.recs[0].Goroutine != "identity.peer-receive" || len(node.recs) != 0 {
		t.Fatalf("identity owner %v, node owner %v", o.recs, node.recs)
	}
	// PeerAdmitted that panics: the identity's too, and an empty set.
	bad := &panickyAdmitted{aid: "aid-delta"}
	od := &recOwner{name: "delta"}
	a.attach("delta", bad, ownerCtx(od))
	if len(od.recs) != 1 || a.pair(ep(1), "aid-delta") {
		t.Fatalf("PeerAdmitted panic: %v", od.recs)
	}
}

type panickyAdmitted struct{ aid string }

func (p *panickyAdmitted) AID() string                        { return p.aid }
func (p *panickyAdmitted) PeerAdmitted() []nodesvc.EndpointID { panic("admitted set") }
func (p *panickyAdmitted) PeerReceive(context.Context, nodesvc.EndpointID, []byte) ([]byte, error) {
	return nil, nil
}

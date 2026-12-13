//go:build !no_p2p

package p2p

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/peerlink"
	"github.com/ANetResearch/ANet/module"
)

// Host is what the transport uses of module.TransportHost.
type Host interface {
	PeerStack() nodesvc.PeerStack
	PeerCred(aid string) (nodesvc.Locator, bool)
	PeerConfirmed(aid string, endpoint nodesvc.EndpointID) bool
	NoteBadDAck()
	NotePeerAddrRefused()
}

// usable is the stack's check that a locator offers an address this node may dial
// (peerlink.Stack.Usable); a stack without it is trusted to refuse in Deliver.
type usable interface {
	Usable(nodesvc.Locator) bool
}

// Transport is module.Transport over the node's peer stack.
type Transport struct {
	h Host

	mu      sync.Mutex
	refused map[string]refusedCred // AIDs whose PeerCred offers no dialable address
}

// refusedCred names the PeerCred counted peer-addr-refused, so it is counted once.
type refusedCred struct {
	id  nodesvc.EndpointID
	exp uint64
}

// maxRefused bounds Transport.refused; past it the map starts afresh (a count too many).
const maxRefused = 4096

// NewTransport returns the transport for one identity.
func NewTransport(h Host) *Transport { return &Transport{h: h, refused: map[string]refusedCred{}} }

func (t *Transport) Name() string { return name }

// Reachable is 4.4.1: the stack runs and has a locator; the identity holds a usable PeerCred from
// aid whose locator offers a dialable address; and aid confirmed a PeerCred of the node's current
// endpoint. Whether the direct path is in backoff is the outbox's (p2pPath). It asks nothing of the
// network.
func (t *Transport) Reachable(_ context.Context, aid string) bool {
	st := t.h.PeerStack()
	if st == nil {
		return false
	}
	local, ok := st.Local()
	if !ok {
		return false
	}
	loc, ok := t.h.PeerCred(aid)
	if !ok {
		return false
	}
	if u, ok := st.(usable); ok && !u.Usable(loc) {
		t.noteRefused(aid, loc)
		return false
	}
	return t.h.PeerConfirmed(aid, local.ID)
}

func (t *Transport) noteRefused(aid string, loc nodesvc.Locator) {
	t.mu.Lock()
	k := refusedCred{id: loc.ID, exp: loc.Exp}
	seen := t.refused[aid] == k
	if !seen {
		if len(t.refused) >= maxRefused {
			t.refused = map[string]refusedCred{}
		}
		t.refused[aid] = k
	}
	t.mu.Unlock()
	if !seen {
		t.h.NotePeerAddrRefused()
	}
}

// Send delivers env to aid over the peer link and maps the answer onto the outbox's cases (4.4.4):
// an ack's dack is returned as it came; nack, busy and unknown_to are module.ErrPeerRefused; an
// envelope too large for a relayed path is module.ErrPeerTooLarge (handed false); a malformed answer
// is counted dack-bad-frame. The transport never decides delivery: the outbox checks the dack.
func (t *Transport) Send(ctx context.Context, aid string, env []byte) ([]byte, bool, error) {
	st := t.h.PeerStack()
	if st == nil {
		return nil, false, errors.New("p2p: the peer endpoint is not running")
	}
	loc, ok := t.h.PeerCred(aid)
	if !ok {
		return nil, false, errors.New("p2p: no usable peer credential from the recipient")
	}
	dack, handed, err := st.Deliver(ctx, loc, aid, env)
	if len(dack) != 0 && len(dack) != module.DAckLen {
		t.h.NoteBadDAck()
		dack = nil
	}
	var ae *peerlink.AnswerError
	switch {
	case err == nil:
	case errors.As(err, &ae) && peerlink.Momentary(ae.Code):
		err = fmt.Errorf("%w: %v", module.ErrPeerRefused, err)
	case errors.Is(err, peerlink.ErrRelayTooLarge):
		err = fmt.Errorf("%w: %v", module.ErrPeerTooLarge, err)
	case errors.Is(err, peerlink.ErrBadAnswer):
		t.h.NoteBadDAck()
	case errors.Is(err, peerlink.ErrLocator):
		t.noteRefused(aid, loc)
	}
	return dack, handed, err
}

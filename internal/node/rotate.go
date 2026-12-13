package node

// rotate.go: anet node rotate-peer-key (3.5.5) and the locator watch (4.2.3).
//
// A rotation writes a new peer.key, restarts the endpoint with it, hands the old key to the token
// client for withdrawal at every relay hub that admitted it (4.3.2), and tells every hosted
// identity, which at once sends anet.peercred/1 with the new key 7 to each peer in gate state yes
// that holds an unexpired PeerCred from it (SR-18, N-14). The locator watch tells the identities
// when the endpoint's relay or direct addresses changed, so that holders of a PeerCred naming the
// old ones receive the new ones.

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"context"

	"github.com/ANetResearch/ANetCore/peerwire"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// locatorEvery is how often the node compares its locator with the last one it told the
// identities about.
var locatorEvery = 30 * time.Second

// Refusals of a rotation.
var (
	ErrPeerOff        = errors.New("peer-to-peer is off (node.json peer.enabled) or not running; there is no endpoint key to rotate")
	ErrNoPeerRestart  = errors.New("this build cannot restart the peer endpoint, so the key cannot be rotated while the node runs")
	errRotateKeyWrite = errors.New("the new peer.key could not be written")
)

// rotatePeerKey is anet node rotate-peer-key. It returns the new endpoint ID.
// writePeerKey writes peer.key durably (a test seam).
var writePeerKey = writePrivate

func (n *Node) rotatePeerKey() (nodesvc.EndpointID, error) {
	n.rotateMu.Lock()
	defer n.rotateMu.Unlock()
	var id nodesvc.EndpointID
	if !n.cfg.Peer.Enabled || n.peerStateNow() != "running" || n.peerNow() == nil {
		return id, ErrPeerOff
	}
	if n.opts.NewPeer == nil {
		return id, ErrNoPeerRestart
	}
	f, err := peerwire.NewPeerKeyFile(rand.Reader, uint64(time.Now().UnixMilli()))
	if err != nil {
		return id, err
	}
	b, err := f.Marshal()
	if err != nil {
		return id, err
	}
	key := f.PrivateKey()
	// The token client keeps the old key for withdrawal before peer.key changes, and switches to
	// the new key only once peer.key durably holds it (nodesvc.PeerTokenRotator).
	finish := func(bool) {}
	if r, ok := n.tokensNow().(nodesvc.PeerTokenRotator); ok {
		finish = r.PrepareRotate(key)
	}
	if err := writePeerKey(n.l.PeerKeyPath(), b); err != nil {
		finish(false)
		n.logf("node: rotate-peer-key: %v", oneLine(err))
		return id, fmt.Errorf("%w: %v", errRotateKeyWrite, err)
	}
	finish(true)
	old := n.peerNow()
	n.setPeerState("restarting")
	_ = old.Close()
	n.peerMu.Lock()
	n.peer, n.peerKey = n.opts.NewPeer(), key
	n.peerMu.Unlock()
	n.startPeer()
	if n.peerStateNow() != "running" {
		return id, errors.New("the peer endpoint did not start again with the new key; see the node log")
	}
	copy(id[:], key.Public().(ed25519.PublicKey))
	n.logf("node: the peer key was rotated; the endpoint restarted")
	n.notifyPeerCred(true)
	return id, nil
}

// notifyPeerCred tells every attached identity that its PeerCred changed.
func (n *Node) notifyPeerCred(rotated bool) {
	n.adm.each("identity.peer-cred-changed", func(p nodesvc.PeerIdentity) {
		if w, ok := p.(nodesvc.PeerCredWatcher); ok {
			w.PeerCredChanged(rotated)
		}
	})
}

// locatorKey is what of the locator a PeerCred carries: endpoint, relay and direct addresses.
type locatorKey struct {
	id     nodesvc.EndpointID
	relay  string
	direct string
}

func keyOf(l nodesvc.Locator) locatorKey {
	ds := make([]string, 0, len(l.Direct))
	for _, a := range l.Direct {
		ds = append(ds, a.String())
	}
	slices.Sort(ds)
	return locatorKey{id: l.ID, relay: l.Relay, direct: fmt.Sprint(ds)}
}

// watchLocator compares the locator every locatorEvery and tells the identities when its relay
// or direct addresses changed, and once for the first locator of the run (not for a new endpoint
// ID: a rotation tells them itself).
func (n *Node) watchLocator(ctx context.Context) {
	var last locatorKey
	have := false
	t := time.NewTicker(locatorEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		n.syncRelays()
		p := n.peerNow()
		if p == nil || n.peerStateNow() != "running" {
			continue
		}
		l, ok := p.Local()
		if !ok {
			continue
		}
		k := keyOf(l)
		switch {
		case !have:
			// The first locator of this run: a PeerCred issued in an earlier run may name other
			// addresses; each identity sends only to holders whose PeerCred differs.
			last, have = k, true
			n.notifyPeerCred(false)
		case k.id != last.id:
			last = k // a rotation, which notified the identities itself
		case k != last:
			last = k
			n.notifyPeerCred(false)
		}
	}
}

// Ironwood adapter for the bench peer core in common.go.

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/Arceliar/ironwood/encrypted"
	"github.com/Arceliar/ironwood/network"
	"github.com/Arceliar/ironwood/types"
)

const stackName = "ironwood"

// overlay is what the core needs from a stack: a packet connection addressed
// by keyAddr, the identity to present on a new link, a way to hand it an
// authenticated link, route resolution ahead of a QUIC handshake, and its
// MTU. attach owns the slot from linkIdentity; release returns a slot that
// never reached attach.
type overlay interface {
	packetConn() net.PacketConn
	linkIdentity() (ed25519.PrivateKey, any, error)
	attach(c *linkConn, remote keyAddr, uri string, slot any) error
	release(slot any)
	route(ctx context.Context, remote keyAddr)
	mtu() int
	close()
}

// ironwoodConn is the subset of the Ironwood packet connections in use; both
// *network.PacketConn and *encrypted.PacketConn implement it.
type ironwoodConn interface {
	types.PacketConn
}

type ironwoodOverlay struct {
	priv ed25519.PrivateKey
	pc   ironwoodConn
	net  *network.PacketConn // routing layer (Debug.GetPaths)
	pk   *keyPacketConn

	mu      sync.Mutex
	ready   map[keyAddr]time.Time // Ironwood holds a path: last notify or receipt
	pending map[keyAddr]*pendingPath
}

// pendingPath holds the datagrams written to a destination while its path
// is being looked up. Ironwood itself keeps only the latest packet per
// pending lookup, which would cut a QUIC server's first flight (several
// datagrams) down to its last datagram and cost a retransmission timeout.
type pendingPath struct {
	pkts   [][]byte
	notify chan struct{}
	done   chan struct{}
}

const (
	// readyTTL stays below Ironwood's pathTimeout (one minute after the
	// last packet received from the destination).
	readyTTL       = 50 * time.Second
	resolveTimeout = 3 * time.Second
	maxPending     = 256
)

// newOverlay creates the Ironwood node. By default it uses the unencrypted
// network.PacketConn: QUIC already encrypts end to end and binds its TLS
// certificate to the overlay key. opts.encrypted selects
// encrypted.PacketConn (NaCl box sessions) underneath QUIC instead.
func newOverlay(priv ed25519.PrivateKey, opts startOptions) (overlay, error) {
	o := &ironwoodOverlay{
		priv:    priv,
		ready:   make(map[keyAddr]time.Time),
		pending: make(map[keyAddr]*pendingPath),
	}
	notify := network.WithPathNotify(o.pathNotify)
	if opts.Encrypted {
		pc, err := encrypted.NewPacketConn(priv, notify)
		if err != nil {
			return nil, err
		}
		o.pc, o.net = pc, pc.PacketConn
	} else {
		pc, err := network.NewPacketConn(priv, notify)
		if err != nil {
			return nil, err
		}
		o.pc, o.net = pc, pc
	}
	o.pk = &keyPacketConn{o: o}
	return o, nil
}

// pathNotify runs inside the Ironwood router actor when a lookup response
// installs or refreshes a path; it must not block.
func (o *ironwoodOverlay) pathNotify(key ed25519.PublicKey) {
	var k keyAddr
	copy(k[:], key)
	o.mu.Lock()
	o.ready[k] = time.Now()
	if pp := o.pending[k]; pp != nil {
		select {
		case pp.notify <- struct{}{}:
		default:
		}
	}
	o.mu.Unlock()
}

func (o *ironwoodOverlay) readyLocked(k keyAddr) bool {
	t, ok := o.ready[k]
	if ok && time.Since(t) >= readyTTL {
		delete(o.ready, k)
		return false
	}
	return ok
}

// received mirrors Ironwood's path timer, which restarts whenever a packet
// arrives from the destination.
func (o *ironwoodOverlay) received(k keyAddr) {
	o.mu.Lock()
	if o.readyLocked(k) {
		o.ready[k] = time.Now()
	}
	o.mu.Unlock()
}

func (o *ironwoodOverlay) hasPath(k keyAddr) bool {
	for _, p := range o.net.Debug.GetPaths() {
		if bytes.Equal(p.Key, k[:]) {
			return true
		}
	}
	return false
}

// pendingLocked returns the pending lookup for k, starting one if needed.
func (o *ironwoodOverlay) pendingLocked(k keyAddr) *pendingPath {
	pp := o.pending[k]
	if pp == nil {
		pp = &pendingPath{notify: make(chan struct{}, 1), done: make(chan struct{})}
		o.pending[k] = pp
		go o.resolve(k, pp)
	}
	return pp
}

// resolve looks the destination up (Ironwood throttles lookups to one per
// second per destination), then releases the queued datagrams in order.
func (o *ironwoodOverlay) resolve(k keyAddr, pp *pendingPath) {
	deadline := time.NewTimer(resolveTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	found, expired := false, false
	for !found && !expired {
		o.pc.SendLookup(ed25519.PublicKey(k[:]))
		select {
		case <-pp.notify:
			found = true
		case <-tick.C:
			found = o.hasPath(k)
		case <-deadline.C:
			expired = true
		}
	}
	o.mu.Lock()
	if found {
		o.ready[k] = time.Now()
	}
	delete(o.pending, k)
	dest := types.Addr(append([]byte(nil), k[:]...))
	for _, p := range pp.pkts {
		o.pc.WriteTo(p, dest)
	}
	pp.pkts = nil
	o.mu.Unlock()
	close(pp.done)
}

func (o *ironwoodOverlay) send(p []byte, k keyAddr) (int, error) {
	o.mu.Lock()
	if o.readyLocked(k) {
		o.mu.Unlock()
		return o.pc.WriteTo(p, types.Addr(k[:]))
	}
	pp := o.pendingLocked(k)
	if len(pp.pkts) < maxPending {
		pp.pkts = append(pp.pkts, append([]byte(nil), p...))
	}
	o.mu.Unlock()
	return len(p), nil
}

// route resolves the destination's tree coordinates before the QUIC
// handshake starts, so that the dial time does not depend on QUIC's
// handshake retransmission timer. The dial time still includes the lookup.
func (o *ironwoodOverlay) route(ctx context.Context, k keyAddr) {
	o.mu.Lock()
	if o.readyLocked(k) {
		o.mu.Unlock()
		return
	}
	pp := o.pendingLocked(k)
	o.mu.Unlock()
	select {
	case <-pp.done:
	case <-ctx.Done():
	}
}

func (o *ironwoodOverlay) packetConn() net.PacketConn { return o.pk }

func (o *ironwoodOverlay) mtu() int {
	m := o.pc.MTU()
	if m > 1<<30 {
		m = 1 << 30
	}
	return int(m)
}

// Every Ironwood link uses the node key.
func (o *ironwoodOverlay) linkIdentity() (ed25519.PrivateKey, any, error) { return o.priv, nil, nil }
func (o *ironwoodOverlay) release(any)                                    {}

// attach hands the link to Ironwood. HandleConn blocks for the life of the
// link and closes the connection when it returns.
func (o *ironwoodOverlay) attach(c *linkConn, remote keyAddr, uri string, _ any) error {
	key := ed25519.PublicKey(append([]byte(nil), remote[:]...))
	go func() {
		err := o.pc.HandleConn(key, c, 0)
		if err != nil && !errors.Is(err, net.ErrClosed) {
			logf(levelDebug, "ironwood link %s ended: %v", uri, err)
		}
	}()
	return nil
}

func (o *ironwoodOverlay) close() { o.pc.Close() }

// keyPacketConn presents the Ironwood packet connection to quic-go with
// comparable keyAddr addresses instead of types.Addr byte slices.
type keyPacketConn struct {
	o *ironwoodOverlay
}

func (k *keyPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, from, err := k.o.pc.ReadFrom(p)
	if err != nil {
		if errors.Is(err, types.ErrTimeout) {
			return 0, nil, timeoutError{}
		}
		if errors.Is(err, types.ErrClosed) {
			return 0, nil, net.ErrClosed
		}
		return 0, nil, err
	}
	var a keyAddr
	if ta, ok := from.(types.Addr); ok && len(ta) == len(a) {
		copy(a[:], ta)
	}
	k.o.received(a)
	return n, a, nil
}

func (k *keyPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	a, ok := addr.(keyAddr)
	if !ok {
		return 0, errors.New("ironwood: address is not a key")
	}
	n, err := k.o.send(p, a)
	if errors.Is(err, types.ErrClosed) {
		return n, net.ErrClosed
	}
	return n, err
}

func (k *keyPacketConn) Close() error { return k.o.pc.Close() }

func (k *keyPacketConn) LocalAddr() net.Addr {
	var a keyAddr
	copy(a[:], k.o.pc.PrivateKey().Public().(ed25519.PublicKey))
	return a
}

func (k *keyPacketConn) SetDeadline(t time.Time) error      { return k.o.pc.SetDeadline(t) }
func (k *keyPacketConn) SetReadDeadline(t time.Time) error  { return k.o.pc.SetReadDeadline(t) }
func (k *keyPacketConn) SetWriteDeadline(t time.Time) error { return k.o.pc.SetWriteDeadline(t) }

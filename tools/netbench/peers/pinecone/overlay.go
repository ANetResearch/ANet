// Pinecone adapter for the bench peer core in common.go.

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"github.com/matrix-org/pinecone/router"
	"github.com/matrix-org/pinecone/types"
)

const stackName = "pinecone"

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

// A Pinecone router has 254 switch ports, port 0 being the router itself
// (router/consts.go portCount), so one router takes at most 253 peerings.
// Beyond that the adapter attaches links to helper routers in the same
// process ("shards"). Each router keeps its last port free for the next
// shard, and shards form a chain behind the main router over in-memory
// pipes. Shards have their own keys, derived from the node key, and a link
// attached to a shard presents the shard's key in the link handshake, since
// Pinecone checks that a peer's announcements are signed by the key it
// peered with. QUIC connections always terminate at the main router.
const maxPortsPerRouter = 253

type shard struct {
	priv ed25519.PrivateKey
	r    *router.Router
	used int // ports in use or reserved, including pipes to neighbouring shards
}

type pineconeOverlay struct {
	priv   ed25519.PrivateKey
	main   *shard
	logger types.Logger
	pk     *routerPacketConn

	mu     sync.Mutex
	shards []*shard // shards[0] is main
	pipes  []net.Conn
}

func newOverlay(priv ed25519.PrivateKey, _ startOptions) (overlay, error) {
	var logger types.Logger = log.New(io.Discard, "", 0)
	if logLevel <= levelDebug {
		logger = log.New(os.Stderr, "peer-pinecone: router: ", log.Ltime|log.Lmicroseconds)
	}
	r := router.NewRouter(logger, priv)
	o := &pineconeOverlay{priv: priv, logger: logger, main: &shard{priv: priv, r: r}}
	o.shards = []*shard{o.main}
	o.pk = newRouterPacketConn(r)
	return o, nil
}

func (o *pineconeOverlay) packetConn() net.PacketConn { return o.pk }

// Pinecone frames carry up to types.MaxPayloadSize (65535) bytes, less the
// adapter's destination tag.
func (o *pineconeOverlay) mtu() int { return types.MaxPayloadSize - destTagLen }

// route makes sure SNEK delivers to the destination before the QUIC
// handshake starts. SNEK has no lookup: it forwards towards the closest key
// it knows, and while the snake is still converging (bootstrap every 5 s) a
// frame can end at the wrong node. Unless a datagram arrived from the
// destination within heardTTL, route sends a small probe every 50 ms until
// the destination answers, so that a cold dial is bounded by convergence
// rather than by QUIC's exponential handshake retransmission timer. A dial to
// a key not heard from recently therefore includes one probe round trip.
func (o *pineconeOverlay) route(ctx context.Context, k keyAddr) {
	o.pk.probe(ctx, k)
	if ctx.Err() != nil && logLevel <= levelDebug {
		o.mu.Lock()
		shards := append([]*shard(nil), o.shards...)
		o.mu.Unlock()
		for i, s := range shards {
			for _, pi := range s.r.Peers() {
				if pi.PublicKey == k.String() {
					logf(levelDebug, "pinecone: probe to %s timed out; it is a direct peer of router %d on port %d", k, i, pi.Port)
				}
			}
		}
	}
}

// pickLocked returns a router with a free port, adding a shard if needed.
func (o *pineconeOverlay) pickLocked() (*shard, error) {
	for _, s := range o.shards {
		if s.used < maxPortsPerRouter-1 {
			return s, nil
		}
	}
	last := o.shards[len(o.shards)-1]
	idx := len(o.shards)
	h := sha256.Sum256(append(append([]byte("netbench-pinecone-shard"), o.priv.Seed()...), byte(idx), byte(idx>>8)))
	spriv := ed25519.NewKeyFromSeed(h[:])
	sr := router.NewRouter(o.logger, spriv)
	s := &shard{priv: spriv, r: sr}
	a, b := net.Pipe()
	if _, err := last.r.Connect(a, router.ConnectionPublicKey(sr.PublicKey()), router.ConnectionPeerType(router.PeerTypePipe), router.ConnectionURI("pipe")); err != nil {
		sr.Close()
		return nil, err
	}
	if _, err := sr.Connect(b, router.ConnectionPublicKey(last.r.PublicKey()), router.ConnectionPeerType(router.PeerTypePipe), router.ConnectionURI("pipe")); err != nil {
		a.Close()
		sr.Close()
		return nil, err
	}
	last.used++
	s.used++
	o.shards = append(o.shards, s)
	o.pipes = append(o.pipes, a, b)
	logf(levelInfo, "pinecone: router %d is full; added shard %d (%s)", idx-1, idx, sr.PublicKey())
	return s, nil
}

// linkIdentity reserves a port on a router with room and returns that
// router's key for the link handshake.
func (o *pineconeOverlay) linkIdentity() (ed25519.PrivateKey, any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s, err := o.pickLocked()
	if err != nil {
		return nil, nil, err
	}
	s.used++
	return s.priv, s, nil
}

func (o *pineconeOverlay) release(slot any) {
	if s, ok := slot.(*shard); ok {
		o.mu.Lock()
		s.used--
		o.mu.Unlock()
	}
}

// attach peers the link with the router reserved by linkIdentity. The link
// handshake in common.go has already authenticated the key, so Pinecone's
// own handshake is skipped by passing ConnectionPublicKey.
func (o *pineconeOverlay) attach(c *linkConn, remote keyAddr, uri string, slot any) error {
	s := slot.(*shard)
	_, err := s.r.Connect(c,
		router.ConnectionPublicKey(types.PublicKey(remote)),
		router.ConnectionPeerType(router.PeerTypeRemote),
		router.ConnectionURI(uri),
	)
	if err != nil {
		o.release(s)
		return err
	}
	go func() {
		<-c.closed
		o.release(s)
	}()
	return nil
}

func (o *pineconeOverlay) close() {
	o.pk.Close()
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, s := range o.shards[1:] {
		s.r.Close()
	}
	for _, p := range o.pipes {
		p.Close()
	}
}

// destTagLen bytes of the destination key prefix every datagram. SNEK
// routing delivers a frame to the node whose key is closest to the
// destination when the destination itself is not (yet) known in the snake,
// and Router.ReadFrom hands such frames up like any other. The tag lets the
// receiver drop datagrams that were meant for another key, so that a QUIC
// handshake waits for the snake to converge instead of reaching the wrong
// node. Ironwood drops misdelivered traffic itself and needs no tag.
//
// Probe datagrams carry the inverted tag, then a type byte (probePing or
// probePong) and an 8-byte nonce.
const (
	destTagLen = 8
	probePing  = 1
	probePong  = 2
	probeLen   = destTagLen + 1 + 8
	heardTTL   = 10 * time.Second
)

// routerPacketConn presents the Pinecone router to quic-go with keyAddr
// addresses. Router.ReadFrom returns (0, nil, nil) on a read deadline or
// after Close; this wrapper turns those into errors.
type routerPacketConn struct {
	r      *router.Router
	once   sync.Once
	closed chan struct{}

	rmu  sync.Mutex
	rbuf []byte // receive scratch: tag plus a full QUIC packet

	hmu     sync.Mutex
	heard   map[keyAddr]time.Time
	waiters map[keyAddr][]chan struct{}
}

func newRouterPacketConn(r *router.Router) *routerPacketConn {
	return &routerPacketConn{
		r:       r,
		closed:  make(chan struct{}),
		heard:   make(map[keyAddr]time.Time),
		waiters: make(map[keyAddr][]chan struct{}),
	}
}

var tagBufs = sync.Pool{New: func() any { b := make([]byte, 0, 2048); return &b }}

func invertedTag(k []byte) [destTagLen]byte {
	var t [destTagLen]byte
	for i := range t {
		t[i] = ^k[i]
	}
	return t
}

func (p *routerPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	self := p.r.PublicKey()
	inv := invertedTag(self[:])
	p.rmu.Lock()
	defer p.rmu.Unlock()
	if p.rbuf == nil {
		p.rbuf = make([]byte, types.MaxPayloadSize)
	}
	for {
		// Router.ReadFrom reports the full payload length even when it
		// copied less, hence the scratch buffer of the maximum size.
		n, from, err := p.r.ReadFrom(p.rbuf)
		if err != nil {
			return 0, nil, err
		}
		if from == nil {
			select {
			case <-p.closed:
				return 0, nil, net.ErrClosed
			default:
				return 0, nil, timeoutError{}
			}
		}
		pk, ok := from.(types.PublicKey)
		if !ok || n < destTagLen || n > len(p.rbuf) {
			continue
		}
		src := keyAddr(pk)
		switch {
		case bytes.Equal(p.rbuf[:destTagLen], self[:destTagLen]):
			p.noteHeard(src)
			return copy(b, p.rbuf[destTagLen:n]), src, nil
		case n == probeLen && bytes.Equal(p.rbuf[:destTagLen], inv[:]):
			p.handleProbe(src, p.rbuf[destTagLen], p.rbuf[destTagLen+1:n])
		}
		// Anything else was meant for another key: misdelivered by SNEK.
	}
}

func (p *routerPacketConn) noteHeard(k keyAddr) {
	now := time.Now()
	p.hmu.Lock()
	if now.Sub(p.heard[k]) > time.Second {
		p.heard[k] = now
	}
	ws := p.waiters[k]
	delete(p.waiters, k)
	p.hmu.Unlock()
	for _, w := range ws {
		close(w)
	}
}

func (p *routerPacketConn) handleProbe(src keyAddr, typ byte, nonce []byte) {
	logf(levelDebug, "pinecone: probe type %d from %s", typ, src)
	switch typ {
	case probePing:
		p.sendProbe(src, probePong, nonce)
	case probePong:
		p.noteHeard(src)
	}
}

func (p *routerPacketConn) sendProbe(k keyAddr, typ byte, nonce []byte) {
	inv := invertedTag(k[:])
	msg := make([]byte, 0, probeLen)
	msg = append(msg, inv[:]...)
	msg = append(msg, typ)
	msg = append(msg, nonce...)
	p.r.WriteTo(msg, types.PublicKey(k))
}

func (p *routerPacketConn) probe(ctx context.Context, k keyAddr) {
	ch := make(chan struct{})
	p.hmu.Lock()
	if time.Since(p.heard[k]) < heardTTL {
		p.hmu.Unlock()
		return
	}
	p.waiters[k] = append(p.waiters[k], ch)
	p.hmu.Unlock()
	var nonce [8]byte
	rand.Read(nonce[:])
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		p.sendProbe(k, probePing, nonce[:])
		select {
		case <-ch:
			return
		case <-ctx.Done():
			p.hmu.Lock()
			ws := p.waiters[k]
			for i, w := range ws {
				if w == ch {
					p.waiters[k] = append(ws[:i], ws[i+1:]...)
					break
				}
			}
			if len(p.waiters[k]) == 0 {
				delete(p.waiters, k)
			}
			p.hmu.Unlock()
			return
		case <-p.closed:
			return
		case <-tick.C:
		}
	}
}

func (p *routerPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	select {
	case <-p.closed:
		return 0, net.ErrClosed
	default:
	}
	a, ok := addr.(keyAddr)
	if !ok {
		return 0, errors.New("pinecone: address is not a key")
	}
	bp := tagBufs.Get().(*[]byte)
	buf := append(append((*bp)[:0], a[:destTagLen]...), b...)
	_, err := p.r.WriteTo(buf, types.PublicKey(a))
	*bp = buf
	tagBufs.Put(bp)
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

func (p *routerPacketConn) Close() error {
	p.once.Do(func() {
		close(p.closed)
		p.r.Close()
	})
	return nil
}

func (p *routerPacketConn) LocalAddr() net.Addr { return keyAddr(p.r.PublicKey()) }

func (p *routerPacketConn) SetDeadline(t time.Time) error     { return p.r.SetReadDeadline(t) }
func (p *routerPacketConn) SetReadDeadline(t time.Time) error { return p.r.SetReadDeadline(t) }
func (p *routerPacketConn) SetWriteDeadline(time.Time) error  { return nil }

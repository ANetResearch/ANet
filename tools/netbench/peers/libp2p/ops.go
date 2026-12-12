package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/libp2p/go-yamux/v5"
	quicgo "github.com/quic-go/quic-go"
)

const (
	defaultDialTimeout = 15 * time.Second
	streamOpenTimeout  = 10 * time.Second
	ioStallTimeout     = 60 * time.Second // no progress for this long fails rtt, send and hold
	maxFrame           = 16 << 20
)

var errTimeout = errors.New("timeout")

func (n *node) lookup(id string) (*handle, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	hd, ok := n.handles[id]
	if !ok {
		return nil, fmt.Errorf("unknown conn %q", id)
	}
	if hd.closed {
		return nil, fmt.Errorf("conn %q is closed", id)
	}
	return hd, nil
}

// openStream opens a bench stream to the handle's peer over an existing
// connection, relayed ones included; it never dials.
func (n *node) openStream(ctx context.Context, hd *handle) (network.Stream, error) {
	ctx = network.WithNoDial(ctx, "bench conn")
	ctx = network.WithAllowLimitedConn(ctx, "bench")
	return n.h.NewStream(ctx, hd.peer, protoID)
}

// echoOnce opens an E stream and completes one empty exchange, which
// proves the connection carries a stream end to end.
func (n *node) echoOnce(ctx context.Context, hd *handle) error {
	s, err := n.openStream(ctx, hd)
	if err != nil {
		return err
	}
	defer s.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = s.SetDeadline(dl)
	}
	if _, err := s.Write([]byte{svcEcho, 0, 0, 0, 0}); err != nil {
		_ = s.Reset()
		return err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(s, hdr[:]); err != nil {
		_ = s.Reset()
		return err
	}
	if binary.BigEndian.Uint32(hdr[:]) != 0 {
		_ = s.Reset()
		return errors.New("echo returned a non-empty frame")
	}
	return nil
}

func (n *node) newHandle(p peer.ID, dialed time.Time) *handle {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.nextID++
	hd := &handle{id: "c" + strconv.Itoa(n.nextID), peer: p, dialed: dialed}
	n.handles[hd.id] = hd
	return hd
}

func (n *node) dropHandle(hd *handle) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.handles, hd.id)
}

// closePeer closes every connection to p and every handle on it.
func (n *node) closePeer(p peer.ID) {
	n.mu.Lock()
	for _, hd := range n.handles {
		if hd.peer == p && !hd.closed {
			hd.closed = true
			for _, s := range hd.held {
				_ = s.Reset()
			}
			hd.held = nil
		}
	}
	n.mu.Unlock()
	_ = n.h.Network().ClosePeer(p)
}

func (n *node) dial(req *request) (result, error) {
	t0 := time.Now()
	ai, err := parsePeerAddr(req.Addr)
	if err != nil {
		return nil, err
	}
	if ai.ID == n.h.ID() {
		return nil, errors.New("addr is this endpoint")
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, defaultDialTimeout)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, timeout)
	defer cancel()
	ctx = network.WithAllowLimitedConn(ctx, "bench")

	if req.Fresh == nil || *req.Fresh {
		n.closePeer(ai.ID)
		if sw, ok := n.h.Network().(*swarm.Swarm); ok {
			sw.Backoff().Clear(ai.ID)
		}
		// Only what addr carries: addresses identify learned on an earlier
		// connection must not turn a relay-only credential into a direct dial.
		n.h.Peerstore().ClearAddrs(ai.ID)
	}
	if err := n.h.Connect(ctx, ai); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, errTimeout
		}
		return nil, err
	}
	connected := time.Since(t0)
	hd := n.newHandle(ai.ID, t0)
	if err := n.echoOnce(ctx, hd); err != nil {
		n.dropHandle(hd)
		if ctx.Err() == context.DeadlineExceeded {
			return nil, errTimeout
		}
		return nil, fmt.Errorf("first stream: %w", err)
	}
	elapsed := time.Since(t0)
	path, c := n.pathTo(ai.ID)
	n.mu.Lock()
	hd.path = path
	n.mu.Unlock()
	res := result{"conn": hd.id, "ms": ms(elapsed), "path": path, "connect_ms": ms(connected)}
	if c != nil {
		n.log.Debug("dialled", "conn", hd.id, "peer", ai.ID, "path", path, "via", c.RemoteMultiaddr(), "ms", ms(elapsed))
	}
	return res, nil
}

func (n *node) path(req *request) (result, error) {
	hd, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	path, c := n.pathTo(hd.peer)
	return result{"path": path, "rtt_ms": connRTT(c)}, nil
}

// connRTT is the stack's own smoothed RTT estimate for c: quic-go's for a
// QUIC connection, yamux's keep-alive ping for TCP and relayed
// connections; nil when there is none yet.
func connRTT(c network.Conn) any {
	if c == nil {
		return nil
	}
	var qc *quicgo.Conn
	if c.As(&qc) && qc != nil {
		if rtt := qc.ConnectionStats().SmoothedRTT; rtt > 0 {
			return ms(rtt)
		}
		return nil
	}
	var ys *yamux.Session
	if c.As(&ys) && ys != nil {
		if rtt := ys.RTT(); rtt > 0 {
			return ms(rtt)
		}
	}
	return nil
}

func (n *node) waitDirect(req *request) (result, error) {
	t0 := time.Now()
	hd, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	timeout, err := durationArg("timeout_ms", req.TimeoutMS, defaultDialTimeout)
	if err != nil {
		return nil, err
	}
	if path, _ := n.pathTo(hd.peer); path == "direct" {
		return result{"ms": ms(time.Since(hd.dialed))}, nil
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		ch := n.changed()
		if path, _ := n.pathTo(hd.peer); path == "direct" {
			return result{"ms": ms(time.Since(t0))}, nil
		}
		select {
		case <-ch:
		case <-poll.C:
		case <-deadline.C:
			return nil, errTimeout
		case <-n.ctx.Done():
			return nil, errors.New("stopped")
		}
	}
}

func (n *node) rtt(req *request) (result, error) {
	hd, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	size, err := intArg("size", req.Size, 64, 0, maxFrame)
	if err != nil {
		return nil, err
	}
	count, err := intArg("count", req.Count, 100, 1, 1_000_000)
	if err != nil {
		return nil, err
	}
	interval, err := durationArg("interval_ms", req.IntervalMS, 0)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, streamOpenTimeout)
	s, err := n.openStream(ctx, hd)
	cancel()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	fail := func(err error) (result, error) {
		_ = s.Reset()
		return nil, err
	}
	// One empty exchange first, so that the protocol negotiation that
	// libp2p piggybacks on the first write is not in the first sample.
	_ = s.SetDeadline(time.Now().Add(ioStallTimeout))
	if _, err := s.Write([]byte{svcEcho, 0, 0, 0, 0}); err != nil {
		return fail(err)
	}
	var hdr [4]byte
	if _, err := io.ReadFull(s, hdr[:]); err != nil {
		return fail(err)
	}
	frame := make([]byte, 4+size)
	binary.BigEndian.PutUint32(frame, uint32(size))
	_, _ = rand.Read(frame[4:])
	back := make([]byte, 4+size)
	samples := make([]float64, 0, count)
	for i := int64(0); i < count; i++ {
		if i > 0 && interval > 0 {
			select {
			case <-time.After(interval):
			case <-n.ctx.Done():
				return fail(errors.New("stopped"))
			}
		}
		_ = s.SetDeadline(time.Now().Add(ioStallTimeout))
		t := time.Now()
		if _, err := s.Write(frame); err != nil {
			return fail(err)
		}
		if _, err := io.ReadFull(s, back); err != nil {
			return fail(err)
		}
		samples = append(samples, ms(time.Since(t)))
		if !bytes.Equal(back, frame) {
			return fail(errors.New("echo returned different bytes"))
		}
	}
	return result{"samples_ms": samples}, nil
}

func (n *node) send(req *request) (result, error) {
	hd, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	total, err := intArg("bytes", req.Bytes, 0, 0, 1<<50)
	if err != nil {
		return nil, err
	}
	chunk, err := intArg("chunk", req.Chunk, 65536, 1, 16<<20)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, streamOpenTimeout)
	s, err := n.openStream(ctx, hd)
	cancel()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	fail := func(err error) (result, error) {
		_ = s.Reset()
		return nil, err
	}
	buf := make([]byte, chunk)
	_, _ = rand.Read(buf)
	var hdr [9]byte
	hdr[0] = svcSink
	binary.BigEndian.PutUint64(hdr[1:], uint64(total))

	t := time.Now()
	_ = s.SetWriteDeadline(t.Add(ioStallTimeout))
	if _, err := s.Write(hdr[:]); err != nil {
		return fail(err)
	}
	for sent := int64(0); sent < total; {
		w := min(chunk, total-sent)
		_ = s.SetWriteDeadline(time.Now().Add(ioStallTimeout))
		k, err := s.Write(buf[:w])
		sent += int64(k)
		if err != nil {
			return fail(fmt.Errorf("after %d bytes: %w", sent, err))
		}
	}
	if err := s.CloseWrite(); err != nil {
		return fail(err)
	}
	_ = s.SetReadDeadline(time.Now().Add(ioStallTimeout))
	var cnt [8]byte
	if _, err := io.ReadFull(s, cnt[:]); err != nil {
		return fail(fmt.Errorf("reading the receiver's count: %w", err))
	}
	elapsed := time.Since(t)
	return result{"ms": ms(elapsed), "bytes": binary.BigEndian.Uint64(cnt[:])}, nil
}

func (n *node) hold(req *request) (result, error) {
	hd, err := n.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	want, err := intArg("streams", req.Streams, 0, 0, 1_000_000)
	if err != nil {
		return nil, err
	}
	opened := int64(0)
	var stopErr error
	for opened < want {
		ctx, cancel := context.WithTimeout(n.ctx, streamOpenTimeout)
		s, err := n.openStream(ctx, hd)
		cancel()
		if err != nil {
			stopErr = err
			break
		}
		_ = s.SetWriteDeadline(time.Now().Add(streamOpenTimeout))
		if _, err := s.Write([]byte{svcHold}); err != nil {
			_ = s.Reset()
			stopErr = err
			break
		}
		_ = s.SetWriteDeadline(time.Time{})
		n.mu.Lock()
		if hd.closed {
			n.mu.Unlock()
			_ = s.Reset()
			return nil, fmt.Errorf("conn %q closed while opening streams", hd.id)
		}
		hd.held = append(hd.held, s)
		n.mu.Unlock()
		opened++
	}
	res := result{"open": opened}
	if stopErr != nil {
		n.log.Warn("hold stopped early", "conn", hd.id, "open", opened, "want", want, "err", stopErr)
		res["note"] = "stopped after " + strconv.FormatInt(opened, 10) + " streams: " + stopErr.Error()
		return res, nil
	}
	// A last round trip after the opens: on yamux it follows them on the
	// same byte stream, so the remote has accepted them all when it returns.
	ctx, cancel := context.WithTimeout(n.ctx, streamOpenTimeout)
	defer cancel()
	if err := n.echoOnce(ctx, hd); err != nil {
		return nil, fmt.Errorf("after opening %d streams: %w", opened, err)
	}
	return res, nil
}

func (n *node) closeConn(req *request) (result, error) {
	n.mu.Lock()
	hd, ok := n.handles[req.Conn]
	closed := ok && hd.closed
	n.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown conn %q", req.Conn)
	}
	// Closing a closed handle again must not close a newer connection that
	// a later dial made to the same peer.
	if !closed {
		n.closePeer(hd.peer)
	}
	return result{}, nil
}

// stats answers for a started or not yet started endpoint.
func stats(n *node) result {
	res := result{"rss_kb": rssKB(), "conns": 0, "streams": 0, "wire": nil}
	if n == nil {
		return res
	}
	conns := n.h.Network().Conns()
	streams := 0
	for _, c := range conns {
		streams += len(c.GetStreams())
	}
	res["conns"] = len(conns)
	res["streams"] = streams
	res["wire"] = map[string]int64{"tx": wireTx.Load(), "rx": wireRx.Load()}
	return res
}

// rssKB reads VmRSS from /proc/self/status (Linux); nil elsewhere.
func rssKB() any {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(v)
			if len(f) >= 1 {
				if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					return kb
				}
			}
		}
	}
	return nil
}

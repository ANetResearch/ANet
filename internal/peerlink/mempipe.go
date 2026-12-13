package peerlink

// mempipe.go: an in-memory bidirectional stream with QUIC stream semantics (half close, STOP_SENDING,
// RESET_STREAM, deadlines), for the fake stack and the tests of the protocol.

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// errStreamReset is a read on a direction the peer reset, or a write the peer stopped.
var errStreamReset = errors.New("peerlink: stream reset")

// halfPipe is one direction of a memStream.
type halfPipe struct {
	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte
	fin      bool // the writer sent FIN
	reset    bool // the writer reset the direction
	stopped  bool // the reader sent STOP_SENDING
	rdl, wdl time.Time
	timer    *time.Timer
}

func newHalfPipe() *halfPipe {
	h := &halfPipe{}
	h.cond = sync.NewCond(&h.mu)
	return h
}

// maxPipeBuf bounds the bytes a writer may have in flight, like a flow-control window.
const maxPipeBuf = 1 << 20

func (h *halfPipe) arm(t time.Time) {
	if t.IsZero() {
		return
	}
	d := time.Until(t)
	if d < 0 {
		d = 0
	}
	if h.timer != nil {
		h.timer.Stop()
	}
	h.timer = time.AfterFunc(d, func() {
		h.mu.Lock()
		h.cond.Broadcast()
		h.mu.Unlock()
	})
}

func (h *halfPipe) read(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		switch {
		case h.reset:
			return 0, errStreamReset
		case len(h.buf) > 0:
			n := copy(p, h.buf)
			h.buf = h.buf[n:]
			h.cond.Broadcast()
			return n, nil
		case h.fin:
			return 0, io.EOF
		case h.stopped:
			return 0, errStreamReset
		case !h.rdl.IsZero() && !time.Now().Before(h.rdl):
			return 0, os.ErrDeadlineExceeded
		}
		h.cond.Wait()
	}
}

func (h *halfPipe) write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for len(p) > 0 {
		switch {
		case h.stopped || h.reset:
			return n, errStreamReset
		case h.fin:
			return n, errors.New("peerlink: write after close")
		case !h.wdl.IsZero() && !time.Now().Before(h.wdl):
			return n, os.ErrDeadlineExceeded
		case len(h.buf) < maxPipeBuf:
			k := min(len(p), maxPipeBuf-len(h.buf))
			h.buf = append(h.buf, p[:k]...)
			p = p[k:]
			n += k
			h.cond.Broadcast()
			continue
		}
		h.cond.Wait()
	}
	return n, nil
}

func (h *halfPipe) set(f func(h *halfPipe)) {
	h.mu.Lock()
	f(h)
	h.cond.Broadcast()
	h.mu.Unlock()
}

// memStream is one end of an in-memory stream.
type memStream struct {
	in, out *halfPipe
}

// newMemStreamPair returns the two ends of a stream.
func newMemStreamPair() (a, b *memStream) {
	x, y := newHalfPipe(), newHalfPipe()
	return &memStream{in: x, out: y}, &memStream{in: y, out: x}
}

func (s *memStream) Read(p []byte) (int, error)  { return s.in.read(p) }
func (s *memStream) Write(p []byte) (int, error) { return s.out.write(p) }
func (s *memStream) CloseWrite() error {
	s.out.set(func(h *halfPipe) { h.fin = true })
	return nil
}
func (s *memStream) CancelRead(uint64) {
	s.in.set(func(h *halfPipe) { h.stopped = true; h.buf = nil })
}
func (s *memStream) CancelWrite(uint64) {
	s.out.set(func(h *halfPipe) { h.reset = true; h.buf = nil })
}
func (s *memStream) SetReadDeadline(t time.Time) error {
	s.in.set(func(h *halfPipe) { h.rdl = t; h.arm(t) })
	return nil
}
func (s *memStream) SetWriteDeadline(t time.Time) error {
	s.out.set(func(h *halfPipe) { h.wdl = t; h.arm(t) })
	return nil
}

var _ stream = (*memStream)(nil)

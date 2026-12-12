package main

// The three stream services of PROTOCOL.md ("Streams between peers") and
// the opening side of each exchange. Every stream is a QUIC bidirectional
// stream whose first byte selects the service: E echo, S sink, H hold.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/tmc/go-iroh/iroh"
)

const (
	svcEcho = 'E'
	svcSink = 'S'
	svcHold = 'H'

	maxFrame          = 64 << 20         // largest echo frame accepted
	streamOpenTimeout = 10 * time.Second // opening a stream
	ioStallTimeout    = 60 * time.Second // no progress for this long fails an exchange
	drainTimeout      = 5 * time.Second  // waiting for the remote's end of stream
)

// gauge counts open streams or connections.
type gauge struct{ n atomic.Int64 }

func (g *gauge) inc()         { g.n.Add(1) }
func (g *gauge) dec()         { g.n.Add(-1) }
func (g *gauge) value() int64 { return max(g.n.Load(), 0) }

// serveConn serves every bidirectional stream the remote opens on c until
// the connection closes.
func serveConn(c *iroh.Conn, streams *gauge, log *slog.Logger) {
	ctx := c.Context()
	for {
		s, err := c.AcceptStream(ctx)
		if err != nil {
			log.Debug("connection ended", "remote", c.RemoteID().Short(), "err", err)
			return
		}
		streams.inc()
		go func() {
			defer streams.dec()
			if err := serveStream(s); err != nil {
				log.Debug("stream service ended", "err", err)
			}
		}()
	}
}

func serveStream(s *iroh.Stream) error {
	var sel [1]byte
	if _, err := io.ReadFull(s, sel[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return s.Close()
		}
		s.CancelWrite(1)
		return err
	}
	switch sel[0] {
	case svcEcho:
		return serveEcho(s)
	case svcSink:
		return serveSink(s)
	case svcHold:
		_, err := io.Copy(io.Discard, s)
		_ = s.Close()
		return err
	default:
		s.CancelRead(1)
		s.CancelWrite(1)
		return fmt.Errorf("unknown service byte 0x%02x", sel[0])
	}
}

// serveEcho returns each length-prefixed frame unchanged until the opener
// ends the stream.
func serveEcho(s *iroh.Stream) error {
	buf := make([]byte, 4+512)
	for {
		if _, err := io.ReadFull(s, buf[:4]); err != nil {
			if errors.Is(err, io.EOF) {
				return s.Close()
			}
			s.CancelWrite(2)
			return err
		}
		size := binary.BigEndian.Uint32(buf[:4])
		if size > maxFrame {
			s.CancelRead(2)
			s.CancelWrite(2)
			return fmt.Errorf("echo frame of %d bytes is too large", size)
		}
		if int(4+size) > len(buf) {
			nb := make([]byte, 4+size)
			copy(nb, buf[:4])
			buf = nb
		}
		if _, err := io.ReadFull(s, buf[4:4+size]); err != nil {
			s.CancelWrite(2)
			return err
		}
		if _, err := s.Write(buf[:4+size]); err != nil {
			s.CancelRead(2)
			return err
		}
	}
}

// serveSink reads an 8-byte length N and N bytes, answers with the count
// read, closes, and then consumes the opener's end of stream.
func serveSink(s *iroh.Stream) error {
	var hdr [8]byte
	if _, err := io.ReadFull(s, hdr[:]); err != nil {
		s.CancelWrite(2)
		return err
	}
	want := binary.BigEndian.Uint64(hdr[:])
	buf := make([]byte, 256<<10)
	var got uint64
	for got < want {
		k := min(uint64(len(buf)), want-got)
		n, err := s.Read(buf[:k])
		got += uint64(n)
		if err != nil {
			break
		}
	}
	binary.BigEndian.PutUint64(hdr[:], got)
	if _, err := s.Write(hdr[:]); err != nil {
		s.CancelRead(2)
		return err
	}
	_ = s.Close()
	_ = s.SetReadDeadline(time.Now().Add(drainTimeout))
	_, _ = io.Copy(io.Discard, s)
	return nil
}

// openStream opens one bidirectional stream within streamOpenTimeout.
func openStream(ctx context.Context, c *iroh.Conn) (*iroh.Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, streamOpenTimeout)
	defer cancel()
	return c.OpenStreamSync(ctx)
}

// emptyEcho opens an E stream with no frames: it sends the service byte,
// ends the stream and waits for the remote to end it. It proves that the
// connection carries a stream end to end.
func emptyEcho(ctx context.Context, c *iroh.Conn, streams *gauge) error {
	streams.inc()
	defer streams.dec()
	s, err := c.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = s.SetDeadline(dl)
	}
	if _, err := s.Write([]byte{svcEcho}); err != nil {
		s.CancelRead(0)
		return err
	}
	if err := s.Close(); err != nil {
		s.CancelRead(0)
		return err
	}
	rest, err := io.ReadAll(io.LimitReader(s, 16))
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("empty echo returned %d bytes", len(rest))
	}
	return nil
}

// echoRTT runs count round trips of size-byte frames on one E stream.
func echoRTT(ctx context.Context, c *iroh.Conn, streams *gauge, size, count int, interval time.Duration) ([]float64, error) {
	streams.inc()
	defer streams.dec()
	s, err := openStream(ctx, c)
	if err != nil {
		return nil, err
	}
	fail := func(err error) ([]float64, error) {
		s.CancelRead(0)
		s.CancelWrite(0)
		return nil, err
	}
	_ = s.SetDeadline(time.Now().Add(ioStallTimeout))
	if _, err := s.Write([]byte{svcEcho}); err != nil {
		return fail(err)
	}
	frame := make([]byte, 4+size)
	binary.BigEndian.PutUint32(frame, uint32(size))
	for i := range size {
		frame[4+i] = byte(i % 251)
	}
	back := make([]byte, len(frame))
	samples := make([]float64, 0, count)
	for i := range count {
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
			return fail(fmt.Errorf("echo frame %d came back altered", i))
		}
		if interval > 0 && i+1 < count {
			select {
			case <-time.After(interval):
			case <-ctx.Done():
				return fail(ctx.Err())
			}
		}
	}
	_ = s.Close()
	_ = s.SetReadDeadline(time.Now().Add(drainTimeout))
	_, _ = io.Copy(io.Discard, s)
	return samples, nil
}

// sinkSend sends total bytes on one S stream in chunk-byte writes. It
// returns the time from the first byte written until the receiver's count
// arrived, and that count.
func sinkSend(ctx context.Context, c *iroh.Conn, streams *gauge, total, chunk int64) (time.Duration, uint64, error) {
	streams.inc()
	defer streams.dec()
	s, err := openStream(ctx, c)
	if err != nil {
		return 0, 0, err
	}
	fail := func(err error) (time.Duration, uint64, error) {
		s.CancelRead(0)
		s.CancelWrite(0)
		return 0, 0, err
	}
	buf := bytes.Repeat([]byte{0x5a}, int(min(chunk, max(total, 1))))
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
	if err := s.Close(); err != nil {
		return fail(err)
	}
	_ = s.SetReadDeadline(time.Now().Add(ioStallTimeout))
	var cnt [8]byte
	if _, err := io.ReadFull(s, cnt[:]); err != nil {
		return fail(fmt.Errorf("waiting for the receiver's count: %w", err))
	}
	elapsed := time.Since(t)
	_ = s.SetReadDeadline(time.Now().Add(drainTimeout))
	_, _ = io.Copy(io.Discard, s)
	return elapsed, binary.BigEndian.Uint64(cnt[:]), nil
}

// heldStream is an open H stream; release ends it.
type heldStream struct {
	s       *iroh.Stream
	streams *gauge
}

func openHold(ctx context.Context, c *iroh.Conn, streams *gauge) (*heldStream, error) {
	s, err := openStream(ctx, c)
	if err != nil {
		return nil, err
	}
	_ = s.SetWriteDeadline(time.Now().Add(streamOpenTimeout))
	if _, err := s.Write([]byte{svcHold}); err != nil {
		s.CancelRead(0)
		s.CancelWrite(0)
		return nil, err
	}
	_ = s.SetWriteDeadline(time.Time{})
	streams.inc()
	return &heldStream{s: s, streams: streams}, nil
}

func (h *heldStream) release() {
	_ = h.s.Close()
	h.s.CancelRead(0)
	h.streams.dec()
}

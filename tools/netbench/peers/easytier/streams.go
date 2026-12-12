package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"
)

// Stream service bytes (PROTOCOL.md, "Streams between peers").
const (
	svcEcho = 'E'
	svcSink = 'S'
	svcHold = 'H'
)

// maxEchoFrame bounds one E frame this peer will buffer.
const maxEchoFrame = 64 << 20

// serveStreams accepts the streams that easytier-core forwards from the
// node's virtual address to this loopback listener.
func (p *peer) serveStreams(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go p.serveStream(c)
	}
}

func (p *peer) serveStream(c net.Conn) {
	p.inbound.Add(1)
	defer p.inbound.Add(-1)
	defer c.Close()
	var kind [1]byte
	if _, err := io.ReadFull(c, kind[:]); err != nil {
		return
	}
	switch kind[0] {
	case svcEcho:
		serveEcho(c)
	case svcSink:
		serveSink(c)
	case svcHold:
		_, _ = io.Copy(io.Discard, c)
	default:
		p.logf(levelDebug, "inbound stream with unknown service byte 0x%02x", kind[0])
	}
}

// serveEcho returns every frame unchanged until the opener closes.
func serveEcho(c net.Conn) {
	buf := make([]byte, 4+64*1024)
	for {
		if _, err := io.ReadFull(c, buf[:4]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(buf[:4])
		if n > maxEchoFrame {
			return
		}
		if int(n)+4 > len(buf) {
			nb := make([]byte, 4+int(n))
			copy(nb, buf[:4])
			buf = nb
		}
		if _, err := io.ReadFull(c, buf[4:4+n]); err != nil {
			return
		}
		if _, err := c.Write(buf[:4+n]); err != nil {
			return
		}
	}
}

// serveSink reads the announced number of bytes, answers with the count it
// read and closes.
func serveSink(c net.Conn) {
	var hdr [8]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return
	}
	want := binary.BigEndian.Uint64(hdr[:])
	buf := make([]byte, 256<<10)
	var got uint64
	for got < want {
		chunk := buf
		if rest := want - got; rest < uint64(len(chunk)) {
			chunk = chunk[:rest]
		}
		n, err := c.Read(chunk)
		got += uint64(n)
		if err != nil {
			break
		}
	}
	binary.BigEndian.PutUint64(hdr[:], got)
	_, _ = c.Write(hdr[:])
}

// socksDial opens a TCP connection to vip:port inside the EasyTier network
// through the SOCKS5 server of this peer's easytier-core (RFC 1928, no
// authentication, CONNECT to an IPv4 address). The context bounds the
// handshake; the returned connection has no deadline.
func socksDial(ctx context.Context, proxy string, vip netip.Addr, port int) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", proxy)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	fail := func(err error) (net.Conn, error) {
		c.Close()
		if ctx.Err() != nil {
			err = fmt.Errorf("%w (%v)", err, ctx.Err())
		}
		return nil, err
	}
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		return fail(err)
	}
	var b [10]byte
	if _, err := io.ReadFull(c, b[:2]); err != nil {
		return fail(fmt.Errorf("socks5 greeting: %w", err))
	}
	if b[0] != 5 || b[1] != 0 {
		return fail(fmt.Errorf("socks5 greeting refused (method %d)", b[1]))
	}
	req := []byte{5, 1, 0, 1, 0, 0, 0, 0, byte(port >> 8), byte(port)}
	a4 := vip.As4()
	copy(req[4:8], a4[:])
	if _, err := c.Write(req); err != nil {
		return fail(err)
	}
	if _, err := io.ReadFull(c, b[:4]); err != nil {
		return fail(fmt.Errorf("socks5 connect: %w", err))
	}
	if b[1] != 0 {
		return fail(&socksRefused{code: b[1]})
	}
	var skip int
	switch b[3] {
	case 1:
		skip = 4 + 2
	case 4:
		skip = 16 + 2
	case 3:
		if _, err := io.ReadFull(c, b[:1]); err != nil {
			return fail(err)
		}
		skip = int(b[0]) + 2
	default:
		return fail(errors.New("socks5 connect: bad address type in reply"))
	}
	if _, err := io.CopyN(io.Discard, c, int64(skip)); err != nil {
		return fail(err)
	}
	if !stop() {
		c.Close()
		return nil, ctx.Err()
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}

// socksRefused is a SOCKS5 CONNECT that the server answered with an error.
type socksRefused struct{ code byte }

func (e *socksRefused) Error() string {
	names := map[byte]string{1: "general failure", 2: "not allowed", 3: "network unreachable", 4: "host unreachable",
		5: "connection refused", 6: "connect timed out inside easytier-core", 7: "command not supported", 8: "address type not supported"}
	return fmt.Sprintf("socks5 connect refused (reply %d, %s)", e.code, names[e.code])
}

// transient reports a refusal that a later attempt may not meet: no route
// yet, or easytier-core's own 10 s connect deadline.
func (e *socksRefused) transient() bool { return e.code == 3 || e.code == 4 || e.code == 6 }

// echoRound sends one E frame of len(payload) bytes and reads it back.
func echoRound(c net.Conn, frame []byte, back []byte) error {
	if _, err := c.Write(frame); err != nil {
		return err
	}
	if _, err := io.ReadFull(c, back[:len(frame)]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(back[:4]) != uint32(len(frame)-4) {
		return errors.New("echo frame came back with another length")
	}
	return nil
}

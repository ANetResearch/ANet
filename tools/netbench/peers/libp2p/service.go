package main

import (
	"encoding/binary"
	"io"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// protoID is the one protocol of the bench streams; the first byte of each
// stream selects the service.
const protoID = protocol.ID("/anet-bench/1.0.0")

const (
	svcEcho = 'E'
	svcSink = 'S'
	svcHold = 'H'
)

// serveStream serves E, S and H for any peer, over any connection.
func (n *node) serveStream(s network.Stream) {
	var sel [1]byte
	if _, err := io.ReadFull(s, sel[:]); err != nil {
		_ = s.Reset()
		return
	}
	switch sel[0] {
	case svcEcho:
		serveEcho(s)
	case svcSink:
		serveSink(s)
	case svcHold:
		_, _ = io.Copy(io.Discard, s)
		_ = s.Close()
	default:
		n.log.Debug("unknown service byte", "byte", sel[0], "peer", s.Conn().RemotePeer())
		_ = s.Reset()
	}
}

// serveEcho returns each length-prefixed frame unchanged until the opener
// closes the stream.
func serveEcho(s network.Stream) {
	buf := make([]byte, 4+512)
	for {
		if _, err := io.ReadFull(s, buf[:4]); err != nil {
			if err == io.EOF {
				_ = s.Close()
			} else {
				_ = s.Reset()
			}
			return
		}
		size := binary.BigEndian.Uint32(buf[:4])
		if size > maxFrame {
			_ = s.Reset()
			return
		}
		if int(4+size) > len(buf) {
			nb := make([]byte, 4+size)
			copy(nb, buf[:4])
			buf = nb
		}
		if _, err := io.ReadFull(s, buf[4:4+size]); err != nil {
			_ = s.Reset()
			return
		}
		if _, err := s.Write(buf[:4+size]); err != nil {
			_ = s.Reset()
			return
		}
	}
}

// serveSink reads an 8-byte length N and N bytes, answers with the count
// read, and closes.
func serveSink(s network.Stream) {
	var hdr [8]byte
	if _, err := io.ReadFull(s, hdr[:]); err != nil {
		_ = s.Reset()
		return
	}
	want := binary.BigEndian.Uint64(hdr[:])
	buf := make([]byte, 256<<10)
	var got uint64
	for got < want {
		k := uint64(len(buf))
		if want-got < k {
			k = want - got
		}
		r, err := s.Read(buf[:k])
		got += uint64(r)
		if err != nil {
			break
		}
	}
	binary.BigEndian.PutUint64(hdr[:], got)
	if _, err := s.Write(hdr[:]); err != nil {
		_ = s.Reset()
		return
	}
	_ = s.Close()
}

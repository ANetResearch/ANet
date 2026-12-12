package main

import (
	"encoding/binary"
	"sync/atomic"
)

// wsCount counts, live, what upgraded connections (the push and watch
// channels of ANet 0.4.0, section 3.1) carry through the front: bytes and
// WebSocket frames per direction, pings and pongs apart. hub_stats reads it
// while the connections stay open, which the per-request accounting cannot
// do (a request is counted when it ends).
type wsCount struct {
	open                atomic.Int64
	upgrades            atomic.Int64
	bytesIn, bytesOut   atomic.Int64
	pingIn, pingOut     atomic.Int64 // In: client to hub
	pongIn, pongOut     atomic.Int64
	framesIn, framesOut atomic.Int64 // every other frame (data, continuation, close)
}

func (w *wsCount) snapshot() map[string]int64 {
	return map[string]int64{
		"open": w.open.Load(), "upgrades": w.upgrades.Load(),
		"bytes_in": w.bytesIn.Load(), "bytes_out": w.bytesOut.Load(),
		"ping_in": w.pingIn.Load(), "ping_out": w.pingOut.Load(),
		"pong_in": w.pongIn.Load(), "pong_out": w.pongOut.Load(),
		"frames_in": w.framesIn.Load(), "frames_out": w.framesOut.Load(),
	}
}

// delta is now minus base for every counter but open.
func wsDelta(now, base map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(now))
	for k, v := range now {
		if k == "open" {
			out[k] = v
			continue
		}
		out[k] = v - base[k]
	}
	return out
}

// wsFrames follows one direction of a WebSocket byte stream (RFC 6455,
// section 5.2) and counts its frames by opcode. It skips the payloads and,
// for the direction from the hub, first the HTTP response that switched
// protocols. It never buffers more than one frame header.
type wsFrames struct {
	head  int // bytes of "\r\n\r\n" matched while skipping the HTTP head; -1 when done
	hdr   [14]byte
	hn    int
	left  uint64
	ping  *atomic.Int64
	pong  *atomic.Int64
	other *atomic.Int64
}

func newWSFrames(skipHead bool, ping, pong, other *atomic.Int64) *wsFrames {
	f := &wsFrames{head: -1, ping: ping, pong: pong, other: other}
	if skipHead {
		f.head = 0
	}
	return f
}

func (f *wsFrames) feed(b []byte) {
	for len(b) > 0 {
		if f.head >= 0 {
			c := b[0]
			b = b[1:]
			switch {
			case c == "\r\n\r\n"[f.head]:
				f.head++
			case c == '\r':
				f.head = 1
			default:
				f.head = 0
			}
			if f.head == 4 {
				f.head = -1
			}
			continue
		}
		if f.left > 0 {
			n := min(uint64(len(b)), f.left)
			f.left -= n
			b = b[n:]
			continue
		}
		f.hdr[f.hn] = b[0]
		f.hn++
		b = b[1:]
		if f.hn < 2 {
			continue
		}
		need, l7 := 2, f.hdr[1]&0x7f
		switch l7 {
		case 126:
			need += 2
		case 127:
			need += 8
		}
		if f.hdr[1]&0x80 != 0 {
			need += 4 // masking key
		}
		if f.hn < need {
			continue
		}
		switch l7 {
		case 126:
			f.left = uint64(binary.BigEndian.Uint16(f.hdr[2:4]))
		case 127:
			f.left = binary.BigEndian.Uint64(f.hdr[2:10])
		default:
			f.left = uint64(l7)
		}
		switch f.hdr[0] & 0x0f {
		case 0x9:
			f.ping.Add(1)
		case 0xA:
			f.pong.Add(1)
		default:
			f.other.Add(1)
		}
		f.hn = 0
	}
}

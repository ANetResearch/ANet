package lab

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
)

// ServeSTUN answers STUN binding requests (RFC 8489) with the address they
// came from, as XOR-MAPPED-ADDRESS and MAPPED-ADDRESS. It gives stacks that
// learn their public address from STUN (EasyTier) what iroh's and libp2p's
// relays tell their clients, so that hole punching is compared on equal
// terms inside the lab, where no public STUN server exists. Requests to
// change address or port are answered from the same address.
func ServeSTUN(addr string, log io.Writer) error {
	pc, err := net.ListenPacket("udp4", addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "stun: listening on %s\n", pc.LocalAddr())
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return err
		}
		if n < 20 || binary.BigEndian.Uint16(buf[0:2]) != 0x0001 || binary.BigEndian.Uint32(buf[4:8]) != 0x2112A442 {
			continue
		}
		ua, ok := from.(*net.UDPAddr)
		if !ok || ua.IP.To4() == nil {
			continue
		}
		_, _ = pc.WriteTo(bindingSuccess(buf[8:20], ua), from)
	}
}

func bindingSuccess(txid []byte, ua *net.UDPAddr) []byte {
	ip := ua.IP.To4()
	attr := func(typ uint16, v []byte) []byte {
		b := make([]byte, 4+len(v))
		binary.BigEndian.PutUint16(b[0:2], typ)
		binary.BigEndian.PutUint16(b[2:4], uint16(len(v)))
		copy(b[4:], v)
		return b
	}
	mapped := []byte{0, 0x01, 0, 0, ip[0], ip[1], ip[2], ip[3]}
	binary.BigEndian.PutUint16(mapped[2:4], uint16(ua.Port))
	xor := []byte{0, 0x01, 0, 0, ip[0] ^ 0x21, ip[1] ^ 0x12, ip[2] ^ 0xA4, ip[3] ^ 0x42}
	binary.BigEndian.PutUint16(xor[2:4], uint16(ua.Port)^0x2112)
	body := append(attr(0x0020, xor), attr(0x0001, mapped)...)
	msg := make([]byte, 20, 20+len(body))
	binary.BigEndian.PutUint16(msg[0:2], 0x0101)
	binary.BigEndian.PutUint16(msg[2:4], uint16(len(body)))
	binary.BigEndian.PutUint32(msg[4:8], 0x2112A442)
	copy(msg[8:20], txid)
	return append(msg, body...)
}

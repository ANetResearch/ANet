package main

import (
	"context"
	"net"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/transport"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/libp2p/go-libp2p/p2p/transport/tcpreuse"
	manet "github.com/multiformats/go-multiaddr/net"
	"golang.org/x/net/ipv4"
)

// wireTx and wireRx count the bytes this process wrote to and read from
// its own TCP and UDP sockets: TCP payload and UDP datagram payload, so
// QUIC packet headers, TLS or Noise records, yamux frames and relayed
// circuits (which travel inside connections to the relay) are included,
// while IP, TCP and UDP headers, TCP acknowledgements and retransmissions
// are not.
var wireTx, wireRx atomic.Int64

// newCountedTCP is libp2p's TCP transport whose raw connections, inbound
// and outbound, pass through a byte counter before the security handshake.
func newCountedTCP(up transport.Upgrader, rm network.ResourceManager, shared *tcpreuse.ConnMgr) (*tcp.TcpTransport, error) {
	return tcp.NewTCPTransport(countingUpgrader{up}, rm, shared)
}

type countingUpgrader struct{ transport.Upgrader }

func (u countingUpgrader) UpgradeListener(t transport.Transport, l manet.Listener) transport.Listener {
	return u.UpgradeGatedMaListener(t, u.GateMaListener(l))
}

func (u countingUpgrader) UpgradeGatedMaListener(t transport.Transport, l transport.GatedMaListener) transport.Listener {
	return u.Upgrader.UpgradeGatedMaListener(t, countedListener{l})
}

func (u countingUpgrader) Upgrade(ctx context.Context, t transport.Transport, c manet.Conn, dir network.Direction, p peer.ID, scope network.ConnManagementScope) (transport.CapableConn, error) {
	return u.Upgrader.Upgrade(ctx, t, countedConn{c}, dir, p, scope)
}

type countedListener struct{ transport.GatedMaListener }

func (l countedListener) Accept() (manet.Conn, network.ConnManagementScope, error) {
	c, scope, err := l.GatedMaListener.Accept()
	if err != nil {
		return nil, nil, err
	}
	return countedConn{c}, scope, nil
}

type countedConn struct{ manet.Conn }

func (c countedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	wireRx.Add(int64(n))
	return n, err
}

func (c countedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	wireTx.Add(int64(n))
	return n, err
}

// listenUDPCounted opens the UDP sockets QUIC uses for listening and
// dialling. The wrapper keeps quic-go's fast paths: it is still an
// OOB-capable conn (GSO, ECN, packet info through the embedded
// *net.UDPConn) and reads batches with recvmmsg itself.
func listenUDPCounted(netw string, laddr *net.UDPAddr) (net.PacketConn, error) {
	c, err := net.ListenUDP(netw, laddr)
	if err != nil {
		return nil, err
	}
	return &countedUDP{UDPConn: c, batch: ipv4.NewPacketConn(c)}, nil
}

type countedUDP struct {
	*net.UDPConn
	batch *ipv4.PacketConn
}

func (c *countedUDP) ReadBatch(ms []ipv4.Message, flags int) (int, error) {
	n, err := c.batch.ReadBatch(ms, flags)
	var sum int
	for i := 0; i < n; i++ {
		sum += ms[i].N
	}
	wireRx.Add(int64(sum))
	return n, err
}

func (c *countedUDP) ReadFrom(b []byte) (int, net.Addr, error) {
	n, a, err := c.UDPConn.ReadFrom(b)
	wireRx.Add(int64(n))
	return n, a, err
}

func (c *countedUDP) ReadMsgUDP(b, oob []byte) (int, int, int, *net.UDPAddr, error) {
	n, oobn, flags, a, err := c.UDPConn.ReadMsgUDP(b, oob)
	wireRx.Add(int64(n))
	return n, oobn, flags, a, err
}

func (c *countedUDP) WriteTo(b []byte, a net.Addr) (int, error) {
	n, err := c.UDPConn.WriteTo(b, a)
	wireTx.Add(int64(n))
	return n, err
}

func (c *countedUDP) WriteMsgUDP(b, oob []byte, a *net.UDPAddr) (int, int, error) {
	n, oobn, err := c.UDPConn.WriteMsgUDP(b, oob, a)
	wireTx.Add(int64(n))
	return n, oobn, err
}

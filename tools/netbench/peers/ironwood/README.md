# Ironwood bench peer

`peer-ironwood` is the ANet-Network-Bench peer for
[Ironwood](https://github.com/Arceliar/ironwood), the routing core of
Yggdrasil. It implements `tools/netbench/PROTOCOL.md` (version 1). One process
is one overlay node with one ed25519 key.

## Versions

| Component | Version |
|---|---|
| Ironwood | commit `0712eccbb9625c96df38beca1d9649c9bfd1a4d2` (2026-10-23, "Merge pull request #56"), the head of `main` on 2026-12-12 and the commit used in the overlay study. Go pseudo-version `v0.0.0-20261023231900-0712eccbb962`. The repository has no tags or releases. |
| quic-go | `v0.66.0` |
| Go | 1.26.6 |

Nothing is vendored; `go.sum` pins the module hashes.

## Build and test

```sh
./build.sh                  # writes ${NETBENCH_BIN:-../../bin}/peer-ironwood
go test -v .                # about 2 minutes; starts up to 257 processes
go test -short -v .         # skips the 256-peer test; 10 s idle window
```

Test environment: `NETBENCH_IDLE_SECONDS` sets the idle window (default 60),
`NETBENCH_MANY` the number of peers linked to one node (default 256; `0`
skips). `NETBENCH_CPUPROFILE=<file>` makes a peer process write a CPU profile
until it exits.

`common.go` and `peer_test.go` are identical in the Ironwood and Pinecone
peers (`TestCommonFileInSync` checks this); `overlay.go` holds the
stack-specific adapter.

## Links and routing

- **Identity.** `key_seed` is the ed25519 seed; without it a random key is
  generated. `peer_id` is the public key in hexadecimal.
- **Links.** A node accepts links on `listen_ip`:`port` (TCP; default
  `0.0.0.0` and any port) and opens a link to every `tcp://host:port` URL in
  `opts.links` and to the `relay` address. Configured links reconnect with a
  backoff of 0.5 s doubling to 8 s. `start` answers once every configured link
  has finished its first attempt, or after 5 s.
- **Link handshake.** Each side sends the magic `ANBL`, version 1, a link kind
  (configured or direct), its public key and an ed25519 signature over these
  fields. The socket is then handed to `PacketConn.HandleConn(key, conn, 0)`.
  The handshake proves possession of the key; it carries no challenge, so it
  does not resist replay (Ironwood's own signed router messages make a replayed
  link useless). Links are plain TCP; TLS links are not provided because QUIC
  already encrypts every payload end to end.
- **Routing** is Ironwood's own, with default settings: a spanning tree rooted
  at the lowest key, greedy forwarding by tree distance weighted by link
  latency, and bloom-filter-guided lookups from key to tree coordinates.
  Maintenance runs every second, lookups are throttled to one per second per
  destination, and a path expires one minute after the last packet received
  from its destination.
- **Relay.** `role: relay` is an ordinary node that others link to; its `addr`
  is its link URL. A relay also serves streams.
- **Multi-hop.** A chain in which each node lists only its neighbour in
  `opts.links` routes end to end by key through the tree; nothing else is
  configured.

## Transport on the datagrams

- **Packet layer.** The adapter uses `network.PacketConn`, Ironwood's routing
  layer without encryption. QUIC encrypts end to end and its handshake binds
  the overlay identity (below); Ironwood's `network` layer does not
  authenticate a datagram's source key, so this binding is required.
  `opts.encrypted: true` puts `encrypted.PacketConn` (NaCl box sessions)
  under QUIC instead, which adds a second encryption layer and about 50 to 80
  bytes per datagram.
- **QUIC.** quic-go runs on the packet connection with the 32-byte public key
  as the address. TLS 1.3 with ALPN `anet-netbench/1`; each node presents a
  self-signed certificate for its own ed25519 key. The client requires the
  server certificate key to equal the dialled key, and the server requires the
  client certificate key to equal the connection's overlay source key. Up to
  2^20 concurrent incoming streams per connection; keepalive 15 s and idle
  timeout 30 s (`opts.keepalive_ms`, `opts.idle_timeout_ms`). The keepalive
  also keeps Ironwood's path from expiring. Congestion control is quic-go's
  default; the TCP links are lossless, so QUIC sees loss only where Ironwood
  drops packets (queues capped at 1 MiB per link and for local delivery).
- **Streams.** The `E`, `S` and `H` services of the protocol, each stream
  starting with its selector byte.
- **Route resolution before the handshake.** `dial` first resolves the
  destination's tree coordinates (`SendLookup` and the path-notify callback,
  bounded by the dial timeout) and only then starts the QUIC handshake. The
  lookup time is part of the dial time.
- **Pending-path queue.** While Ironwood looks a destination up it keeps only
  the latest packet for it, which would cut a QUIC server's first flight to
  its last datagram and cost a retransmission timeout. The adapter queues
  datagrams for a destination without a known path (up to 256 datagrams, at
  most 3 s) and releases them in order once the path is installed.

## MTU

Ironwood's maximum message is 1 MiB, so its datagram MTU is about 1 MiB less
the routing header. quic-go never builds packets larger than 1452 bytes, and
Path MTU discovery requires a UDP socket that can set the don't-fragment bit,
so the adapter sets QUIC's initial packet size to 1452 bytes, which is then
also the packet size for the life of the connection. `start` fails if the
overlay MTU is below QUIC's minimum of 1200 bytes. Each QUIC packet is one
overlay datagram; Ironwood's header adds about 85 bytes to it (source and
destination keys, both tree coordinate lists, watermark, type and length).

## Protocol mapping

| Request | Behaviour |
|---|---|
| `start` | `addr` is `<key>` when `direct` is false and `<key>@tcp://ip:port` when it is true. With `listen_ip` `0.0.0.0` or `::`, the URL part lists the host's non-loopback interface addresses, comma separated. A relay's `addr` is its URL list alone. |
| `dial` | If the target's `addr` carries link URLs and no link to that key exists, a direct link is opened to the first URL that answers (within half the timeout; on failure the dial is routed through the overlay instead). A key-only `addr` is routed through the existing links. Route resolution and the QUIC handshake follow; `ms` covers all of it. `fresh` (default true) first closes this node's earlier connections to the key, with the direct link they held. A URL-only `addr` (a relay's) is accepted; the key comes from the link handshake. |
| `path` | `direct` when the endpoints share a direct link (opened by a dial because the target's `addr` carried its URL, on either side); otherwise `overlay`, including adjacent nodes joined by a configured link (`opts.links`, `relay`). `rtt_ms` is QUIC's smoothed RTT. A `path` event is emitted when a dialled connection changes between the two. |
| `wait_direct` | Ironwood never creates links by itself, so an overlay connection answers `timeout` unless a direct link to the same key appears meanwhile. A connection that is already direct answers at once with the time from its dial until it became direct, which for a direct dial is the dial time. |
| `rtt`, `send`, `hold` | One `E` stream, one `S` stream, and `M` `H` streams, as specified. |
| `close` | Sends QUIC `CONNECTION_CLOSE`; 50 ms later closes the direct link the connection held, unless another connection still holds it. |
| `stats` | `rss_kb` from `VmRSS`. `conns`: live QUIC connections, dialled and accepted. `streams`: open streams at this endpoint, both its own `rtt`, `send` and `hold` streams and the streams it serves. `wire`: bytes read from and written to all link sockets, both directions, link handshakes included; TCP payload only, without TCP/IP headers. |
| `stop` | Answers `{}`, closes connections and links, and exits. The process also exits when standard input closes. |

## Interpretations of the protocol

- `path: direct` means a link opened for the purpose of reaching that peer.
  Configured links are overlay infrastructure, so a connection between
  adjacent nodes over a configured link reports `overlay`. This matches the
  driver convention that a chain dial to a key-only `addr` answers `overlay`.
- "Time since dial" in `wait_direct` is read as the time from the dial until
  the connection became direct, not the time elapsed since the dial.
- Route resolution and the pending-path queue are adapter behaviour, not
  Ironwood behaviour; both are described above so that results can be read
  with them in mind.

## Limitations

- **No NAT traversal.** Ironwood and Yggdrasil do no hole punching, UPnP or
  STUN. A direct path exists only when a dial can open a TCP link to the
  peer's own URL; `wait_direct` never succeeds otherwise.
- **Stability.** The author describes Ironwood as pre-alpha with no stable API
  and no compatibility between commits, and as unaudited. The commit is
  pinned.
- **QUIC over TCP links.** Every hop is a TCP connection, so QUIC's loss
  recovery and RTT estimate sit on top of TCP retransmission and buffering;
  on lossy paths this produces head-of-line blocking and inflated RTTs.
- **Per-packet cost.** Each 1452-byte QUIC packet passes through Ironwood's
  actors and a 4 KiB buffered TCP writer (a write system call every two or
  three packets). Single-stream throughput on loopback is in the tens of
  MiB/s and varies with host load.
- **Cold start.** On a newly formed overlay the first lookup succeeds only
  after Ironwood's one-second maintenance has built the tree and exchanged
  bloom filters, and lookups are throttled to one per second. The first dial
  after the overlay forms takes 2 to 3 s; later dials take milliseconds.
- **Idle behaviour.** Idle links carry no keepalives (router refresh every
  4 minutes), so a dead link is noticed only when traffic uses it. Paths
  expire after one minute without traffic; the QUIC keepalive refreshes them.
- **Metadata.** Every forwarding node sees source and destination keys,
  coordinates, sizes and timing; lookups spread through the tree. There is no
  peering allow-list.

## Loopback measurements

Measured with `go test -v .` on 127.0.0.1, on a shared 8-core host, on
2026-12-12. Throughput in particular varies with host load between runs.

| Measurement | Result |
|---|---|
| First dial on a newly formed overlay (two fresh nodes, direct link) | 2.06 s |
| First dial along a newly formed chain of 4 nodes (3 links) | 3.07 s |
| Dial when settled, direct (new TCP link, lookup, QUIC), p50 of 5 | 5.0 ms |
| Dial when settled, 3 links, p50 of 3 | 5.4 ms |
| RTT, 64-byte echo, p50: direct link / 1 configured link / 3 links | 0.50 / 0.42 / 1.24 ms |
| One stream: 100 MiB over a direct link | 43.1 MiB/s (2.32 s) |
| One stream: 10 MiB over 3 links | 20.2 MiB/s (other runs up to 28 MiB/s) |
| Idle RSS: one link, no connection / one link and one held connection | 10.2 to 11.4 MiB / 11.1 to 12.6 MiB |
| Idle link traffic, tx+rx at one end, 5-minute window | 119 B/min per link (0 in a 1-minute window; the router refresh runs every 4 minutes) |
| Idle link with one QUIC connection (keepalive 15 s), tx+rx | 1.6 to 1.7 KB/min |
| 256 peers linked to one relay: relay dials every peer (32 at a time) | all 256 succeed; dial p50 57.9 ms, p99 82.1 ms; relay RSS 43.8 MiB with 256 connections |
| Peer, relay, peer RTT (64 bytes, p50) | 1.12 ms |

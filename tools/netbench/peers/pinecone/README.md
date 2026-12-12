# Pinecone bench peer

`peer-pinecone` is the ANet-Network-Bench peer for
[Pinecone](https://github.com/matrix-org/pinecone), the Matrix.org overlay
router. It implements `tools/netbench/PROTOCOL.md` (version 1). One process is
one overlay node with one ed25519 key.

## Versions and maintenance status

| Component | Version |
|---|---|
| Pinecone | commit `b35aec69f59eb9bb8bd5a8c6be30fc276d3cce96` (2025-03-04), the last commit on `main`. Go pseudo-version `v0.11.1-0.20250304155558-b35aec69f59e`. |
| quic-go | `v0.66.0` |
| Go | 1.26.6 |

Nothing is vendored; `go.sum` pins the module hashes.

Pinecone is effectively unmaintained:

- The last change to the router (`router/`, `types/`) is `61850f0` of
  2023-01-11. The 2025 commits only fix cross-site scripting in the simulator
  user interface. The last tag, `v0.11.0`, is from 2022-11-17. The repository
  is not archived.
- Pinecone pins quic-go `v0.37.4` (2023) for its own `sessions` package. This
  peer imports only `router` and `types`, which do not use quic-go, and runs
  the same current quic-go as the Ironwood peer.
- Matrix's 2026 peer-to-peer work states that it does not plan to build an
  overlay network and uses iroh instead (arewep2pyet.com, read 2026-12-12; see
  `anet-research/notes/overlay.md`, section 7).

## Build and test

```sh
./build.sh                  # writes ${NETBENCH_BIN:-../../bin}/peer-pinecone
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
  fields. The socket is then attached with `Router.Connect` and
  `ConnectionPublicKey`, which skips Pinecone's own version handshake (both
  ends run the same build). The handshake proves possession of the key; it
  carries no challenge, so it does not resist replay. Links are plain TCP.
- **Routing** is Pinecone's own, with default settings: a spanning tree rooted
  at the highest key, and SNEK ("virtual snake") routing by key, which forwards
  greedily through keyspace using tree ancestors and paths that each node sets
  up to its keyspace neighbours (bootstrap every 5 s). Frames to a key whose
  tree coordinates are cached (from earlier traffic) are tree-routed.
  Keepalives run every 3 s per link, with a 5 s timeout. Hop limiting is off,
  as is Pinecone's default.
- **Relay.** `role: relay` is an ordinary node that others link to; its `addr`
  is its link URL. A relay also serves streams.
- **Multi-hop.** A chain in which each node lists only its neighbour in
  `opts.links` routes end to end by key; nothing else is configured.

### More than 253 links on one node

A Pinecone router has 254 switch ports, port 0 being the router itself
(`router/consts.go`), so it takes at most 253 peerings. To accept more links
(256 peers on one relay must work), the adapter adds helper routers in the
same process ("shards") once a router is full. Each router keeps its last port
for the next shard; shards form a chain behind the main router over in-memory
pipes. A shard has its own key, derived from the node key, and a link attached
to a shard presents the shard's key in the link handshake, because Pinecone
requires a peer's announcements to be signed by the key it peered with. QUIC
connections terminate at the main router only.

A peer attached to a shard is not a direct peer of the main router, so the
main router reaches it only through SNEK paths, which take time to converge:
with 256 peers (4 on the shard) every peer answered within the test, but with
300 peers (48 on the shard) the shard's peers stayed out of reach for more
than 40 s. A second hub built from ordinary nodes shows the same convergence
behaviour, so this is a property of SNEK rather than of the shards.

## Transport on the datagrams

- **Packet layer.** `Router` is itself a `net.PacketConn` addressed by
  `types.PublicKey`. The adapter wraps it with these additions:
  - **Destination tag.** When the destination key is not (yet) known along
    the snake, SNEK delivers a frame to the node whose key is closest, and
    `Router.ReadFrom` hands it up like any other frame. Every datagram
    therefore starts with the first 8 bytes of the destination key, and a
    receiver drops datagrams whose tag is not its own. Without the tag a QUIC
    handshake can complete with the wrong node (the certificate check then
    fails the dial).
  - **Reachability probe before the handshake.** SNEK has no lookup to wait
    for. Unless a datagram arrived from the destination in the last 10 s,
    `dial` first sends a 17-byte probe every 50 ms until the destination
    answers (bounded by the dial timeout), and only then starts QUIC. A cold
    dial is then bounded by snake convergence instead of QUIC's exponential
    handshake retransmission timer, at the cost of one probe round trip on a
    dial to a peer not heard from recently.
- **QUIC.** quic-go runs on the wrapped router with the 32-byte public key as
  the address. TLS 1.3 with ALPN `anet-netbench/1`; each node presents a
  self-signed certificate for its own ed25519 key. The client requires the
  server certificate key to equal the dialled key, and the server requires the
  client certificate key to equal the connection's overlay source key (Pinecone
  frames carry the source key unauthenticated). Up to 2^20 concurrent incoming
  streams per connection; keepalive 15 s and idle timeout 30 s
  (`opts.keepalive_ms`, `opts.idle_timeout_ms`). Congestion control is
  quic-go's default.
- **Streams.** The `E`, `S` and `H` services of the protocol, each stream
  starting with its selector byte.

## MTU

A Pinecone frame carries at most 65535 payload bytes (`types.MaxPayloadSize`);
the adapter's tag leaves 65527. quic-go never builds packets larger than
1452 bytes, and Path MTU discovery requires a UDP socket that can set the
don't-fragment bit, so the adapter sets QUIC's initial packet size to 1452
bytes, which is then also the packet size for the life of the connection.
`start` fails if the overlay MTU is below QUIC's minimum of 1200 bytes. Each
QUIC packet is one Pinecone frame; the frame adds about 125 bytes to it
(the 8-byte tag, the frame header, the destination, source and watermark keys,
and both coordinate lists).

## Protocol mapping

| Request | Behaviour |
|---|---|
| `start` | `addr` is `<key>` when `direct` is false and `<key>@tcp://ip:port` when it is true. With `listen_ip` `0.0.0.0` or `::`, the URL part lists the host's non-loopback interface addresses, comma separated. A relay's `addr` is its URL list alone. |
| `dial` | If the target's `addr` carries link URLs and no link to that key exists, a direct link is opened to the first URL that answers (within half the timeout; on failure the dial is routed through the overlay instead). A key-only `addr` is routed through the existing links. The probe and the QUIC handshake follow; `ms` covers all of it. `fresh` (default true) first closes this node's earlier connections to the key, with the direct link they held. A URL-only `addr` (a relay's) is accepted; the key comes from the link handshake. |
| `path` | `direct` when the endpoints share a direct link (opened by a dial because the target's `addr` carried its URL, on either side); otherwise `overlay`, including adjacent nodes joined by a configured link (`opts.links`, `relay`). `rtt_ms` is QUIC's smoothed RTT. A `path` event is emitted when a dialled connection changes between the two. |
| `wait_direct` | Pinecone never creates links by itself outside its multicast and Bluetooth discovery, which this peer does not use, so an overlay connection answers `timeout` unless a direct link to the same key appears meanwhile. A connection that is already direct answers at once with the time from its dial until it became direct, which for a direct dial is the dial time. |
| `rtt`, `send`, `hold` | One `E` stream, one `S` stream, and `M` `H` streams, as specified. |
| `close` | Sends QUIC `CONNECTION_CLOSE`; 50 ms later closes the direct link the connection held, unless another connection still holds it. |
| `stats` | `rss_kb` from `VmRSS`. `conns`: live QUIC connections, dialled and accepted. `streams`: open streams at this endpoint, both its own `rtt`, `send` and `hold` streams and the streams it serves. `wire`: bytes read from and written to all link sockets, both directions, link handshakes included; TCP payload only, without TCP/IP headers. Shard pipes are in-process and not counted. |
| `stop` | Answers `{}`, closes connections and links, and exits. The process also exits when standard input closes. |

## Interpretations of the protocol

- `path: direct` means a link opened for the purpose of reaching that peer.
  Configured links are overlay infrastructure, so a connection between
  adjacent nodes over a configured link reports `overlay`. This matches the
  driver convention that a chain dial to a key-only `addr` answers `overlay`.
- "Time since dial" in `wait_direct` is read as the time from the dial until
  the connection became direct, not the time elapsed since the dial.
- The destination tag, the probe and the shards are adapter behaviour, not
  Pinecone behaviour; they are described above so that results can be read
  with them in mind.

## Limitations

- **Maintenance.** See above: no router changes since 2023-01 and no owner
  plans for the overlay. Fixes would have to be carried in a fork.
- **No NAT traversal** over the Internet. A direct path exists only when a dial
  can open a TCP link to the peer's own URL.
- **Single-flow throughput.** Pinecone queues at most 16 frames per flow and
  link (`fairFIFOQueueSize`, head drop) and writes every frame with its own
  system call, deadline updates and statistics round trip. A QUIC flow loses
  packets at bursts above 16 frames, its congestion window stays small, and
  throughput on loopback is a few MiB/s.
- **QUIC over TCP links.** Every hop is a TCP connection, so QUIC's loss
  recovery and RTT estimate sit on top of TCP retransmission and buffering.
- **Idle cost.** Keepalives every 3 s per link and snake bootstraps every 5 s
  give a steady idle load of a few kilobytes per link per minute, far above
  Ironwood's.
- **Convergence.** Dials during snake convergence wait for it (seconds on a
  small chain, tens of seconds behind a second hub); see the shard section.
- **Metadata.** Frames carry source and destination keys and coordinates in
  the clear; the README states that Pinecone provides no anonymity. There is
  no peering allow-list.

## Loopback measurements

Measured with `go test -v .` on 127.0.0.1, on a shared 8-core host, on
2026-12-12. Dial times during convergence and throughput vary between runs.

| Measurement | Result |
|---|---|
| First dial on a newly formed overlay (two fresh nodes, direct link) | 59 ms (8 to 114 ms across runs) |
| First dial along a newly formed chain of 4 nodes (3 links) | 0.96 s (1.0 to 6.2 s across runs) |
| Dial when settled, direct (new TCP link, QUIC), p50 of 5 | 7.7 ms |
| Dial when settled, 3 links, p50 of 3 | 6.7 ms |
| RTT, 64-byte echo, p50: direct link / 1 configured link / 3 links | 0.60 / 0.62 / 1.53 ms |
| One stream: 100 MiB over a direct link | 7.1 MiB/s (14.1 s) |
| One stream: 10 MiB over 3 links | 4.3 MiB/s |
| Idle RSS: one link, no connection / one link and one held connection | 10.6 to 12.0 MiB / 12.6 to 13.6 MiB |
| Idle link traffic, tx+rx at one end (1- and 5-minute windows) | 2764 B/min per link |
| Idle link with one QUIC connection (keepalive 15 s), tx+rx | 3.8 KB/min |
| 256 peers linked to one relay (252 on the main router, 4 on a shard): relay dials every peer (32 at a time) | all 256 succeed; dial p50 42.1 ms, p99 90.2 ms; relay RSS 128 MiB with 256 connections |
| Peer, relay, peer RTT (64 bytes, p50) | 1.12 ms |

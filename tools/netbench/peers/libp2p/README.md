# go-libp2p bench peer

`peer-libp2p` is the go-libp2p candidate of ANet-Network-Bench. It implements
the bench peer protocol, version 1 ([`../../PROTOCOL.md`](../../PROTOCOL.md)):
one process holds one libp2p host, reads JSON requests on standard input,
writes responses and events on standard output and logs on standard error.

## Build and test

```sh
./build.sh                       # writes ${NETBENCH_BIN:-../../bin}/peer-libp2p
go test -v -run TestPeer .       # about 25 s; -short skips the 256-connection case
PEER_TEST_LOGS=1 go test -v .    # also prints each process's standard error
```

The module requires Go 1.26.6 (`go.mod`); an older `go` command switches to
that toolchain when `GOTOOLCHAIN=auto`. The first build downloads the pinned
modules, so `GOPROXY` must reach a module proxy unless the module cache
already holds them. The stripped linux/amd64 binary is 21.9 MB.

The test builds the binary into a temporary directory, starts every endpoint
as a separate process on 127.0.0.1, and stops each process it started by
`stop`, then by closing its input, and only as a last resort by its own PID.

## Versions

| Component | Version |
|---|---|
| go-libp2p | v0.52.0 |
| quic-go | v0.64.1 |
| go-yamux | v5.1.0 |
| go-multiaddr | v0.16.1 |
| Go | 1.26.6 |

## Stack configuration

| Aspect | Configuration |
|---|---|
| Identity | Ed25519. `key_seed` (64 hexadecimal digits) is the RFC 8032 seed; without it the key is random. |
| Transports | QUIC v1 and TCP, both listening on `listen_ip` and `port`. WebSocket, WebTransport and WebRTC are not linked. |
| Security | QUIC: TLS 1.3 (built in). TCP and relayed connections: Noise offered first, TLS 1.3 second (`opts.security` reverses the order). |
| Multiplexing | QUIC streams; yamux on TCP and on relayed connections. |
| Stream protocol | One protocol ID, `/anet-bench/1.0.0`; the first byte of each stream selects E, S or H. |
| Dialling | libp2p's default ranker: QUIC first, TCP 30 ms later on private addresses (250 ms on public ones). |
| Limits | Resource manager with infinite limits and no connection manager, so neither the auto-scaled stream and connection limits nor the 160/192 connection trimming apply. |
| Discovery | None. No DHT, mDNS, rendezvous or NAT port mapping. Addresses travel only in `addr`. |
| Other services | Identify and ping (libp2p defaults). The AutoNAT v1 client is a libp2p default, but no host here runs the v1 server, so it stays idle. AutoNAT v2 only with `opts.autonat_v2`. Prometheus metrics are disabled. |

### Role `peer`

- Hole punching (DCUtR) is enabled on every peer, with or without `relay`:
  the side that accepts a relayed connection starts the upgrade, and the side
  that dialled must run DCUtR to take part.
- With `relay`, the peer connects to the relay and takes a Circuit Relay v2
  reservation (a static relay) before `start` answers, and keeps it: the slot
  is refreshed at half its lifetime and at once when the connection to the
  relay closes. Its `addr` then holds one circuit address per relay address.
- With `direct: true` (the default) `addr` also lists the host's own socket
  addresses; with `direct: false` only the circuit addresses (or a bare
  `/p2p/<id>` when there is no relay).

### Role `relay`

A host running the Circuit Relay v2 service with these resources:

| Resource | libp2p default | Bench relay |
|---|---|---|
| Data per circuit, each direction | 128 KiB | 1 TiB |
| Circuit duration | 2 min | 24 h |
| Reservations in all, per IP, per ASN | 128, 8, 32 | 4096 each |
| Open circuits per peer | 16 | 1024 |
| Reservation lifetime | 1 h | 1 h |
| Copy buffer per circuit and direction | 2048 B | 2048 B (`opts.relay_buffer` to change) |

The limits stay finite on purpose: the relay still announces them, so relayed
connections are marked *Limited*, as a production hub's would be, and the bench
streams opt in to limited connections (`network.WithAllowLimitedConn`). The
relay also runs identify, which reports to each peer the address it observes;
DCUtR uses that address. The relay service starts only on a host that
considers itself public, so the relay sets `ForceReachabilityPublic`. No ACL
is configured.

## Protocol mapping

| Request | Implementation |
|---|---|
| `start` | Result `peer_id`, `addr`; for role `peer` also `dcutr`: whether the hole punching service is active when `start` answers (see below). |
| `addr` | Multiaddrs separated by commas, each ending in `/p2p/<peer id>`; a circuit address is `<relay multiaddr>/p2p/<relay id>/p2p-circuit/p2p/<peer id>`. A relay's `addr` lists its QUIC and TCP multiaddrs. |
| `dial` | With `fresh` (default), every connection to the peer is closed, its dial back-off cleared and its peerstore addresses replaced by those of `addr`. Then `host.Connect` (transport, security and muxer handshakes, and identify, which `Connect` waits for) and one empty E exchange. `ms` runs to the end of that exchange; the additional key `connect_ms` gives the `Connect` part. |
| `path` | `direct` when any non-relayed connection to the peer is open (libp2p then prefers it for new streams), `relay` when only relayed ones are, `unknown` when none is. A connection is relayed when it is *Limited* or its remote address contains `/p2p-circuit`. `rtt_ms` is quic-go's smoothed RTT for QUIC, yamux's keep-alive RTT for TCP and relayed connections, or null. |
| `wait_direct` | Waits on connection events (and polls every 250 ms) until a direct connection to the peer exists. If one exists already, `ms` is the time since the dial request. Emits a `path` event when the path changes. |
| `rtt` | One E stream. An empty frame is exchanged first and not counted, because libp2p sends the protocol negotiation with the first write; then `count` frames of `size` bytes, each sample from write to full echo. |
| `send` | One S stream; `ms` runs from writing the 9-byte header to reading the receiver's count. |
| `hold` | Opens `streams` H streams, writes the selector byte on each, then completes one empty E exchange. If no further stream can be opened within 10 s, it answers `open` with the number opened and a `note`. |
| `close` | Resets the held streams and closes every connection to the peer, so every handle on that peer is closed. |
| `stats` | `rss_kb` from `VmRSS` in `/proc/self/status` (null where that file does not exist); `conns` counts all connections, including the one to the relay; `streams` counts all open streams, including libp2p's own while open (identify, DCUtR, relay hop and stop streams; on a relay each circuit counts as its two streams); `wire` as below. |

### `wire`

`wire` counts the bytes the process wrote to and read from its own sockets:
the TCP payload of every TCP connection (counted below the security
handshake through a wrapper around the transport upgrader) and the UDP payload
of every datagram on the QUIC sockets (counted through
`quicreuse.OverrideListenUDP`, with a wrapper that keeps quic-go's batched
reads, GSO and ECN). It therefore includes QUIC packet headers, TLS and Noise
records, yamux frames, identify, keep-alives and relayed traffic (which
travels inside the connection to the relay), and excludes IP, UDP and TCP
headers, TCP acknowledgements and retransmissions. Measured overhead over the
payload of a 100 MiB transfer on loopback: 2.4 to 2.7 % on QUIC, 0.16 % on TCP.

### Stack options (`opts`)

| Key | Default | Effect |
|---|---|---|
| `transports` | `["quic", "tcp"]` | Listen on and dial only these. |
| `security` | `"noise"` | Handshake offered first on TCP and relayed connections: `"noise"` or `"tls"`. |
| `holepunch` | `true` | DCUtR on role `peer`. |
| `public_cidrs` | none | IP ranges this process treats as public (see below). |
| `autonat_v2` | `false` | Runs the AutoNAT v2 client and server. |
| `relay_buffer` | 2048 | Relay copy buffer in bytes (role `relay`). |
| `conn_rate_limit` | `false` | Keep go-libp2p's default limit on new connections per IP address (0.2 per second per IPv4 address after a burst; loopback exempt). Off by default, because the `connect` scenario dials one peer many times in quick succession and the limit refuses those dials with "rate limit exceeded". A relay serving many agents behind one NAT meets the same limit. |

## Hole punching and public addresses

go-libp2p's DCUtR works only with addresses that `manet.IsPublicAddr`
accepts. The hole punching service activates once the host knows a public
address of its own (a public listen address, or the address a relay observed,
from a single observer), polling with a back-off from 250 ms to 5 s, and only
relayed connections accepted after that moment are upgraded. Before
upgrading, the accepting side dials the other side directly when it knows a
public address for it; only when that fails do both sides punch.

Consequences for the bench:

- Addresses in 127.0.0.0/8, RFC 1918, 100.64.0.0/10, 198.18.0.0/15 and the
  documentation ranges are not public. On the loopback interface DCUtR never
  activates and `wait_direct` times out. The netbench lab's simulated Internet,
  11.0.0.0/24, is public to libp2p, so no option is needed there.
- `start` waits up to 6 s for the service to activate whenever a public
  address is to be expected (a public listen address, or a relay at a public
  address), so that a dial right after `start` is not missed. The `dcutr` key
  reports the outcome.
- `opts.public_cidrs` removes the given ranges from go-multiaddr's private and
  unroutable tables in that process. It serves labs that use private ranges
  on their outside network. With `["127.0.0.0/8"]` on loopback the
  connection is upgraded by DCUtR's direct dial, not by a simultaneous open,
  since no NAT is in the way.

## Loopback measurements

Measured with `go test -v -run TestPeer` and short driver scripts on
2026-12-12, all endpoints on 127.0.0.1 of a shared 8-core Linux host whose
load average was 5 to 10 during the runs. Throughput in particular varies
with the load (QUIC is the more CPU-bound of the two transports); the ranges
below span every run.

| Measure | Result |
|---|---|
| `dial`, direct QUIC, median of 5 | 19.7 to 19.9 ms (single dials 9.4 to 35 ms); `connect_ms` median 18 ms |
| `dial`, direct TCP (Noise, yamux), median of 5 | 11.4 to 11.7 ms |
| `dial` through the relay, QUIC | 12 to 24 ms |
| `rtt` 64 B, P50: QUIC / TCP / relayed | 0.38 to 0.53 ms / 0.24 to 0.29 ms / 0.74 to 1.08 ms |
| `send` 100 MiB direct, QUIC | 47 to 130 MiB/s, median 78 over 22 transfers |
| `send` 100 MiB direct, TCP | 108 to 193 MiB/s, median 122 over 7 transfers |
| `send` 10 MiB through the relay | 19 to 27.5 MiB/s |
| `send` 100 MiB through the relay, buffer 2048 B / 64 KiB | 17.5 to 23 MiB/s / 25 to 35 MiB/s (not cut by the relay) |
| `wait_direct` through the relay, loopback | timeout (DCUtR inactive, no public address) |
| `wait_direct` with `public_cidrs: ["127.0.0.0/8"]` | direct after 8 to 11 ms; 87 to 94 MiB/s afterwards |
| Idle RSS after `start`: peer / relay | 21.5 to 21.9 MB / 21.9 to 22.4 MB |
| RSS per inbound QUIC connection (256 connections to one peer) | 95 kB |
| Receiver RSS holding 100 streams after a 100 MiB transfer | 29 to 32.5 MB |
| `hold` on one connection: QUIC / TCP | 256 streams at most / 300 of 300 (no cap observed) |

## Interpretations of PROTOCOL.md

- `conn` names the association with one remote peer. libp2p may hold several
  connections to a peer (relayed and, after DCUtR, direct); streams use the one
  libp2p prefers, `path` reports it, and `close` closes them all.
- `dial` always completes one empty E exchange, although libp2p connects
  eagerly, so that `ms` covers the protocol negotiation of a first stream as
  it does for lazy stacks.
- For a connection that is already direct, `wait_direct` reports the time
  since the dial request started, as the protocol states.
- `hold` answers `ok: true` with `open` below `streams` when the stack cannot
  open more; this happens on QUIC above 256 streams.
- Additional result keys: `start.dcutr`, `dial.connect_ms`, `hold.note`.
- Role `relay` ignores `relay` and `direct`.

## Limitations

- QUIC allows at most 256 concurrent streams per connection: go-libp2p fixes
  quic-go's `MaxIncomingStreams` and offers no option. Hold more with
  `opts.transports: ["tcp"]`.
- DCUtR has no port prediction; pairs behind symmetric NATs are expected to
  stay on the relay.
- `public_cidrs` changes package-level tables of go-multiaddr for the whole
  process; it is meant for lab use only.
- Identify sends a host's listen addresses, private ones included, to every
  connected peer. A `direct: false` credential carries none, but a contact
  that connects learns them; DCUtR uses them only when they are public.
- The relay has no ACL; any peer may reserve and connect through it.
- `wire` omits IP, UDP and TCP headers, TCP acknowledgements and
  retransmissions; the lab's interface counters include them.
- `rss_kb` is null outside Linux.

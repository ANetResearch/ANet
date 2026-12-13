# peer-goiroh

`peer-goiroh` is the go-iroh bench peer of ANet-Network-Bench. go-iroh
(`github.com/tmc/go-iroh`) is a pure-Go reimplementation of iroh that aims
at wire compatibility with Rust iroh; it carries its own fork of quic-go
(`internal/qng`, with QUIC multipath, QUIC address discovery and QUIC NAT
traversal) and of `crypto/tls` (raw public keys). The peer implements the
peer protocol in [`../../PROTOCOL.md`](../../PROTOCOL.md), version 1:
`peer-goiroh --stdio [--log-level info]` reads one JSON request per line on
standard input, writes responses and events on standard output, and logs on
standard error. Its behaviour follows `peers/iroh` (the Rust iroh peer)
wherever go-iroh allows, so that the two can be compared directly.

## Versions

| Component | Version |
|---|---|
| go-iroh | v0.6.1 (2026-12-05; tracks Rust iroh 1.6), pinned in `go.mod` and replaced by ANet's fork `github.com/ANetResearch/go-iroh v0.6.1-anet.2` (the transport of the anet node; the anet stack's throughput baseline B is timed with this peer), checksums in `go.sum` |
| quic-go fork (`internal/qng`, via go-iroh) | based on quic-go v0.66.0 |
| Go | 1.26.6 (`go.mod`) |
| Protocol | ANet-Network-Bench peer protocol, version 1 |

v0.6.1 is the newest go-iroh tag at the time of writing; the fork adds
ANet's patches on top of it. The measurements below were made with the
upstream v0.6.1, before the replacement. The stripped binary
is about 11 MB and contains the relay server.

## Build and test

```sh
./build.sh                          # installs ../../bin/peer-goiroh
NETBENCH_BIN=/some/dir ./build.sh   # install elsewhere
go test -count=1 -v .               # about 20 s
go test -short -count=1 .           # 32 instead of 256 inbound connections
```

The module needs the Go module proxy once to download go-iroh; on a host
whose `go env GOPROXY` is `off`, run the first build or test with
`GOPROXY=https://proxy.golang.org,direct`.

The tests start real `peer-goiroh` processes on 127.0.0.1 and drive them
through the protocol:

| Test (`peer_test.go`) | Coverage |
|---|---|
| `TestPeer/direct` | `key_seed`, direct `dial` (five fresh dials), `path`, `wait_direct`, `rtt` 100 x 64 B, `send` 100 MiB, `hold` 100 streams, `stats` and `wire` on both sides, idle traffic of one connection, `close`, `fresh` true and false |
| `TestPeer/relay` | relay process (go-iroh relay); two peers with `direct: false`; relay-first `dial`, `wait_direct`, `path` event, `send` 10 MiB; a relay-only peer (`opts.relay_only`) for relayed `rtt` and `send`; relay `stats`; requests a relay refuses |
| `TestPeer/rust_relay` | the same with `opts.relay_impl: "iroh"` (Rust iroh-relay with QAD as a child process); skipped without `../../bin/peer-iroh` |
| `TestPeer/inbound` | 256 concurrent inbound connections from in-process go-iroh endpoints, each with one echo exchange (32 with `-short`) |
| `TestPeer/protocol_errors` | requests before `start`, a second `start`, unknown ops and handles, unreachable peer, a line that is not a JSON object, exit on `stop` and at end of standard input |
| `TestAddrRoundTrip` | the `addr` formats, including peer-iroh's relay `addr` |

`PEER_TEST_LOGS=1` prints the tail of every process's standard error;
`PEER_GOIROH_IDLE_SECS=<n>` sets the idle measurement period (default 10 s).

## Endpoint configuration (`role: peer`)

- **Defaults.** go-iroh's own defaults: no address lookup (no DNS, no pkarr),
  no n0 relays, no port mapping (NAT-PMP is off unless asked for).
- **Relays.** Without `relay`: no relay. With `relay`: `relay.ModeCustom`
  holding exactly that relay, which becomes the home relay. `start` waits
  until the endpoint is connected to it (`Endpoint.Online`, at most
  `opts.online_timeout_ms`, default 10000 ms) and fails otherwise. The relay
  entry carries the relay's QAD port when its `addr` has one, so that the net
  report learns the endpoint's reflexive address over QUIC address discovery.
- **ALPN.** One ALPN, `anet-bench/1` (the same as peer-iroh). Each stream's
  first byte selects the `E`, `S` or `H` service; every connection, inbound
  or outbound, serves all three.
- **Socket.** One UDP socket on `listen_ip:port`. An IPv4 `listen_ip`,
  `0.0.0.0` included, binds IPv4 only; `opts.ipv6` with `0.0.0.0` binds one
  dual-stack `[::]` socket instead.
- **Streams.** The remote may open up to 8192 concurrent bidirectional
  streams per connection (`opts.max_streams`). Keep-alive (5 s), idle
  timeouts and every other transport parameter are go-iroh defaults.
- **Identity.** `key_seed` (64 hexadecimal digits) is the 32-byte Ed25519
  seed, as in peer-iroh, so the same seed gives the same `peer_id` in both
  peers; `peer_id` is the hexadecimal `EndpointID`.
- **Connections.** One connection per remote and one stream per exchange.
  `dial` with `fresh: true` closes the existing connection(s) to that remote
  first; `fresh: false` reuses an open one. A repeated dial to a remote the
  endpoint has met resumes the TLS session, and the first stream then
  travels as 0-RTT data (go-iroh's default; `opts.handshake_first` turns
  that off, see *Findings*).

### `addr` format

The `addr` strings are those of peer-iroh, so that the addresses and relays
of the two peers can be exchanged:

```
iroh:?id=<EndpointID>[&relay=<relay URL>][&ip=<socket address>]...
```

`ip` entries are present only when `direct` is true: the bound socket for a
specific `listen_ip`, the host's non-loopback interface addresses with the
bound port for a wildcard. With `direct: false` the address carries only the
identity and the relay; the dialler then connects through the relay, and
go-iroh's NAT traversal (QUIC multipath with QNT address advertisement and
probing) adds a direct path when it can.

### Relay trust

go-iroh verifies the relay's certificate (the relay connection and QUIC
address discovery) against the system roots and offers no option for other
roots. When the relay `addr` carries a certificate (`ca=`), `start` writes it
to a temporary directory, points `SSL_CERT_FILE` and `SSL_CERT_DIR` at it,
loads the roots at once and removes the directory. The relay's certificate
is then the only root of the process, as with peer-iroh's
`CaTlsConfig::custom_roots`. A bare `https://` relay URL is verified against
the system roots.

## Relay mode (`role: relay`)

`role: relay` serves go-iroh's embeddable relay server (`relayserver`) in
process over HTTPS on TCP `listen_ip:port`: the relay protocol (WebSocket
upgrade on `/relay`, protocol v3 enabled by the configured relay URL),
`/ping` and `/generate_204`.

- **Certificate.** A self-signed ECDSA P-256 certificate for the relay host,
  `localhost` and `127.0.0.1`, generated at each start and carried in the
  relay `addr`. The relay URL is `https://<host>:<port>/`, where `<host>` is
  `opts.relay_host`, else `listen_ip`, else `127.0.0.1` for a wildcard.
- **No QUIC address discovery.** go-iroh v0.6.1 implements the QAD client
  but no QAD server: neither `relayserver` nor `cmd/iroh-relay` serves one.
  A go-iroh relay therefore tells its clients nothing about their reflexive
  addresses, and its `addr` has no `qad` port.
- **Access.** Every endpoint is admitted. go-iroh's default per-client rate
  limit (64 MiB/s) is turned off, as on peer-iroh's relay;
  `opts.client_rate` (bytes per second) sets one.
- **`addr`.** `iroh-relay:?url=<relay URL>&ca=<certificate, DER, hexadecimal>`
  (peer-iroh's format).
- **Results.** `peer_id` is the relay URL. `stats.conns` is the number of
  open TCP connections to the relay (clients and probes); `stats.wire`
  counts the TCP payload bytes of those connections (TLS records included);
  `stats.relay` adds go-iroh's counters (clients accepted, datagrams
  forwarded and dropped). Every other request answers
  `unsupported for role relay`.
- **Rust relay (`opts.relay_impl: "iroh"`).** A diagnostic option: the relay
  role starts `peer-iroh` (from the same directory, or
  `$PEER_GOIROH_RUST_RELAY`) as a child process in its relay role, forwards
  `start` and `stats` to it, and stops it on `stop` or end of input (the
  child also receives SIGKILL if this process dies). The relay is then Rust
  iroh-relay 1.7 with QAD, and the go-iroh peers use its QAD service. It
  separates the missing QAD server from the behaviour of go-iroh's
  endpoints; it is not a pure-Go configuration.

## Requests

| Request | Implementation |
|---|---|
| `dial` | Timer from request receipt. `Endpoint.Connect` (QUIC and TLS 1.3 handshake, direct addresses and relay raced as go-iroh does), then one empty `E` exchange (open stream, send `E`, finish, wait for the remote to finish). `ms` covers both. `timeout_ms` bounds both; expiry answers `error: "timeout"`. |
| `path` | The path that go-iroh marks `Selected` in `Conn.Paths()`: an IP address is `direct`, a relay is `relay`, no selected path is `unknown`. `rtt_ms` is that path's RTT, else the connection's smoothed RTT. |
| `wait_direct` | Waits on `Conn.WatchPaths` (with a 100 ms poll as a fallback) until the selected path is direct; `ms` runs from this request. Also returns `since_dial_ms` and `already`, as peer-iroh does. |
| `path` event | A goroutine follows each dialled connection's paths and emits `{"event": "path", ...}` when the selected kind changes after `dial` has answered. |
| `rtt` | One `E` stream; the service byte first, then each sample is one write of a framed `size`-byte payload and the read of the echoed frame. |
| `send` | One `S` stream; the timer starts before the first byte (`S` and the length) is written and stops when the receiver's 8-byte count has arrived. |
| `hold` | Opens `M` streams and writes `H` on each, then completes one empty `E` exchange as a barrier; accepts `timeout_ms` (default 30000). The streams stay open until `close`. |
| `close` | Ends the held streams and closes the connection. |
| `stats` | `rss_kb` from `/proc/self/status`; `conns` and `streams` counted by the peer, both directions; `wire` as below; `socket` adds go-iroh's socket counters in datagrams (IPv4 and relay sent and received, blackholed, hole-punch attempts). |
| `stop` | Closes all connections and the endpoint (at most 2 s), answers `{}`, and exits. End of standard input does the same without an answer. |

### `wire`

go-iroh counts datagrams, not bytes, on its socket, and it binds its UDP
socket itself, so the peer cannot count socket bytes. `wire` is therefore the
sum of the QUIC packet bytes (`Conn.Stats().BytesSent` and `BytesReceived`,
all paths, retransmissions included) of every connection of the endpoint,
open or closed: UDP payload, as in peer-iroh. It excludes QAD probe
connections, the relay connection's own traffic (HTTPS, WebSocket pings) and
net report probes. It agreed with packet captures on an isolated loopback
interface, and exceeded a 100 MiB payload by 3 %. On the loopback idle
scenario, where no relay is configured, it is the traffic of the bench
connections; in the namespace lab the driver uses the interface counters
instead.

## Stack-specific options (`opts`)

| Key | Role | Default | Meaning |
|---|---|---|---|
| `relay_only` | peer | `false` | No IP transport: every packet goes through the relay (requires `relay`). |
| `qad` | peer | `true` | `false` ignores the relay's QAD port. |
| `net_report` | peer | `true` | `false` turns off go-iroh's net report (no relay latency probes, no QAD). |
| `ipv6` | peer | `false` | With `listen_ip` `0.0.0.0`, bind one dual-stack `[::]` socket. |
| `max_streams` | peer | `8192` | Concurrent bidirectional streams a remote may open on one connection. |
| `online_timeout_ms` | peer | `10000` | How long `start` waits for the relay connection. |
| `handshake_first` | peer | `false` | Wait for the full handshake before a dialled connection's first stream, so that no stream data travels as 0-RTT (a workaround; see *Findings*, item 2). |
| `relay_host` | relay | `listen_ip` | Host name or address written into the relay URL and certificate. |
| `client_rate` | relay | `0` (off) | Per-client receive rate limit of the go-iroh relay, bytes per second. |
| `relay_impl` | relay | `"go"` | `"iroh"` runs peer-iroh's Rust relay (with QAD) as a child instead. |

Unknown keys (such as the campaign's `stun`) are ignored.

## Readings of PROTOCOL.md

The readings of peer-iroh apply unchanged: `wait_direct` on a connection that
is already direct answers with the time from `dial` to the first direct path;
`dial` includes one empty `E` exchange; `hold` ends with an empty `E` round
trip; requests before `start` answer `not started` except `stats`; a line
that is not a JSON object is answered with `id: null`.

## Measurements of 2026-12-12

Measured with go-iroh v0.6.1 on the bench host (Linux 6.8, 8 cores) on the
day of the published report. Rust iroh (peer-iroh, iroh 1.7.0) was rerun in
the same session as a control; the go-libp2p values are those of the
published report (`../../published/2026-12-12/`) and of the same day's
loopback run. The result files are `results/goiroh-*.json` (not in the
repository).

```sh
O='{"stun":"11.0.0.10:3478"}'
./bin/netbench run -lab <topology> -stacks goiroh -scenarios relay -relay-runs 5 -wait 20s -relayed 10MiB -opts "$O"
./bin/netbench run -lab flat -stacks goiroh -scenarios connect,rtt,throughput,relay -warm 30 -cold 5 -rtt 100 -sizes 1MiB,100MiB -relay-runs 3 -wait 20s -opts "$O"
./bin/netbench run -lab loss1 -stacks goiroh -scenarios connect,rtt,throughput -warm 30 -cold 5 -rtt 100 -sizes 10MiB -opts "$O"   # 1MiB at loss20
./bin/netbench run -stacks goiroh -scenarios connect,rtt,throughput,idle,agents -warm 30 -cold 5 -rtt 100 -sizes 1MiB,100MiB -neighbors 16,64 -idle 2m
```

### NAT traversal (relay scenario, five fresh pairs, 20 s to reach a direct path)

| Topology | go-iroh, go-iroh relay | go-iroh, Rust relay (`relay_impl: "iroh"`) | Rust iroh (control) |
|---|---|---|---|
| cone-cone | 0 of 5 direct | 5 of 5, 100 ms to direct | 5 of 5, 81 ms |
| cone-sym | 0 of 5 | 0 of 5 | 0 of 5 (published) |
| sym-sym | 0 of 5 | 0 of 5 | 0 of 5 (published) |
| pub-sym | 5 of 5, 50 ms | 5 of 5, 50 ms | 5 of 5, 81 ms |
| First relayed connection (dial P50) | 172–176 ms | 170–171 ms | 175–176 ms |
| 10 MiB, relayed (cone-sym) / direct (pub-sym) | 93 / 217 Mbit/s | 89 / 215 Mbit/s | 61 (published) / 126 Mbit/s |

### Latency, throughput and loss (two public peers, 20 ms per uplink)

| Measurement | go-iroh | Rust iroh | go-libp2p |
|---|---|---|---|
| Connect, warm / cold P50 (flat) | 86 / 91 ms | 85 / 91 ms (published) | 128 / 138 ms (published) |
| RTT P50 / P99 (flat) | 40.7 / 41.3 ms | 40.6 / 46.6 ms (published) | 41.0 / 45.2 ms (published) |
| 1 MiB / 100 MiB (flat) | 30 / 441 Mbit/s | 24 / 222 Mbit/s (published) | 37 / 245 Mbit/s (published) |
| 10 MiB at 1 % loss, median of five same-day rounds (range) | 16.2 (6.9–142) Mbit/s | 10.7 (6.8–46) Mbit/s | 8.3 (6.7–65) Mbit/s |
| RTT P99 at 1 % loss, median of five rounds (range) | 81 (43–109) ms | 151 (45–153) ms | 108 (44–111) ms |
| 10 MiB at 5 % loss; 1 MiB at 20 % loss (one run) | 2.8; 0.64 Mbit/s | 1.6; 0.55 Mbit/s (published) | 3.3; 1.2 Mbit/s (published) |

A single 10 MiB transfer at 1 % loss varies by an order of magnitude from run
to run for all three stacks; the published single values (iroh 91.5, go-libp2p
21.4 Mbit/s) lie inside the ranges above.

### Loopback

| Measurement | go-iroh | Rust iroh | go-libp2p |
|---|---|---|---|
| Connect, warm / cold P50 | 4.8 / 11.2 ms | 3.8 / 7.0 ms | 9.4 / 18.1 ms |
| RTT P50 / P99 | 0.29 / 0.47 ms | 0.30 / 0.87 ms | 0.36 / 0.90 ms |
| 100 MiB | 1737 Mbit/s | 1247 Mbit/s | 1373 Mbit/s |
| RSS per idle neighbour, 16 / 64 neighbours | 471 / 233 KiB | 242 / 143 KiB | 427 / 196 KiB |
| Idle traffic per connection, bench window of 2 min | 226 KiB/h | 79–80 KiB/h | 113–143 KiB/h |
| Device RSS, 100 agents: one endpoint / 100 endpoints | 13.9 / 1359 MiB | 16.8 / 1674 MiB | 24.0 / 2362 MiB |

The go-iroh idle figure includes path MTU discovery: about 5 s after a
connection is established, go-iroh sends four probes of 1366 to 1441 bytes
(about 5.8 KB in all), which fall into the bench's window. In steady state
an idle connection carries one PING and one ACK every 5 s, about 40 KiB/h of
UDP payload in both directions (packet capture on an isolated loopback). In
the namespace lab, counted on the interface with 16 neighbours over 60 s,
go-iroh used 467 KiB/h and Rust iroh 534 KiB/h per connection (headers and
the link's background traffic included).

## Findings

1. **No QUIC address discovery in go-iroh's relay.** go-iroh v0.6.1 has the
   QAD client but no QAD server. With its own relay, an endpoint's net report
   has `udp_v4=false` and no reflexive address, so the only NAT traversal
   candidate it advertises is its private address. A capture behind the
   cone NAT showed nine 1200-byte probes from 192.168.2.2 to the other
   peer's private address 192.168.1.2 and nothing on the router's public
   side. Two cone NATs are therefore never traversed (0 of 5), where Rust
   iroh succeeds (5 of 5). Given a relay with QAD (Rust iroh-relay through
   `opts.relay_impl`), the same go-iroh endpoints learned their mapped
   addresses and reached a direct path in 5 of 5 runs after 100 ms. With one
   public side (pub-sym) the dialler reaches the public candidate without
   QAD, and go-iroh switched to the direct path in 50 ms. go-iroh's QUIC fork
   already implements sending observed-address reports; a QAD listener next
   to its relay server is what is missing.
2. **A lost 0-RTT packet is never retransmitted.** go-iroh resumes sessions
   with 0-RTT on every repeated dial to a peer it has met, and a stream opened
   at once travels in the 0-RTT packet. When that packet is lost, go-iroh's
   QUIC fork never declares it lost: in the traces of a stalled dial at 5 %
   loss, the server acknowledged packets 5 onwards but never packet 2 (the
   0-RTT packet carrying the stream), the client logged no loss and never sent the
   stream data again (only keep-alive PINGs followed), and the stream stalled
   until the 15 s dial timeout. In the connect scenario one warm dial in 5 to
   17 failed this way at 1 %, 5 % and 20 % loss, so the scenario has no
   result under loss with go-iroh's defaults. `opts.handshake_first`, which
   waits for the handshake before the first stream, removed every failure
   (30 of 30 warm dials at each loss level; P50 86, 86 and 289 ms) at no cost
   in latency, because go-iroh's accepting side answers a stream only after
   the handshake anyway (warm P50 86 ms without loss either way).
3. **Go↔Go upgrade is fast.** Relay-first connections moved to the direct
   path 50 ms after the dial answered on a 40 ms path (Rust iroh: 81 ms), and
   in 49–50 ms on loopback.

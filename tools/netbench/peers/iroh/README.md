# peer-iroh

`peer-iroh` is the iroh bench peer of ANet-Network-Bench. It implements the
peer protocol in [`../../PROTOCOL.md`](../../PROTOCOL.md), version 1:
`peer-iroh --stdio [--log-level info]` reads one JSON request per line on
standard input, writes responses and events on standard output, and logs on
standard error.

## Versions

| Component | Version |
|---|---|
| iroh | 1.7.0 (`~1.7.0` in `Cargo.toml`, exact release fixed by `Cargo.lock`) |
| iroh-relay | 1.7.0, feature `server` (in-process relay for `role: relay`) |
| noq (n0's QUIC stack, via iroh) | 1.7.0 |
| Rust | 1.99.1, edition 2024 |
| Protocol | ANet-Network-Bench peer protocol, version 1 |

The release binary is about 18.8 MB (stripped; it contains the relay server).

## Build and test

```sh
./build.sh                                   # release build, installs ../../bin/peer-iroh
NETBENCH_BIN=/some/dir ./build.sh            # install elsewhere
CARGO_TARGET_DIR=/some/target ./build.sh     # build output outside the source tree
```

`build.sh` is POSIX `sh`, builds with `--locked`, honours `CARGO_TARGET_DIR`
(default `./target`, ignored by `.gitignore`) and adds `~/.cargo/bin` to
`PATH` when `cargo` is not found.

The tests start real `peer-iroh` processes on 127.0.0.1 and drive them
through the protocol:

```sh
cargo test --release -- --nocapture --test-threads=1
```

| Test (`tests/loopback.rs`) | Coverage |
|---|---|
| `direct_pair` | `key_seed`, direct `dial`, `path`, `wait_direct`, `rtt` 100 x 64 B, `send` 100 MiB, `hold` 100 streams, `stats` on both sides, idle traffic of one connection, `close`, `fresh` true and false |
| `relay_pair` | relay process; two peers with `direct: false`; relay-first `dial`, `wait_direct`, `send` 10 MiB; a second relay-first dial; a relay-only peer (`opts.relay_only`) for relayed throughput; relay `stats` |
| `fan_in_256` | 256 concurrent inbound connections on one endpoint, each with one echo exchange |
| `protocol_errors_and_exit` | requests before `start`, unknown ops, unreachable peer, exit on `stop` and on end of standard input |

`PEER_IROH_TEST_LOGS=<dir>` keeps each process's standard error;
`PEER_IROH_IDLE_SECS=<n>` sets the idle measurement period (default 10 s).

## Endpoint configuration (`role: peer`)

- **Preset.** `presets::Minimal`: only the crypto provider. No address lookup
  service, no n0 DNS, no pkarr publishing, no n0 relays. `presets::N0` is never
  used.
- **Relays.** Without `relay`: `RelayMode::Disabled`. With `relay`:
  `RelayMode::Custom` holding exactly that relay, which therefore becomes the
  home relay. `start` waits until the endpoint is connected to it
  (`Endpoint::online`, at most `opts.online_timeout_ms`, default 10000 ms) and
  fails otherwise.
- **ALPN.** One ALPN, `anet-bench/1`. Each stream's first byte selects the
  `E`, `S` or `H` service. Every connection, inbound or outbound, serves all
  three services.
- **Sockets.** Exactly one UDP socket on `listen_ip:port` (the builder's
  default IPv4 and IPv6 wildcard sockets are removed). An IPv4 wildcard
  `listen_ip` binds IPv4 only unless `opts.ipv6` is true.
- **Port mapping.** UPnP, NAT-PMP and PCP probing is disabled unless
  `opts.portmapper` is true, so a lab or shared host sees no gateway probes.
- **Streams.** The remote may open up to 8192 concurrent bidirectional
  streams per connection (`opts.max_streams`). All other transport parameters
  are iroh 1.7 defaults.
- **Identity.** `key_seed` (64 hexadecimal digits) is used directly as the
  32-byte Ed25519 secret key; `peer_id` is the hexadecimal `EndpointId`.
- **Connections.** One connection per remote and one stream per exchange.
  `dial` with `fresh: true` closes the existing connection(s) to that remote
  first; `fresh: false` reuses an open one.

### `addr` format

```
iroh:?id=<EndpointId>[&relay=<relay URL>][&ip=<socket address>]...
```

Values are form-urlencoded. `relay` is present when the peer has a relay;
`ip` entries are present only when `direct` is true. With a specific
`listen_ip` the bound socket is listed; with a wildcard `listen_ip` the
interface addresses that iroh reports are listed (loopback is not among them,
so loopback scenarios should pass `listen_ip: "127.0.0.1"`), plus the QAD
reflexive address when a relay is used.

With `direct: false` the address carries only the identity and the relay. The
dialler then connects relay-first, and iroh's own NAT traversal (QUIC
multipath with `REACH_OUT`/`ADD_ADDRESS` frames and simultaneous probing)
adds direct paths when it can.

## Relay mode (`role: relay`)

`role: relay` runs the iroh-relay server in-process:

| Service | Socket |
|---|---|
| Relay protocol (HTTPS, WebSocket upgrade on `/relay`, protocol v3 enabled) and `/ping` | TCP `listen_ip:port` |
| QUIC address discovery (QAD) | UDP `listen_ip:port` when free, otherwise any UDP port (`opts.qad_port` overrides) |
| Plain HTTP (captive-portal probe) | TCP `listen_ip:<any>` |

- **Certificates.** At each start the relay generates a self-signed ECDSA
  certificate (rcgen) for the relay host, `localhost` and `127.0.0.1`. The
  certificate travels in the relay `addr`, and a peer given that `addr` trusts
  it as its only root (`CaTlsConfig::custom_roots`). No certificate files,
  system trust stores or development HTTP mode are involved; QAD requires TLS
  and works.
- **Relay host.** The relay URL is `https://<host>:<port>/`, where `<host>` is
  `opts.relay_host`, else `listen_ip`, else `127.0.0.1` for a wildcard
  `listen_ip`. In network namespaces, pass the relay's lab address as
  `listen_ip` (or `opts.relay_host`) so that peers can reach the URL.
- **Access.** Every endpoint is admitted; no rate limits are configured.
- **`addr`.** `iroh-relay:?url=<relay URL>&qad=<UDP port>&ca=<certificate, DER, hexadecimal>`.
  A bare `https://` URL is also accepted as `relay`; it is then verified
  against the compiled-in web PKI roots.
- **Results.** `peer_id` is the relay URL. `stats.conns` is the number of
  connected relay clients; `stats.streams` is 0; `stats.wire` counts datagram
  payload bytes relayed (`tx` to clients, `rx` from clients). All other
  requests answer `unsupported for role relay`.

## Requests

| Request | Implementation |
|---|---|
| `dial` | Timer from request receipt. `Endpoint::connect` (QUIC and TLS 1.3 handshake on every known path), then one empty `E` exchange (open stream, send `E`, finish, wait for the remote to finish). `ms` covers both. `timeout_ms` bounds both; expiry answers `error: "timeout"`. |
| `path` | The path that `Connection::paths()` marks as selected, that is, the path iroh's path selector (`BiasedRttPathSelector`) uses for application data: an IP transport address is `direct`, a relay transport address is `relay`, no selected path is `unknown`. `rtt_ms` is that path's RTT estimate. |
| `wait_direct` | Waits on `Connection::paths_stream()` until the selected path is an IP path. `ms` runs from this request. |
| `path` event | A task follows each dialled connection's path list and emits `{"event": "path", ...}` when the selected kind changes after `dial` has answered. |
| `rtt` | One `E` stream; each sample is one write of a framed `size`-byte payload and the read of the echoed frame. |
| `send` | One `S` stream; the timer starts before the first byte (`S` and the length) is written and stops when the receiver's 8-byte count has arrived. Payload chunks are written without copying. |
| `hold` | Opens `M` bidirectional streams and writes `H` on each, then completes one empty `E` exchange as a barrier. The streams stay open until `close`. |
| `close` | Ends the held streams and closes the connection (`CONNECTION_CLOSE`). |
| `stats` | See below. |
| `stop` | Closes all connections and the endpoint (at most 2 s), answers `{}`, and exits. End of standard input does the same without an answer. |

### `stats`

- `rss_kb`: `VmRSS` from `/proc/self/status`; `null` where that file does not exist.
- `conns`: open QUIC connections in both directions, counted from handshake to close.
- `streams`: open streams in both directions: held `H` streams, inbound
  service streams, and `E` or `S` exchanges in progress.
- `wire`: iroh's endpoint socket metrics, cumulative since `start`:
  `tx = send_ipv4 + send_ipv6 + send_relay`,
  `rx = recv_data_ipv4 + recv_data_ipv6 + recv_data_relay`. For UDP these are
  the UDP payload bytes (QUIC packets) handed to and received from the
  sockets, without IP and UDP headers. For the relay they are the QUIC
  datagram bytes carried over the relay connection, without relay framing,
  WebSocket, TLS or TCP overhead. QAD probe connections share the socket and
  are included; relay HTTPS latency probes and relay keep-alive pings are not.

## Stack-specific options (`opts`)

| Key | Role | Default | Meaning |
|---|---|---|---|
| `relay_only` | peer | `false` | No IP transport: every packet goes through the relay (requires `relay`). Used to measure relayed throughput. |
| `qad` | peer | `true` | `false` ignores the relay's QAD service (no reflexive address from the relay, no periodic QAD connections). |
| `ipv6` | peer | `false` | With an IPv4 wildcard `listen_ip`, also bind `[::]`. |
| `portmapper` | peer | `false` | Enable UPnP, NAT-PMP and PCP port mapping. |
| `max_streams` | peer | `8192` | Concurrent bidirectional streams a remote may open on one connection. |
| `online_timeout_ms` | peer | `10000` | How long `start` waits for the relay connection. |
| `relay_host` | relay | `listen_ip` | Host name or address written into the relay URL and certificate. |
| `qad_port` | relay | `port` | UDP port of the QAD service. |

Environment: `RUST_LOG` overrides the log filter (default
`warn,peer_iroh=<--log-level>`); `PEER_IROH_WORKERS` sets the number of Tokio
worker threads (default: one per CPU; no measurable effect on idle RSS).

## Loopback measurements

Measured on 2026-12-12 with `cargo test --release` on 127.0.0.1 (Linux 6.8
x86_64, 8 cores, shared host with a load average of up to about 10 from other
work), five runs; ranges are min–max. All values are from the peer's own
monotonic clock. Throughput varied with the host load.

| Measurement | Result |
|---|---|
| `dial`, direct address (handshake plus empty `E` exchange) | 7.4–9.5 ms; a repeated dial to the same peer 3.7–5.1 ms |
| `rtt` p50, 64 B, direct | 0.31–0.58 ms |
| `send` 100 MiB, direct, 64 KiB chunks | 81–153 MiB/s (0.65–1.24 s) |
| `start` with relay (bind plus relay connection) | 261–328 ms |
| `dial` with `direct: false` (via relay); path at answer | 6.1–11.3 ms; `relay` in every run |
| Time to direct path, measured from `dial` | 7.3–13.1 ms; `wait_direct` answered within 1.9 ms of its request, or at once when the switch had already happened |
| `send` 10 MiB after the switch | 109–143 MiB/s |
| Relayed only (`opts.relay_only`): `dial`, `rtt` p50, `send` 10 MiB | 7.7–17.1 ms; 0.74–1.18 ms; 14.5–18.5 MiB/s |
| Idle RSS (`rss_kb`), peer without relay | 15208–15348 |
| Idle RSS (`rss_kb`), peer connected to a relay | 18900–19076 |
| Idle RSS (`rss_kb`), relay; after the relay test | 10316–10712; 14296–14676 |
| 256 concurrent inbound connections, each with one echo | all done in 448–561 ms; 120–122 KiB RSS per connection on the accepting peer |
| `hold` 100 streams on one connection (150 in a manual run) | succeeded; both sides report `streams: 100` |

## Limitations and observed behaviour

- **Idle keep-alive.** iroh 1.7 sends a QUIC PING every 5 s on every path of a
  connection; the interval cannot be lengthened above 5 s, a direct path idles
  out after 15 s, a relay path and a connection after 30 s. When a relay is configured, the relay
  path stays open beside the direct path as a backup and is kept alive as well.
  The relay connection itself is pinged every 15 s (TCP, not in `wire`), and
  the endpoint repeats QAD every 20–26 s with a new QUIC connection and a full
  handshake. Measured on loopback (`wire`, UDP payload only):
  - idle direct connection without relay: 24–52 KB/h sent per peer;
  - idle endpoint with relay and QAD, no connection: about 610 KB/h sent and
    310–500 KB/h received, almost all QAD handshakes; with `opts.qad: false`
    the `wire` counters stay at zero;
  - idle connection with relay and direct paths (one 30 s window): about
    690 KB/h sent per peer, of which about 43 KB/h is relay-path keep-alive.
- **Repeated dials reuse remote state.** iroh keeps per-remote path state
  across connections. After a first connection found a direct path, a later
  relay-first `dial` to the same peer starts direct (observed: `path: direct`
  at the answer, 4.0–5.0 ms). Time-to-direct measurements need fresh processes.
- **Relay trust.** A peer trusts only the certificate of its own `relay`. It
  cannot use a different relay named in a remote's `addr`, nor any relay when
  it was started without `relay`; it then reaches the remote only through
  direct addresses.
- **Relay URLs.** iroh derives the relay TLS server name from the URL host;
  IPv6 literal relay URLs are untested. Use an IPv4 address or a host name.
- **Captive-portal probe.** iroh's first network report requests
  `http://<relay host>:80/generate_204`. Nothing listens there (the relay's
  plain HTTP port is ephemeral); the probe fails harmlessly.
- **Relay queueing.** Under a relayed bulk transfer the relay drops datagrams
  when a recipient's queue is full (relay `wire.rx` exceeded `wire.tx` by up to
  0.5 MB per 10 MiB); QUIC recovers by retransmission.
- **No NAT on loopback.** Every measurement above is on one host; the
  relay-to-direct switch on loopback says nothing about NAT traversal success.
  Hole punching behind NAT uses QAD reflexive addresses and the candidates of
  both peers; iroh has no port prediction for symmetric NATs.
- **Single-stream throughput.** `send` uses one stream with iroh's default
  flow-control windows; no tuning is applied.

## Readings of PROTOCOL.md

The protocol is implemented as written. Where it leaves room, this peer reads
it as follows.

1. **`wait_direct` on a connection that is already direct** answers at once
   with the time from the `dial` request to the moment the connection first
   selected a direct path (not the time from `dial` until the `wait_direct`
   request). Every `wait_direct` result also carries `since_dial_ms` (time
   from `dial` to the direct path) and `already` (whether the switch preceded
   the request); drivers that do not know these fields can ignore them.
2. **`dial`** includes one empty `E` exchange although iroh connects eagerly,
   so that `ms` always means "a stream has carried an exchange".
3. **`hold`** completes one empty `E` round trip after writing `H` on every
   stream and accepts an optional `timeout_ms` (default 30000 ms).
4. **`wire`** is counted at the QUIC datagram level as described above, not
   at the IP level; the driver's interface counters include IP, UDP, TCP, TLS
   and relay framing overhead.
5. **Requests before `start`** answer `ok: false` (`not started`), except
   `stats`, which reports the process with `conns: 0` and `wire: null`. A line
   that is not a JSON object is answered with `id: null`.

# EasyTier bench peer

`peer-easytier` is the EasyTier adapter of ANet-Network-Bench. It implements
the peer protocol of [`../../PROTOCOL.md`](../../PROTOCOL.md) (version 1)
for [EasyTier](https://github.com/EasyTier/EasyTier), a VPN-style mesh
written in Rust that is measured here mainly for its NAT traversal in China.

The adapter does not link EasyTier. Each bench peer process starts one
`easytier-core` child without a TUN device, serves the E, S and H stream
services on a loopback port that `easytier-core` exposes on the node's
virtual IPv4 address, and reaches other peers through the SOCKS5 server of
its own `easytier-core`. Path, latency and traffic figures come from
`easytier-cli`.

## Versions

| Component | Version |
|---|---|
| EasyTier | v2.7.1 (`easytier-core 2.7.1-0d9c52b1-20261115`), the newest version tag on 2026-12-12. GitHub lists it as a pre-release; the newest full release is v2.6.4. |
| Release archive | `easytier-linux-x86_64-v2.7.1.zip`, SHA-256 `8dc4f857…d5ec7a9a` (full value in `build.sh`) |
| Packing | The release binaries are UPX-packed. `build.sh` unpacks them with UPX 5.3.0 and checks the SHA-256 of the unpacked files. |
| Adapter | Go 1.26.6, standard library only; module `github.com/ANetResearch/ANet/tools/netbench/peers/easytier` |

## Building

```sh
tools/netbench/peers/easytier/build.sh
```

The script builds the adapter and fetches the pinned release into
`${NETBENCH_BIN:-tools/netbench/bin}`:

| File | Size | Source |
|---|---|---|
| `peer-easytier` | 3.4 MB | this directory |
| `easytier-core` | 27.3 MB unpacked (7.5 MB packed) | release archive |
| `easytier-cli` | 7.9 MB unpacked (2.4 MB packed) | release archive |
| `easytier.version` | | version, archive hash, packing |

A second run reuses the fetched binaries when the stamp matches. When `upx`
is not on `PATH`, the script fetches the pinned UPX release (0.7 MB,
SHA-256 checked) into a temporary directory and deletes it afterwards.
`NETBENCH_UPX=keep` leaves the binaries packed, and `NETBENCH_FETCH=0`
builds the adapter only. The pinned release is for Linux x86_64; on other
hosts, `EASYTIER_CORE` and `EASYTIER_CLI` name a local build. Build output is
never committed.

Packed binaries work but cost time and memory. On this host each start took
1.4–3.6 s instead of 0.1–0.2 s, each `easytier-cli` call took about 0.5 s
instead of 10–70 ms, and a peer's RSS after a dial was 38 MB instead of
31 MB. Path polling and `stats` slow down accordingly.

The adapter finds the EasyTier programs through `EASYTIER_CORE` and
`EASYTIER_CLI`, then next to its own executable, then on `PATH`.

## Mode

- **Secure mode** (`--secure-mode true`) is the default. Links use
  `Noise_XX_25519_ChaChaPoly_SHA256` hop by hop and `Noise_IK` end to end
  through a shared node, and each node has its own X25519 static key,
  derived here from `key_seed`. Legacy mode derives one static AES key for
  the whole network from the secret with SipHash, without forward secrecy,
  and is not what ANet would deploy. `opts.secure: false` selects legacy
  mode. The relay and the peers must use the same mode, because a
  secure-mode node cannot join a legacy shared node.
- **No TUN** (`--no-tun`): no root and no network configuration.
- **STUN off** unless `opts.stun` enables it, so that no run contacts public
  servers by default. **UPnP/NAT-PMP off** unless `opts.upnp` is true.
  `--bind-device false`, because loopback connections time out otherwise.

## How bench peers form one network

- **Relay** (`role: relay`). One `easytier-core` acts as a public shared
  node, as EasyTier's community servers and an ANet hub would. It runs its
  own network (`opts.relay_network`, default `netbench-relay`) with a secret
  derived from its seed that no other process holds. It listens on UDP and
  TCP at `listen_ip:port`, and its `addr` lists those listener URLs, for
  example `udp://127.0.0.1:22010,tcp://127.0.0.1:22010`. Private mode is
  off, so members of any network can join through it. With
  `opts.relay_member: true` the relay joins the bench network instead, as a
  member without a virtual address.
- **Peer** (`role: peer`). One `easytier-core` joins the network
  `opts.network` (default `netbench`) with the secret `opts.secret`. The
  default secret is a public function of the network name and is fit only
  for a lab. Both secrets reach the child through `ET_NETWORK_SECRET` and
  `ET_LOCAL_PRIVATE_KEY`, never on its command line. The peer listens on UDP
  and TCP at `listen_ip:port` (a free port when `port` is 0). With `relay`,
  it connects to the relay listener of its transport (`--peers`), and
  `start` answers once that link exists. EasyTier then synchronises routes
  through the shared node, asks each member for its address list, and runs
  its own direct connection attempts and UDP and TCP hole punching.
- **Identity.** `key_seed` determines the X25519 key, the virtual address
  and the instance name. A random seed is used when it is absent. `peer_id`
  is the base64 X25519 public key in secure mode and EasyTier's numeric peer
  ID in legacy mode. The hostname announced to other members is
  `nb-<hash of the seed>`, never the host's own name.
- **Virtual address.** `opts.vip` when given, with or without a prefix
  length. Otherwise a host address of `opts.vnet` (default `10.144.0.0/12`)
  chosen from the seed. Two seeds collide with a probability of about
  n²/2²¹ for n peers (0.5 % at 100 peers), so large runs should pass
  `opts.vip`.
- **Address.** `easytier:<virtual IPv4>:<service port>`, followed by
  `;<listener URL>,…` when `direct` is true (the default). The listener
  hosts are `opts.advertise` when given, else `listen_ip` when it names one
  address, else up to eight non-loopback IPv4 interface addresses.

## Data path

```
dialler                                              receiver
E/S/H stream ─TCP─▶ 127.0.0.1:socks ─▶ easytier-core ═══ EasyTier link(s) ═══▶ easytier-core ─TCP─▶ 127.0.0.1:service
                    (SOCKS5, smoltcp)                (direct, or via the shared node)   (no-TUN proxy, smoltcp)
```

- **Inbound.** A no-TUN node passes TCP addressed to its own virtual IP to
  the same port on 127.0.0.1. The adapter's service listener binds
  127.0.0.1 only, and the node's TCP and UDP whitelists contain only the
  service port. An empty whitelist would expose every localhost port of the
  host to every member (EasyTier `config/peers.rs`).
- **Outbound.** Every stream is one TCP connection through the SOCKS5 server
  of the dialler's own `easytier-core` (CONNECT to the target's virtual IP
  and service port). The SOCKS5 server is bound to 127.0.0.1 through a
  configuration file, because the `--socks5` flag binds every interface.
  SOCKS5 and `--port-forward` share the same user-space TCP data plane in
  EasyTier, and SOCKS5 needs no reconfiguration per target.
- **`dial`.** When the target's `addr` lists listener URLs, the dialler adds
  those of its transport as EasyTier connectors (`easytier-cli connector
  add`, in the background) and removes them on `close`. It then completes
  one empty E exchange. Right after start the route to the target may be
  missing, and `easytier-core` then leaves a CONNECT pending instead of
  refusing it. Attempts therefore overlap: a new attempt starts every
  250 ms while fewer than eight are pending, each is abandoned after 3 s,
  and the first to complete ends the dial. `ms` runs from the request to
  the completed exchange.
- **Connections.** EasyTier keeps no per-connection state at this level. A
  `conn` is a handle on the target's services, and the EasyTier links
  underneath belong to the mesh. `close` closes the handle's streams and
  connectors; an established direct link stays up. `fresh: false` reuses
  an open handle to the same target and measures a new empty exchange.
- **Stream opens.** A CONNECT that `easytier-core` refuses as unreachable
  (SOCKS5 replies 3 and 4) or as timed out (reply 6, its own 10 s connect
  deadline) is retried, up to three attempts in all, and each retry is
  logged at warn level. `hold` opens four streams at a time: with sixteen,
  some CONNECTs through the shared node stalled for the full 10 s on
  loopback; with four, none did.

## Path detection

- `easytier-cli -v -o json peer list` lists every member with its route
  and, for directly connected members, its live EasyTier connections. The
  target is found by its virtual IPv4. `path` is `direct` when the member
  has at least one live connection (`p2p` in the CLI table), `relay` when it
  is reached only through another node (`relay(n)`), and `unknown` when no
  route exists. EasyTier forwards over the lowest-cost route, so streams use
  the direct link once it exists.
- `rtt_ms` is the latency of the direct connection measured by EasyTier's
  pings, or the route's path latency when relayed. For a hop through a
  shared node in secure mode, EasyTier reports placeholder values (501 or
  1000 ms) rather than a measurement.
- A monitor refreshes the paths of all open handles every second, every
  50 ms while a `wait_direct` request is pending, and at once when
  `easytier-core` logs a peer connection change. A change produces a `path`
  event. One refresh is one `easytier-cli` call (10–70 ms on this host,
  depending on load).
- `wait_direct` answers with the time from the request to the first
  refresh that shows `direct`. A handle that is already direct answers with
  the time from its `dial` to the moment its direct path was first
  observed. When `dial` itself saw `direct`, that moment is the completed
  exchange.

## Statistics

- `rss_kb` is the sum of the adapter's VmRSS and its `easytier-core`
  child's VmRSS. The short-lived `easytier-cli` processes are not counted.
- `conns` counts the handles this peer dialled and has not closed.
  `streams` counts the open streams on them plus the inbound streams this
  peer is serving.
- `wire` sums the `tx_bytes` and `rx_bytes` counters of every live EasyTier
  connection of the node: `peer list` for members, plus `peer list-foreign`
  on a relay. They count EasyTier frames, with EasyTier headers, encryption
  overhead and control traffic, but without IP, UDP or TCP headers. A
  connection that has closed drops out of the sum. `wire` is null when the
  CLI does not answer.

## Options (`opts`)

| Key | Default | Meaning |
|---|---|---|
| `network` | `netbench` | EasyTier network name of the peers |
| `secret` | derived from `network` | network secret |
| `secure` | `true` | secure mode; `false` for legacy mode |
| `vip` | from the seed | virtual IPv4 address, optionally with a prefix length |
| `vnet` | `10.144.0.0/12` | network the seed-derived address is taken from |
| `transport` | `udp` | `udp` or `tcp`: link to the relay, connectors, `--default-protocol` |
| `stun` | none | `"default"` (EasyTier's servers, mostly in China), a server, or a list of servers; absent or `"none"` disables STUN |
| `upnp` | `false` | UPnP/NAT-PMP port mapping on the local router |
| `disable_p2p` | `false` | `--disable-p2p true` and no connectors: forces relayed paths |
| `advertise` | see above | listener hosts to publish in `addr` |
| `relay_network` | `netbench-relay` | network of the shared node |
| `relay_member` | `false` | relay joins the bench network instead of acting as a shared node |
| `extra_args` | none | further `easytier-core` arguments, for example `["--enable-quic-proxy","true"]` |
| `ready_timeout_ms` | 20000 | limit for `easytier-core` to answer and to link to the relay |

## Testing

```sh
cd tools/netbench/peers/easytier
go test ./...                          # unit tests, and the loopback test when EasyTier is present
go test -run TestLoopback -v .         # needs build.sh output (or NETBENCH_BIN, EASYTIER_CORE, EASYTIER_CLI)
```

`TestLoopback` starts the test binary three times as bench peers on
127.0.0.1: a relay and two peers. It runs the protocol twice, once with
direct addresses in `addr` and once without (`direct: false`). Each run
covers `start`, idle `stats`, `dial`, `path`, `wait_direct`, `rtt` (64 B,
100 rounds), `send` (100 MiB), `hold` (20 streams), `stats`, `close` and
`stop`, and finally checks that every `easytier-core` child has exited.

`netbench conform -stack easytier` passes all 31 checks (2026-12-12).

Results on 2026-12-12 with the final code, from five runs per mode. The
host is shared (Xeon E5-2603 v4, 8 cores at 1.7 GHz), with a one-minute
load average of 14–32 during these runs. Ranges are minimum–maximum, and
medians are in parentheses.

| Measure | With direct addresses | Without (`direct: false`) |
|---|---|---|
| Path at `dial` | relay (5 of 5) | relay (5 of 5) |
| `dial` | 3.8–6.6 ms (4.5) | 4.0–10.0 ms (5.0) |
| `wait_direct` | 659–725 ms (667); then `direct` | timeout after 10 s (5 of 5); stays `relay` |
| `rtt` 64 B, p50 / p90 | 0.66–0.75 ms (0.72) / 0.79–1.08 ms (0.99) | 0.92–1.25 ms (0.97) / 1.16–2.23 ms (1.30) |
| `send` 100 MiB | 20.5–26.1 MiB/s (21.5), 172–219 Mbit/s | 8.7–12.3 MiB/s (11.2), 73–103 Mbit/s |
| Idle RSS per peer, adapter + child | 30.9–31.6 MB (adapter 7.7–8.3, `easytier-core` 23.0–23.6) | 31.1–31.7 MB |
| Idle RSS, relay | 30.2–30.5 MB (`easytier-core` 22.6–22.7) | 30.4–30.7 MB |
| RSS of the receiver holding 20 streams | 32.9–33.4 MB | 36.6–37.4 MB |
| `start` of a peer, request to answer | 107–140 ms, including the link to the relay | 106–138 ms |

Earlier development runs on the same host, with the same data path, showed
a wider spread: 6.7–26.3 MiB/s with direct addresses and 3.5–10.5 MiB/s
relayed. They also
showed the CONNECT stalls through the shared node described under Data
path, which led to opening `hold` streams four at a time.

Without a relay, a dial to an `addr` with direct addresses took
0.79–0.82 s: EasyTier's manual connector loop runs once per second. The
`dial` figures above are small because `start` has already joined the
network. They measure the first stream over an existing mesh, not the
establishment of an EasyTier link.

On loopback, EasyTier never finds a direct path by itself. Its direct
connector skips loopback listeners outside its own tests
(`connectivity/direct/mod.rs`, the `is_loopback()` checks in
`spawn_direct_connect_tasks`), and UDP hole punching has no mapped address
without STUN. The direct path in the first column comes from the dialler's
connectors. NAT traversal itself can be measured only in a lab with real
NAT devices and `opts.stun` set.

## Readings of PROTOCOL.md

- **`dial` over a mesh.** EasyTier connects members when they join, not
  when one dials another. `dial` therefore measures the first stream over
  the existing mesh. The time to a direct link is measured by
  `wait_direct`, and the time to join by `start`.
- **`start` with `relay`** answers after the link to the relay exists, so
  that `dial` does not include joining the network.
- **`wait_direct` on a handle that is already direct** answers with the
  time from `dial` to the first observation of the direct path, not the
  time since `dial`.
- **`path: direct`** means that EasyTier holds a direct link to the target
  member. It is a property of the member, shared by every handle to it.
- **`stats.streams`** counts inbound and outbound streams; `stats.conns`
  counts dialled handles only.
- **`wire`** covers live EasyTier connections only (see Statistics).
- **The relay endpoint** serves no streams: `dial` and the stream
  operations answer `unsupported`.
- **Transient CONNECT refusals** are retried within one request and logged,
  as described under Data path.

## Limitations

- On loopback a direct path exists only through the dialler's connectors
  (see Testing). The NAT traversal techniques that motivate this stack are
  not exercised here.
- Each stream crosses two user-space TCP stacks (smoltcp at the SOCKS5
  ingress and at the receiver's no-TUN proxy) and one local TCP hop at each
  end. The figures describe this no-TUN path, not EasyTier's TUN mode.
- A dial with listener URLs adds persistent connectors. URLs that cannot be
  reached are retried by EasyTier once per second until `close`.
- The virtual network is IPv4 only. Seed-derived addresses can collide
  (see Virtual address).
- Idle traffic is about 280 kB/h per EasyTier link (earlier measurement in
  `anet-research/notes/nat-stacks.md`, section 4.7), roughly 20 times that
  of libp2p over QUIC.
- The pinned release covers Linux x86_64 only. The parent-death signal that
  stops `easytier-core` when the adapter is killed exists only on Linux;
  elsewhere only `stop` and the end of standard input stop the child.
- `opts.transport` supports `udp` and `tcp`. Other EasyTier transports need
  `extra_args`, and their URLs do not appear in `addr`.

## Trust model

EasyTier networks are trust groups, which conflicts with ANet's sealed
sender design (see `nat-stacks.md`, sections 4.6 and 7.2).

- **Members see each other.** Every member can query every other member's
  interface and public addresses and listener URLs (`GetIpList`). Route
  gossip carries each member's virtual IP, hostname, NAT type, version and
  Noise public key to all members.
- **The shared node sees membership.** The relay learns the network name,
  member peer IDs, their source addresses and byte counts, and a digest of
  the network secret, in secure mode too. Weak secrets can be brute-forced
  offline from that digest.
- **The default secret is public.** The default secret is derived from the
  network name, so anyone who knows the name can join. Lab runs that must
  keep outsiders out should pass `opts.secret`.
- **Logs.** `easytier-core` logs secret digests and keys inside debug
  structures at info level. The adapter forwards child output to standard
  error only at `--log-level debug`, and withholds every line that mentions
  a secret, digest, private key or credential. `easytier-cli node info`
  prints the configuration, including the secret and the private key. The
  adapter reads only the peer ID from it and never logs it.

## Licence

EasyTier is licensed under LGPL-3.0. `build.sh` fetches the unmodified
release for local use, and the adapter runs it as a separate process. This
repository does not distribute EasyTier binaries. Distributing the `bin`
directory would require the licence text and the corresponding source, or
a written offer for it.

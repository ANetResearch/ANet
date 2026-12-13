# ANet-Network-Bench

Measures candidate peer-to-peer stacks for ANet on equal terms: the same
scenarios, the same lab, the same driver. The method and the published
results are in `docs/topics/network-bench.rst`; this file is for running it.

The bench is a separate Go module, so that no candidate stack enters ANet's
own `go.mod` (the rule stated in `module/p2p/p2p.go`). Every stack is a
**bench peer**: a program that speaks the line protocol in
[PROTOCOL.md](PROTOCOL.md) on its standard input and output. Go stacks are
their own modules under `peers/`; Rust stacks are Cargo projects there; a
stack that only exists as a program (EasyTier) is wrapped by a small adapter.

| Stack | Directory | Kind |
|---|---|---|
| tcp | `peers/tcp` | Baseline: plain TCP, direct only, one connection per stream (the transport of today's `tools/anetpeer`) |
| libp2p | `peers/libp2p` | go-libp2p: QUIC and TCP, Circuit Relay v2, DCUtR hole punching |
| iroh | `peers/iroh` | iroh (Rust): QUIC with relay-first connections and direct-path upgrade |
| goiroh | `peers/goiroh` | go-iroh (pure-Go port of iroh): the same model in Go; its relay has no QUIC address discovery |
| ironwood | `peers/ironwood` | Ironwood overlay (the routing core of Yggdrasil), QUIC over its packet connection |
| pinecone | `peers/pinecone` | Pinecone overlay (P2P Matrix), QUIC over its packet connection |
| easytier | `peers/easytier` | EasyTier mesh (Rust program), driven through its SOCKS5 proxy, no TUN device |
| anet | `peers/anet` | ANet itself: anet daemons and an anet-hub as child processes; messages through whatever path the daemons choose (today the hub mailbox) |

## Build

```sh
cd tools/netbench
go build -o bin/netbench ./cmd/netbench
./bin/netbench build                 # every stack; or: ./bin/netbench build tcp libp2p
```

`build` runs `peers/<stack>/build.sh` with `NETBENCH_BIN` set to `bin/`.
Rust stacks need `cargo`; EasyTier's build script fetches a pinned release
and checks its SHA-256.

## Check a stack

```sh
./bin/netbench conform -stack libp2p
```

Starts peers on the loopback interface and exercises every request of the
protocol. A stack is measured only after it conforms.

## Run on the loopback interface

```sh
./bin/netbench run -stacks tcp,libp2p,iroh -scenarios connect,rtt,throughput,idle,agents,relay
./bin/netbench report results/<time>.json > /tmp/tables.rst
```

| Scenario | Measures |
|---|---|
| `connect` | Time until a new connection carries a stream: warm (endpoints that already met), cold (fresh endpoints); P50, P95, P99 |
| `rtt` | Round trip of 64-byte frames on one stream; P50, P95, P99 |
| `throughput` | One stream; 1 MiB, 100 MiB, 1 GiB by default (`-sizes 10GiB` for more) |
| `idle` | One endpoint with 16, 64 and 256 neighbours: resident memory per neighbour, keep-alive bytes per connection per hour (`-idle` window) |
| `agents` | 1, 10 and 100 logical agents on one device: one endpoint with a stream per agent, against one endpoint per agent |
| `relay` | Two endpoints that know only each other's identity and a relay: dial time, time until a direct path, transfer |
| `multihop` | Overlay stacks: a chain of 2, 4 and 8 links, round trip end to end |

## Run across NATs and lossy links

The lab is a set of network namespaces named `nb-*` with a simulated
Internet, a relay host, two public hosts and two hosts behind NAT routers.
It needs `sudo` for `ip`, `iptables` and `tc` inside those namespaces; it
never changes the host's own interfaces, routes or firewall.

```sh
./bin/netbench lab topologies
./bin/netbench lab up cone-sym
./bin/netbench run -lab cone-sym -stacks libp2p,iroh,easytier -scenarios relay,connect,rtt
./bin/netbench lab down
```

| Topology | Sides |
|---|---|
| `flat` | Two public hosts, 20 ms per uplink |
| `loss1`, `loss5`, `loss20` | As `flat`, with 1 %, 5 % or 20 % loss per uplink |
| `cone-cone` | Both hosts behind port-restricted cone NATs |
| `cone-sym` | One cone NAT, one symmetric NAT |
| `sym-sym` | Both hosts behind symmetric NATs |
| `pub-sym` | A public host and a host behind a symmetric NAT |
| `dual-cone` | Dual stack: IPv4 behind cone NATs, global IPv6 (3fff::/20) behind stateful router firewalls that admit only replies |
| `dual-sym` | Dual stack: IPv4 behind symmetric NATs, IPv6 as in `dual-cone` |
| `dual-broken` | IPv4 behind symmetric NATs; IPv6 addresses whose egress the routers drop |

`netbench lab up <topology> -rate 100mbit` shapes every uplink to the rate
in each direction (netem keeps the delay and loss, a token bucket filter
below it sets the rate, and a second one on the bridge port toward the
uplink shapes the incoming direction) and then measures it: for each side,
one TCP transfer of 16 MiB up to the relay host and one down, whose steady
rate (a least-squares fit over the last 60 % of the bytes) must lie between
85 % and 110 % of the rate, or the lab is removed again. `netbench lab check`
repeats the measurement; `netbench run` records the rate and the check in
the result's `meta`.

While a lab is up, `netbench lab flap [10s]` cuts side A's network for the
given time (every packet on its `eth0` is dropped; loopback keeps working)
and `netbench lab blackhole on|off` drops every packet between the two peer
sides, leaving the relay host reachable. The `soak` and `relay-blackhole`
scenarios use the same two operations.

The NAT routers use the kernel's MASQUERADE (a port-restricted cone) or
MASQUERADE `--random-fully` (a symmetric NAT: a new external port for every
destination). Like home routers, they drop unsolicited packets from the
Internet in their firewall. Without that rule, a peer's first hole-punching
packet leaves a connection-tracking entry on the other router that moves
the other peer's own packets to a different external port, and
simultaneous hole punching fails (`docs/topics/network-bench.rst`,
*Findings*). A STUN responder runs on the relay host at 11.0.0.10:3478
while the lab is up.

## ANet end to end

The `anet` stack (`peers/anet`) runs anet daemons and an anet-hub and
measures ANet as a whole. Besides the protocol's scenarios it has its own
(connectivity v2, section 8.3; flags in `netbench run -h`):

| Scenario | Measures |
|---|---|
| `push` | Per message: hub commit to the recipient's pipeline, request to commit, to delivery confirmation and to result; messages whose result comes late (`-messages`, `-late-replies`, `-late-reply`) |
| `idle-hub` | One idle node with 1, 4 and 16 identities: hub requests, HTTP bytes and database writes per hour, node uplink bytes (`-identities`, `-hub-idle`) |
| `failover` | Two hubs, the home hub stopped by its PID for `-outage`: when sending resumes, when mail from another hub arrives, when the returned hub serves its identities again |
| `failover-3hub` | Three hubs: the recipient's home stops, the sender's hub restarts cold, then a message |
| `failover-7h` | The home hub stays down for `-long-outage` (7 h); probes every `-probe` in both directions |
| `loss-dial` | `-dials` repeated first messages to a known peer; run on `loss1`, `loss5`, `loss20` |
| `soak` | Two nodes and a hub for `-soak` (72 h), a message each way every `-soak-every`, a network outage of side A every `-soak-change`, one hub restart |
| `relay-blackhole` | A delivery in flight when the direct path is black-holed after its relay path was retired (lab only) |
| `p2p-matrix` | `-pairs` fresh pairs with `-pair-messages` messages each: the share of messages per path |
| `peer-throughput` | The 4 MiB acceptance call of 8.4 (rev 5), `-tp-runs` times: T from the submit call to the sender's dack with the payload as a binary attachment, the bytes on the sender's link and the split of T, the base64 variant (reported only), and B, the go-iroh peer moving the envelope's size between the same places; verdict T at most 1.12 s and T - B at most 0.35 s (T - B only when B exceeds 0.77 s), judged on a direct path over links shaped to 100 Mbit/s |

```sh
cd tools/netbench
go build -o bin/netbench ./cmd/netbench
ANETHUB_SRC=/path/to/ANetHub ./bin/netbench build anet   # peer-anet, anet, anet-hub (tag netbench)
./bin/netbench build goiroh                               # the baseline B of peer-throughput
./bin/netbench conform -stack anet
NETBENCH_LAB_LOCK=/path/to/lab.lock ./campaign-anet.sh   # results/anet-*.json
python3 site/tables.py results anet
```

`campaign-anet.sh` runs each part in its own lab session of less than an
hour, holds `NETBENCH_LAB_LOCK` (when set) while the lab is up, and starts a
part only while the 1-minute load average is below 4 (`CAMPAIGN_MAX_LOAD`),
since timing measured on a busy host is not comparable.

`campaign.sh` runs the lab measurements of the published report
(`CAMPAIGN_PARTS="nat flat loss"` by default); `site/tables.py` prints the
report's tables from a directory of result files, and `site/publish.sh`
publishes the report to GitHub Pages.

## Process handling

The driver signals only processes it started, by the PID it recorded. When
it is interrupted (SIGINT or SIGTERM), it stops every peer it started
before it exits. A peer
in a namespace is started through `sudo ip netns exec … sudo -u $USER`; it is
stopped by closing its standard input, which the protocol requires to end
it, and only then, if it is still running, by signalling the recorded PID.

## Adding a stack

1. Create `peers/<name>/` with its own module or Cargo project, a `build.sh`
   that writes `$NETBENCH_BIN/peer-<name>`, and a README.
2. Implement PROTOCOL.md.
3. `./bin/netbench build <name> && ./bin/netbench conform -stack <name>`.

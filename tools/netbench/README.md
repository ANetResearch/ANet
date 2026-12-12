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

The NAT routers use the kernel's MASQUERADE (a port-restricted cone) or
MASQUERADE `--random-fully` (a symmetric NAT: a new external port for every
destination). Like home routers, they drop unsolicited packets from the
Internet in their firewall. Without that rule, a peer's first hole-punching
packet leaves a connection-tracking entry on the other router that moves
the other peer's own packets to a different external port, and
simultaneous hole punching fails (`docs/topics/network-bench.rst`,
*Findings*). A STUN responder runs on the relay host at 11.0.0.10:3478
while the lab is up.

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

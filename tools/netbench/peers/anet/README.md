# peer-anet

`peer-anet` is the bench peer of the `anet` stack: it measures ANet end to
end, the daemon and the hub as they ship, instead of a transport. It speaks
the peer protocol in [`../../PROTOCOL.md`](../../PROTOCOL.md), version 1,
including the section *Hub-based stacks*. Every exchange between two peers
is an ANet message: a capability call, sealed by the sending daemon, handed
to its outbox and carried by whatever path the daemons choose. With anet
0.3.9 and anet-hub 0.3.3 that path is the hub mailbox, fetched by the
recipient's 1 Hz poll; this is the baseline that ANet 0.4.0 (push, standby
hubs, peer links) is measured against.

## Build and test

```sh
./build.sh          # peer-anet, anet (this checkout) and anet-hub (ANETHUB_SRC, default ../ANetHub)
go test -count=1 .  # unit tests; TestRealHubPath also runs real daemons (about 30 s)
go test -short .    # unit tests only
```

`build.sh` writes `peer-anet`, `anet` and `anet-hub` into `$NETBENCH_BIN`
(default `tools/netbench/bin`); `peer-anet` looks for the other two beside
itself. Both programs are built with the tag `netbench` (connectivity v2,
8.3 and 4.3.2): from ANet 0.4.0 on it sets the node's first-redemption delay
of relay admission to 0, so that a `dial` need not wait 10 to 60 minutes,
and compiles the test federation key into the hub. anet 0.3.x and
anet-hub 0.3.x have no code under the tag. Such binaries are for the lab
only. `start` reports the tags each program was built with
(`build_tags`), and a peer whose configuration turns peer-to-peer on
refuses to start with an `anet` built without the tag. `ANETHUB_SRC=-` keeps an `anet-hub` already there. The real-binary
test reads them from `PEER_ANET_BIN` (default `../../bin`) and is skipped
when they are missing.

| Test | Coverage |
|---|---|
| `TestRealHubPath` | a real hub behind the counting front; two peers (one with two identities); `dial` with the contact exchange, `path`, `wait_direct`, `rtt`, `send`, `msg` with a late reply, `msg` with a 4 MiB binary attachment and the link's counters, `rx_log`, `hub_stats`, `hub_events`, `stats`, `node_status`; the hub stopped by its PID and started again, with a message sent while it was down delivered after its return; `close` |
| `TestProxyCountsAndLogs`, `TestProxyEventRing` | counting per route, `X-Real-IP` from the connection only, the bench routes neither forwarded nor counted, the request log and its ring, 502 while the hub is down |
| `TestBackend` | the bench capabilities, the bearer token, the receive log |
| `TestDaemonCall`, `TestCallOutEvents` | a capability call followed on the task's event stream (against a fake control API) |
| `TestAddrRoundTrip`, `TestConfig`, `TestAllowList`, `TestProtocolErrors` | addr strings, options, the configuration written for each identity, the allow list, protocol errors |
| `TestWSFrames`, `TestProxyWebSocket` | WebSocket frames counted per direction and opcode, in any chunking; an upgrade through the front counted while open and as closed afterwards |
| `TestPathOf`, `TestPeerStatus`, `TestBuildTags` | the path of a message from the identity and node counters; `anet node peer --json` against stand-ins for 0.4.0 and 0.3.x; build tags read from a program |

## Roles

**`relay`** starts `anet-hub --addr 127.0.0.1:<port> --data <dir>` and, on
`listen_ip:port`, a reverse proxy in front of it that does what nginx does
in front of a production hub (it sets `X-Real-IP`, which the hub trusts only
from loopback) and counts every request by route, with its bytes, and logs
the time each request ended. The front also serves `POST /_netbench/admit`,
which puts an AID on the hub's admission list (`anet-hub admit`), so that
bench identities register without proof of work, daily quota or probation.
`peer_id` is the hub's AID; `addr` carries the front's URL and the hub's AID.

**`peer`** needs `relay` (without it, `start` answers `needs_relay`). It
starts `opts.identities` anet daemons (default 1; anet 0.3.x runs one
daemon per identity), each with its own `HOME`, data directory, private
`XDG_RUNTIME_DIR` and control port, and registers each at the hub with
`anet hub-register`. Every identity offers four capabilities, served by
this process on a Unix socket through the daemon's service module (with a
bearer token):

| Capability | Arguments and answer |
|---|---|
| `bench.hello` | public; the caller is put on the called identity's allow list, so that the reply carries a contact credential |
| `bench.echo` | `{"data": base64}` → the same data and its byte count |
| `bench.sink` | one binary attachment (the payload of the throughput acceptance, connectivity v2, 8.4, rev 5) → `{"bytes": n, "file_bytes": n}`; published as a public capability with `allow_only` and a files admission of exactly one file of up to 64 MiB, `application/octet-stream`, since a capability call carries files only then |
| `bench.sink64` | `{"data": base64}` → `{"bytes": n}`: the same bytes in the arguments (the base64 variant, reported only) |
| `bench.note` | `{"delay_ms": n}` → an answer after `n` ms, so that the delivery confirmation can only travel the status path |

`peer_id` is the AID of the first identity; `addr` carries every identity's
AID and the home hub.

## Requests

| Request | Meaning for `anet` |
|---|---|
| `dial` | The contact exchange, once per pair of identities: the remote AID goes on the local allow list and `bench.hello` carries the first contact (a session at the sender's hub); the reply brings a contact credential. Then the timed part: one `bench.echo` message, from the request until the sending daemon holds the delivery confirmation (dack). `ms` is that time; `exchange_ms` the exchange (0 when done before); `path` the path that delivered. Optional `from`: the local identity. |
| `path` | the path that delivered the last message on the handle. With peer-to-peer configured, the node's counters from `anet node peer --json` (ANet 0.4.0, section 4.1.9) decide: `direct` when `peer-bytes-direct-*` moved, `relay` when `peer-bytes-relay-*` moved; without them `direct` when the identity's `dack-confirmed-p2p` moved; otherwise `hub` |
| `wait_direct` | `timeout` at once when no peer-to-peer path is configured |
| `rtt` | `count` messages to `bench.echo` with `size` bytes each, one after the other; each sample runs from the request until the result arrived |
| `send` | one `bench.sink` message carrying `bytes` random bytes as a binary attachment (an A2A message on `/tasks/send` with the call and a raw part); `ms` until the receiver's count arrived. 0 bytes go as empty arguments to `bench.sink64` |
| `hold` | answers `open: M`: a message path keeps no per-agent state on a connection |
| `stats` | `rss_kb`: the sum over the identities' daemons; `conns` 0 and `wire` null with anet 0.3.x (no peer connections; the driver uses the lab's interface counters); `identities`: AID, PID and RSS of each daemon |

Times come from the daemon's own event stream for the task
(`POST /tasks/events`), which reports the delivery confirmation and the
result as they happen; the peer never reads the routes that make a daemon
poll its hub out of turn (`/tasks/get`, `/thread`, `/inbox`).

## Operations of the anet stack

Used by the scenarios in `internal/bench/anet_scenarios.go`.

| Request | Role | Arguments | Result |
|---|---|---|---|
| `msg` | peer | `conn`, `cap` (`echo`, `sink`: the bytes as one binary attachment, `sink64`: the bytes base64 in the arguments, `note`), `bytes`, `delay_ms`, `wait` (`confirmed`, `completed`, `both`), `timeout_ms`, `from`, `wire_dev` (follow this interface's counters in the peer's namespace, every 2 ms: lab `eth0`) | `ix`, `t0_us`, `submit_ms`, `confirmed_ms`, `completed_ms`, `path`, `attached`, `peer_tx_bytes` (the node's peer-link bytes for the message, ANet 0.4.0), `wire` (`tx_bytes`, `rx_bytes` until the confirmation, `payload_start_ms` when 64 KiB had left, `payload_end_ms` when the payload's size had left), `confirmed_by` (`p2p`, `hub`: fetched with `/relay/status`, `implicit`: a later message of the recipient on the task), `wait_reason`, `state`; on a timeout after the message left, the same with `error` |
| `rx_log` | peer | `since_us` | the calls the backend received: `ix`, `cap`, `identity`, `caller`, `t_us`, `bytes` |
| `node_status` | peer | `identity` | the identity's `hub`, `identity` and `delivery` sections of `/status` |
| `peer_status` | peer | `identity` | `available` and `status`: the output of `anet node peer --json` (ANet 0.4.0); `available: false` with 0.3.x |
| `relay_retired` | peer | `conn`, `timeout_ms` | after the handle's first direct delivery, waits until the node's `peer-relay-retired` counter moves: `retired_ms` since that delivery (null at the limit); `available: false` and `reason` without peer status; `direct: false` when no message took the direct path |
| `hub_stats` | relay | `reset` | `requests`, `bytes_in`, `bytes_out`, `routes` (per route `n`, `in`, `out`), `clients`, `window_s`, `open`; `websocket`: live counts of the upgraded connections (the push and watch channels of 0.4.0) in the window: `open`, `upgrades`, `bytes_in`, `bytes_out`, `ping_in`, `ping_out`, `pong_in`, `pong_out`, `frames_in`, `frames_out` (`in`: from the node) |
| `hub_events` | relay | `since_us`, `route` (prefix), `limit` | the requests that ended since then: `t0_us`, `t1_us`, `route`, `status`, `client` |
| `hub_stop` | relay | `mode`: `process` (default; the front answers 502, as nginx does) or `host` (the front closes too) | the hub process is stopped by its recorded PID |
| `hub_start` | relay | | the hub is started again on the same data directory and port |
| `hub_federate` | relay | `peers`: relay `addr`s | writes `federation.json` with those hubs as delivery peers and restarts the hub |

Times named `*_us` are Unix microseconds of the wall clock, so that the
relay, the sender and the receiver, which are separate processes on one
host, can be compared; durations are milliseconds.

## Options (`opts`)

| Key | Meaning |
|---|---|
| `anet_bin`, `hub_bin` | the programs (default: beside `peer-anet`) |
| `workdir` | parent of the per-process work directory (default: the system temporary directory); removed at `stop` unless `keep` |
| `identities` | identities per peer, 1 to 64 |
| `node_config` | a JSON object merged into every identity's `config.json` (for example `{"modules": {"p2p": {...}}}`) |
| `hub_args` | further `anet-hub` arguments |
| `standby` | relay `addr`s to use as standby hubs; a 0.3.x node answers `standby: "unsupported"` in `start` and runs without |
| `layout` | `identity` (default: a daemon per identity); `node` is reserved for anet 0.4.0 |
| `name` | prefix of the identities' names at the hub |

### Configuration for ANet 0.4.0

The parts of ANet 0.4.0 plug in through these options when they land:
`layout: "node"` starts one node process with `identities` identities
(D1, `node.json` instead of one `config.json` each); `node_config` carries
`push` and `peer` (D2, D3; `peer.enabled` switches path detection to the
node's peer counters and enables `relay_retired`); `standby` becomes
`standby_hubs` (D2); `hub_args` carries the hub's push, relay and QAD
listeners (H1, H3). The front counts a push channel that reaches the hub
through it (the secondary endpoint, `/v4/push` on the API port); one on
the hub's own TLS listener is seen only in the lab's interface counters.
The scenarios do not change.

## Processes

Every child (`anet daemon`, `anet-hub`) is started with its own process
group and a parent-death signal, and is stopped by its recorded PID: the
daemons through `POST /shutdown` first, then `SIGTERM`, then `SIGKILL`. No
process is ever found or signalled by name.

# ANet-Network-Bench peer protocol, version 1

Every candidate stack is measured through the same small contract: a
**bench peer**, one executable per stack, driven by `netbench` over its
standard input and output. The driver never links a stack; a stack never
knows which scenario runs. The contract mirrors the way the daemon already
uses a peer stack (an out-of-process program behind a line protocol, see
`module/p2p/p2p.go`), without the daemon's frame v3, which carries only
`host:port` addresses.

## Process

```
bin/peer-<stack> --stdio [--log-level info]
```

- Standard input: requests, one JSON object per line.
- Standard output: responses and events, one JSON object per line, nothing else.
- Standard error: free-form logs.
- The process exits when standard input closes or after `stop`.
- One process holds one endpoint (one device key). A scenario that needs
  several endpoints starts several processes.
- The process must not fork children that outlive it. A stack that runs as a
  separate program (EasyTier) is started as a child and stopped on exit.

## Requests and responses

Request: `{"id": <int>, "op": "<name>", ...arguments}`.

Response: `{"id": <same int>, "ok": true, ...results}` or
`{"id": <same int>, "ok": false, "error": "<text>"}`.

Requests may be pipelined; responses may come back in any order. Events
carry `"event"` and no `id`.

Durations are milliseconds as floating point numbers, measured inside the
peer with a monotonic clock. Sizes are bytes.

### `start`

Creates the endpoint. Sent once, first.

| Argument | Type | Meaning |
|---|---|---|
| `role` | `"peer"` or `"relay"` | `relay` runs the stack's relay or rendezvous service instead of an ordinary endpoint. A stack without one answers `ok: false`, `error: "unsupported"`. |
| `listen_ip` | string | Address to bind (`"0.0.0.0"` when absent). |
| `port` | int | Port to bind; `0` or absent for any. A relay listens on this port. |
| `relay` | string | The `addr` a relay process returned from its own `start`; absent for none. |
| `direct` | bool | Whether the peer's `addr` lists its direct addresses (default `true`). `false` models a contact credential that carries only the relay and the identity, so that direct paths come only from the stack's own traversal. |
| `key_seed` | string | 64 hexadecimal digits; derive the identity from it when present. |
| `opts` | object | Stack-specific options (for example overlay links for Ironwood: `{"links": ["tcp://10.0.0.2:9001"]}`). Unknown keys are ignored. |

Result: `{"peer_id": "<stack identity>", "addr": "<opaque dial string>"}`.

`addr` is opaque to the driver: it is passed unchanged to another peer's
`dial`. It contains whatever the stack needs (identity, relay, direct
addresses). A relay's `addr` is what peers pass as `relay`.

### `dial`

| Argument | Type | Meaning |
|---|---|---|
| `addr` | string | Another peer's `addr`. |
| `timeout_ms` | number | Default 15000. |
| `fresh` | bool | Default `true`: open a new connection even if one to this peer exists (close the old one first). |

Result: `{"conn": "<handle>", "ms": <time until a stream can be opened>, "path": "direct" | "relay" | "overlay" | "hub" | "unknown"}`.

The time runs from the request to the moment the connection can carry a
stream; a stack that connects lazily must open and complete one empty `E`
exchange (below) before answering.

### `path`

`{"conn": "<handle>"}` → `{"path": "...", "rtt_ms": <the stack's own estimate or null>}`.

### `wait_direct`

`{"conn": "<handle>", "timeout_ms": <number>}` →
`{"ms": <time from this request until the connection uses a direct path>}`,
or `ok: false` with `error: "timeout"`. A connection that is already direct
answers at once with its time since `dial`.

### `rtt`

`{"conn": "<handle>", "size": 64, "count": 100, "interval_ms": 0}` →
`{"samples_ms": [...]}`. One `E` stream; `count` round trips of `size` bytes.

### `send`

`{"conn": "<handle>", "bytes": <N>, "chunk": 65536}` →
`{"ms": <first byte written until the receiver's count arrives>, "bytes": <count the receiver reported>}`.
One `S` stream.

### `hold`

`{"conn": "<handle>", "streams": <M>}` → `{"open": <M>}`. Opens `M`
streams of type `H` on the connection and keeps them open until `close`.
Models `M` logical agents sharing one device endpoint.

### `close`

`{"conn": "<handle>"}` → `{}`. Closes the connection and its streams.

### `stats`

`{}` → `{"rss_kb": <resident set size>, "conns": <open connections>, "streams": <open streams>, "wire": {"tx": <bytes>, "rx": <bytes>} | null}`.

`wire` counts the bytes the stack itself sent and received on its sockets,
when the adapter can count them; otherwise `null`, and the driver uses the
lab's interface counters.

### `stop`

`{}` → `{}`, then the process exits.

### Events

- `{"event": "path", "conn": "<handle>", "path": "direct" | "relay" | ...}` when a connection changes path (optional).
- `{"event": "log", "level": "...", "msg": "..."}` (optional).

## Streams between peers

Every stream a peer opens starts with one byte that selects the service.
Every peer serves all three on every endpoint, for any peer that connects.

| Byte | Service | Exchange |
|---|---|---|
| `E` (0x45) | echo | Frames of a 4-byte big-endian length and that many bytes; each frame is returned unchanged. The stream ends when the opener closes it. |
| `S` (0x53) | sink | An 8-byte big-endian length `N`, then `N` bytes; the receiver reads all of them, answers with an 8-byte big-endian count, and closes. |
| `H` (0x48) | hold | Nothing; the receiver reads until the stream ends. |

A stack whose connection model is datagrams (Ironwood, Pinecone) carries
these streams over a reliable transport layered on its datagrams (QUIC over
the overlay's packet connection), and says so in its README.

## Hub-based stacks

A stack whose peers cannot exist without a server of their own, as an ANet
node cannot exist without its home hub, runs that server as its relay and
follows three additional rules. They leave every other stack unchanged.

- **`needs_relay`.** A `start` with role `peer` and no `relay` answers
  `ok: false`, `error: "needs_relay"`. The driver then starts one relay for
  that stack (placed as role `relay`), passes its `addr` as `relay` to every
  peer of the scenario, and stops it when the scenario ends.
- **Path `hub`.** A message that a server stored and the recipient fetched
  reports the path `hub`. `wait_direct` on such a connection may answer
  `error: "timeout"` at once when the stack's configuration has no direct
  path at all.
- **Message semantics.** `dial`, `rtt` and `send` are carried by the
  stack's own messages instead of streams; the stack's README states what
  each request sends and what its times measure. `hold` may answer
  `open: M` without opening anything when the stack keeps no per-agent
  state on a connection.

A stack may answer further requests of its own (for the `anet` stack:
`msg`, `rx_log`, `node_status`, `hub_stats`, `hub_events`, `hub_stop`,
`hub_start`, `hub_federate`, see `peers/anet/README.md`). The driver uses
them only in scenarios written for that stack.

## Conformance

`netbench conform --stack <name>` starts two peers (and a relay when the
stack has one) on the loopback interface and exercises every request above.
A stack is admitted to the bench when it passes.

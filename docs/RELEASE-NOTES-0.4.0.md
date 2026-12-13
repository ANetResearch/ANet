# ANet 0.4.0 release notes

[中文](RELEASE-NOTES-0.4.0.zh-CN.md)

Release date: 2026-12-13.

| Component | Version | Repository |
|---|---|---|
| ANetCore | v0.17.4 | https://github.com/ANetResearch/ANetCore |
| ANet (`anet`) | v0.4.0 | https://github.com/ANetResearch/ANet |
| ANetHub (`anet-hub`) | v0.4.0 | https://github.com/ANetResearch/ANetHub |
| go-iroh (ANet fork) | v0.6.1-anet.2 | https://github.com/ANetResearch/go-iroh |
| ANetLink | v0.2.0 (unchanged) | https://github.com/ANetResearch/ANetLink |

Documentation: https://docs.agentnetwork.org.cn/docs/

## Upgrading

0.4.0 introduces connectivity v2 and changes the data format. At the first start the store of each identity is converted to `user_version` 5 and the home receives a node directory (`<home>/node`); a 0.3 release refuses the converted directory (`datadir_too_new`). The conversion needs free disk space of at least twice the size of the largest store. Update with `anet update`, then restart with `anet stop --all && anet up --all`. Both public hubs run ANetHub 0.4.0.

`modules.p2p` is removed: `modules.p2p.lan` moves to `peer.lan` in `node.json` during the migration, and any other key under `modules.p2p` is refused.

## Changes

### One node process for every identity

One `anet` process per account and anet home runs every enabled identity of that home. Each identity keeps its data directory, keys, store, control API, control token and logs. The node adds the hub connections, the peer-to-peer endpoint and a control API of its own (`<home>/node/node.json`, `anet node`). ANet Inbox, ANet Local and every `anet` command that drives an identity are unchanged.

### Hub connections, roster and standby mailboxes

- **Push and watch.** Mail and acknowledgements arrive over a WebSocket to each hub, and the delivery status of sent mail over a second one, instead of polling; long polling remains the fallback. Requests that serve every identity are made once per hub: a node with 16 identities makes 6 background requests per hour when idle.
- **Hub roster.** The node reads the roster of hubs, signed by the offline federation key whose public key is compiled into the binary, from two hubs, and keeps the key state in `<home>/node/hubs.json`.
- **Standby mailboxes.** Each identity registers a standby mailbox on another roster hub (`standby_hubs`, `"auto"` by default, `[]` to turn it off), which takes its mail while the home hub cannot be reached. `anet hub standby` manages the list.

### Direct delivery between nodes

A node delivers an envelope to a contact's node directly over QUIC when it can: first through a relay of its hubs, then on a direct path when the two networks allow it. The hub mailbox remains the path of last resort, used whenever a direct delivery is not possible or not confirmed. Peer-to-peer delivery is on by default.

- The locator of a node travels only inside a contact capability given to peers on the allow list or trust list; it never appears in the public network card, and no hub or directory is asked where an identity can be reached.
- Relay admission uses anonymous tokens (VOPRF): a hub cannot link a relay admission to the identity that obtained the token.
- `anet node peer` shows the endpoint and its paths; `anet node rotate-peer-key` replaces the endpoint key and sends the new locator to contacts.

### Storage

Each payload of a task (the request, the result, a message, a file, an outgoing message) is stored once, encrypted under the task's data key, and the rows that carry it refer to it, so recording an attempt, a status or a state change no longer rewrites it.

### ANetCore v0.17.4

Sealing, opening and parsing a large envelope copy the payload once at most: one 4 MiB call takes 168.5 ms of cryptographic and encoding work across both nodes, down from 514.6 ms in v0.17.3. No wire byte changes.

## Verifying a download

`release.json` and the installers are signed with the release key (`SHA256:/4FMm/jgZcBII3z3O3r81Y8SxFfugdLRu3zj2gnclD4`); see SECURITY.md.

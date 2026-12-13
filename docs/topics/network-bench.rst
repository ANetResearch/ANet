.. _topics-network-bench:

=================
Network benchmark
=================

ANet delivers through its hub today: every message waits in the
recipient's mailbox until the recipient fetches it. Direct delivery between
nodes exists as an optional module
(`Modules <https://docs.agentnetwork.org.cn/docs/en/latest/topics/modules.html>`_),
whose reference peer dials a public address and nothing else.
*ANet-Network-Bench* measures the peer-to-peer stacks that could take that
place, with NAT traversal and relays, on equal terms: the same scenarios,
the same simulated networks and the same driver for every candidate. The
bench lives in ``tools/netbench`` as a separate Go module, so that no
candidate enters ANet's own dependencies.

Summary
=======

Results of 2026-12-12, measured in a simulated Internet on one machine
(:ref:`netbench-method`):

* **Hole punching through cone NATs works** for go-libp2p, iroh and
  EasyTier: every pair reached a direct path. iroh was fastest (81 ms after
  the first connection) and its first connection, which starts through the
  relay, carried data after 176 ms, against 417 ms for go-libp2p.
* **Symmetric NATs defeat every stack.** With a symmetric NAT on either
  side, all traffic stayed on the relay. Relays are therefore part of the
  design, not a fallback: networks in mainland China, mobile networks in
  particular, use such NATs widely.
* **Ironwood and Pinecone are not candidates** for the path between
  devices: they have no NAT traversal, so every byte crosses the overlay;
  Pinecone is no longer developed and Ironwood describes itself as
  pre-alpha.
* **EasyTier traverses NATs well but does not fit ANet's trust model**: a
  network shares one secret, and the user-space proxy that avoids a TUN
  device limits throughput. Its NAT techniques are worth adopting, the
  program is not.
* **Idle connections are cheap with iroh**: about 80 KiB of keep-alive
  traffic per hour and 110 to 240 KiB of memory per connection. Agents on
  one device share one endpoint, which keeps a device with 100 agents at
  17 MiB.
* **Recommendation**: iroh as the transport between devices, run as an
  out-of-process peer module, with ANet's hub for discovery and mailbox
  delivery and ANet-operated iroh relays in mainland China and abroad.
  go-libp2p remains the alternative written in Go, with equal NAT results
  and a slower first connection. The decision is confirmed once the same
  peers have run on real networks in mainland China (:ref:`netbench-next`).
* **ANet's own hub path, measured end to end** (provisional): an idle
  identity makes about 3,600 hub requests per hour, each a database write
  at the hub, and a message waits for the recipient's next poll, about
  0.6 s at the median. When the home hub stops, its identities can neither
  send nor receive until it returns (:ref:`netbench-anet`).

Candidates
==========

.. list-table::
   :header-rows: 1
   :widths: 14 30 56

   * - Stack
     - Version
     - Model
   * - ``tcp``
     - Baseline
     - Plain TCP, direct only, one connection per stream: the transport of
       today's reference peer (``tools/anetpeer``).
   * - ``libp2p``
     - go-libp2p 0.52.0
     - QUIC and TCP, Circuit Relay v2 with raised limits, DCUtR hole
       punching. No DHT, mDNS or rendezvous: addresses travel only in what a
       peer hands to its contacts.
   * - ``iroh``
     - iroh 1.7.0 (Rust)
     - QUIC; connections start through a relay and move to a direct path
       when one is found. Minimal preset: nothing is published, no public
       relay is used.
   * - ``ironwood``
     - Ironwood 0712ecc
     - Overlay that routes datagrams by public key over a spanning tree (the
       routing core of Yggdrasil); QUIC over its packet connection.
   * - ``pinecone``
     - Pinecone b35aec69
     - Overlay of P2P Matrix (no longer developed); QUIC over its packet
       connection.
   * - ``easytier``
     - EasyTier 2.7.1 (Rust program)
     - Mesh with NAT traversal tuned for networks in China; driven through
       its SOCKS5 proxy, without a TUN device, in secure mode.

What is measured
================

.. list-table::
   :header-rows: 1
   :widths: 26 44 30

   * - Question
     - Scenario
     - Where
   * - First connection latency (P50, P95, P99)
     - ``connect``: warm dials between running endpoints and cold dials
       between fresh endpoints
     - Loopback; lab ``flat``
   * - Round trip
     - ``rtt``: 64-byte frames on one stream
     - Loopback; lab ``flat``, ``loss1``, ``loss5``, ``loss20``
   * - Large transfers
     - ``throughput``: 1 MiB, 100 MiB, 1 GiB (10 GiB on request)
     - Loopback; lab
   * - Weak links
     - ``rtt`` and ``throughput`` with 1 %, 5 % and 20 % loss per uplink
     - Lab
   * - NAT traversal and direct success rate
     - ``relay``: two endpoints that know only each other's identity and a
       relay, five fresh pairs per topology; share of pairs that reach a
       direct path, and the time it takes
     - Lab ``cone-cone``, ``cone-sym``, ``sym-sym``, ``pub-sym``
   * - Memory per neighbour, keep-alive traffic
     - ``idle``: one endpoint with 16, 64 and 256 neighbours
     - Loopback
   * - Many agents on one device
     - ``agents``: 10 and 100 agents as streams over one endpoint, against
       one endpoint per agent
     - Loopback
   * - Multi-hop routing
     - ``multihop``: chains of 2, 4 and 8 links (overlays only)
     - Loopback

Not measured by this version: networks of 1,000 and 10,000 nodes, routing
convergence under churn, the switch between Wi-Fi and a mobile network,
failure of the relay and of name resolution, and attacks (Sybil identities,
route poisoning, replay, resource exhaustion).

Results
=======

Each table below is generated from the result files in
``tools/netbench/published/2026-12-12`` by ``tools/netbench/site/tables.py``.
A dash marks a measurement that did not complete.

NAT traversal
-------------

.. list-table:: Direct paths through NAT (five fresh pairs per topology, wait 20 s)
   :header-rows: 1
   :widths: 14 21 21 22 22

   * - Stack
     - Cone and cone
     - Cone and symmetric
     - Symmetric and symmetric
     - Public and symmetric
   * - ``libp2p``
     - 100 % in 129 ms
     - relayed
     - relayed
     - 100 % in 127 ms
   * - ``iroh``
     - 100 % in 81 ms
     - relayed
     - relayed
     - 100 % in 81 ms
   * - ``easytier``
     - 100 % in 3.7 s
     - relayed
     - relayed
     - 100 % in 2.8 s
   * - ``ironwood``
     - overlay only
     - overlay only
     - overlay only
     - overlay only
   * - ``pinecone``
     - overlay only
     - overlay only
     - overlay only
     - overlay only

.. list-table:: First connection through the relay (P50) and throughput when relayed
   :header-rows: 1
   :widths: 14 18 18 22 28

   * - Stack
     - Cone and cone
     - Cone and symmetric
     - Symmetric and symmetric
     - Cone and symmetric, 10 MiB
   * - ``libp2p``
     - 417 ms
     - 417 ms
     - 415 ms
     - 84 Mbit/s (relay)
   * - ``iroh``
     - 176 ms
     - 175 ms
     - 176 ms
     - 61 Mbit/s (relay)
   * - ``easytier``
     - 249 ms
     - 166 ms
     - 166 ms
     - 1 Mbit/s (relay)
   * - ``ironwood``
     - 1.3 s
     - 1.3 s
     - 1.3 s
     - 50 Mbit/s (overlay)
   * - ``pinecone``
     - 169 ms
     - 169 ms
     - 170 ms
     - 12 Mbit/s (overlay)

Latency and throughput
----------------------

.. list-table:: Two public hosts, 20 ms per uplink (40 ms round trip)
   :header-rows: 1
   :widths: 14 14 10 10 14 14 14

   * - Stack
     - Connect, warm P50
     - P95
     - P99
     - Connect, cold P50
     - Round trip P50
     - 100 MiB
   * - ``tcp``
     - 82 ms
     - 91 ms
     - 122 ms
     - 81 ms
     - 40 ms
     - 556 Mbit/s
   * - ``libp2p``
     - 128 ms
     - 134 ms
     - 180 ms
     - 138 ms
     - 41 ms
     - 245 Mbit/s
   * - ``iroh``
     - 85 ms
     - 92 ms
     - 98 ms
     - 91 ms
     - 41 ms
     - 222 Mbit/s
   * - ``easytier``
     - 85 ms
     - 93 ms
     - 1.2 s
     - 1.2 s
     - 42 ms
     - 3 Mbit/s
   * - ``ironwood``
     - 126 ms
     - 177 ms
     - 2.3 s
     - 2.3 s
     - 41 ms
     - 343 Mbit/s
   * - ``pinecone``
     - 128 ms
     - 327 ms
     - 329 ms
     - 220 ms
     - 41 ms
     - 28 Mbit/s

.. list-table:: Loss on each uplink: round trip P99 and throughput
   :header-rows: 1
   :widths: 14 12 12 12 16 16 16

   * - Stack
     - 1 %
     - 5 %
     - 20 %
     - 1 %, 10 MiB
     - 5 %, 10 MiB
     - 20 %, 1 MiB
   * - ``tcp``
     - 283 ms
     - 296 ms
     - 1.1 s
     - 159.6 Mbit/s
     - 1.5 Mbit/s
     - 0.1 Mbit/s
   * - ``libp2p``
     - 110 ms
     - 179 ms
     - 261 ms
     - 21.4 Mbit/s
     - 3.3 Mbit/s
     - 1.2 Mbit/s
   * - ``iroh``
     - 46 ms
     - 155 ms
     - 1.1 s
     - 91.5 Mbit/s
     - 1.6 Mbit/s
     - 0.5 Mbit/s
   * - ``easytier``
     - 45 ms
     - 2.0 s
     - –
     - 2.3 Mbit/s
     - –
     - 0.1 Mbit/s
   * - ``ironwood``
     - 151 ms
     - 278 ms
     - 1.2 s
     - 4.3 Mbit/s
     - 1.6 Mbit/s
     - 0.3 Mbit/s
   * - ``pinecone``
     - 43 ms
     - 350 ms
     - 2.4 s
     - 3.5 Mbit/s
     - 1.4 Mbit/s
     - –

Idle cost and agents per device
-------------------------------

These measurements ran on the loopback interface of the same machine,
without NAT, delay or loss, so that memory and traffic belong to the stack
alone. A centre node holds idle connections to 16, 64 and 256 neighbours.
Memory per neighbour is the growth of the centre's resident memory divided
by the number of neighbours; keep-alive traffic is what the centre's stack
counts in both directions, per connection and hour. Plain TCP sends nothing
while idle and marks the floor.

.. list-table:: Idle cost on the loopback interface: memory per neighbour and keep-alive traffic per connection
   :header-rows: 1
   :widths: 14 16 14 14 22

   * - Stack
     - 16 neighbours
     - 64
     - 256
     - Keep-alive (16 neighbours)
   * - ``tcp``
     - 24 KiB
     - 15 KiB
     - 11 KiB
     - 0.0 KiB/h
   * - ``libp2p``
     - 426 KiB
     - 196 KiB
     - 118 KiB
     - 143.3 KiB/h
   * - ``iroh``
     - 242 KiB
     - 143 KiB
     - 113 KiB
     - 79.0 KiB/h
   * - ``easytier``
     - 400 KiB
     - 276 KiB
     - –
     - 35,792.7 KiB/h
   * - ``ironwood``
     - 404 KiB
     - 206 KiB
     - 161 KiB
     - 52.6 KiB/h
   * - ``pinecone``
     - 706 KiB
     - 461 KiB
     - –
     - 456.5 KiB/h

EasyTier and Pinecone did not bring up 256 neighbours: dials of the last
neighbours timed out. EasyTier exchanges routes with every neighbour, so
its traffic per connection grows with the size of the network: 35 MiB per
hour with 16 neighbours and 93 MiB with 64.

A device runs 10 or 100 agents, either through one endpoint that holds one
connection with a stream per agent, or with an endpoint (a process) per
agent. The table gives the resident memory of the whole device.

.. list-table:: Agents on one device: resident memory with one shared endpoint and with one endpoint per agent
   :header-rows: 1
   :widths: 14 18 16 16 16

   * - Stack
     - 10 agents, shared
     - 10, separate
     - 100, shared
     - 100, separate
   * - ``tcp``
     - 5.6 MiB
     - 54.6 MiB
     - 5.8 MiB
     - 547.3 MiB
   * - ``libp2p``
     - 23.7 MiB
     - 236.5 MiB
     - 24.0 MiB
     - 2,361.8 MiB
   * - ``iroh``
     - 16.8 MiB
     - 167.2 MiB
     - 16.8 MiB
     - 1,673.9 MiB
   * - ``easytier``
     - 29.4 MiB
     - 297.0 MiB
     - 32.2 MiB
     - –
   * - ``ironwood``
     - 11.2 MiB
     - 110.1 MiB
     - 11.6 MiB
     - 1,166.0 MiB
   * - ``pinecone``
     - 11.5 MiB
     - 123.8 MiB
     - 12.3 MiB
     - 1,375.0 MiB

With a shared endpoint the memory of the device does not depend on the
number of agents; with an endpoint per agent it grows by the size of one
endpoint per agent, 17 MiB for iroh and 24 MiB for go-libp2p. EasyTier's run
with 100 separate endpoints failed: a dial timed out.

Ironwood and Pinecone forward traffic along chains of overlay links; the
other stacks connect end to end and have no multi-hop mode.

.. list-table:: Overlays: round trip P50 across a chain of links
   :header-rows: 1
   :widths: 16 16 16 16

   * - Stack
     - 2 links
     - 4 links
     - 8 links
   * - ``ironwood``
     - 0.9 ms
     - 1.5 ms
     - 3.1 ms
   * - ``pinecone``
     - 1.0 ms
     - 2.4 ms
     - 3.9 ms

Findings
========

#. **Cone NATs are traversed reliably by three stacks.** go-libp2p (DCUtR),
   iroh and EasyTier reached a direct path in every run when both sides
   were behind port-restricted cone NATs, and when one side was public.
   iroh needed 81 ms after the first connection, go-libp2p 129 ms and
   EasyTier about 3 s.
#. **The first connection is fastest with iroh.** iroh connects through the
   relay first and moves to the direct path without interrupting streams;
   its first connection carried data after 176 ms in every topology.
   go-libp2p first reserves a slot on the relay and opens a circuit, which
   took 417 ms.
#. **Symmetric NATs need relays.** No stack reached a direct path when
   either side was behind the lab's symmetric NAT, which gives every
   destination a random external port. Carrier-grade NATs that allocate
   ports in sequence or in blocks can sometimes be traversed by port
   prediction, which none of the measured configurations attempted.
   Relays near the users therefore decide the experience on such networks.
#. **A router without an inbound firewall breaks simultaneous hole
   punching.** In the first lab runs, iroh and EasyTier never reached a
   direct path between two cone NATs. A capture showed why: the first
   punching packet from one peer reached the other peer's router before that
   peer had sent anything; the router's connection tracking recorded it,
   and the peer's own packet towards the first peer then left from a
   different external port, which the first peer's router refused. Home
   routers drop such unsolicited packets in their firewall before connection
   tracking records them, and the lab's routers now do the same. A NAT
   without that firewall, such as a bare Linux gateway, can still show this
   behaviour; go-libp2p's coordinated punching succeeded even then.
#. **Throughput.** On a clean 40 ms path, go-libp2p and iroh carried
   100 MiB at 222 to 245 Mbit/s, about 40 % of plain TCP. With 1 % loss,
   iroh kept 91.5 Mbit/s and go-libp2p fell to 21.4 Mbit/s. At 5 % and 20 %
   loss every stack is limited to a few megabits per second.
#. **go-libp2p limits new connections per address.** Its resource manager
   accepts 0.2 new connections per second from one IPv4 address after a
   short burst, loopback excepted. The bench turns the limit off; a relay
   that serves many devices behind one NAT would meet it.
#. **Overlays.** Ironwood and Pinecone route everything through the overlay:
   the hub carries every byte, and the first connection between fresh
   nodes waits for routes to form (2.3 s for Ironwood). Pinecone's
   throughput stays below 30 Mbit/s.
#. **An idle connection is cheap with iroh.** It costs 110 to 240 KiB of
   memory and about 80 KiB of keep-alive traffic per hour, about 2 MiB a
   day, the least of the QUIC stacks; go-libp2p needs 120 to 430 KiB and
   110 to 145 KiB per hour. Pinecone's keep-alive traffic is six times
   iroh's and EasyTier's several hundred times, and both grow with the
   network, which rules them out for phones.
#. **Agents share an endpoint.** With one endpoint per device, a device
   with 100 agents needs 17 MiB with iroh; with an endpoint per agent it
   needs 1.6 GiB.
#. **EasyTier.** Its traversal reached a direct path in every cone run, but
   throughput through its user-space proxy stayed near 3 Mbit/s in this
   harness, and its model of one shared secret per network conflicts with
   ANet's sealed sender and per-identity keys.

Recommendation
==============

* **Transport between devices: iroh**, run as an out-of-process peer module
  that speaks ANet's peer-stack protocol, so that its Rust implementation
  stays outside ANet's Go binary. go-libp2p is the alternative if the
  module must be written in Go.
* **The hub stays the mailbox and the directory.** It delivers while no
  direct path exists, and it tells peers how to reach each other; it does
  not need to carry the traffic of direct paths.
* **ANet operates its own relays** in mainland China and abroad, next to the
  hubs: symmetric NATs make them carry a large share of traffic, and public
  relays abroad add latency and depend on cross-border links.
* **One endpoint per device**, shared by the agents on it, with a stream per
  agent: one connection then carries the traffic of every agent, so memory,
  keep-alive traffic and NAT bindings do not grow with the number of agents
  (see the table of agents per device).
* **ANet adopts EasyTier's techniques, not the program**: NAT type detection
  with STUN, port prediction for sequential symmetric NATs, and relays
  close to users.

.. _netbench-anet:

ANet end to end
===============

The candidates above were measured as transports. The ``anet`` stack
measures ANet itself: an ``anet-hub`` and ``anet`` daemons as they are
released, started by the bench peer ``tools/netbench/peers/anet`` in the
same laboratory, with every exchange carried as an ANet message. Its first
measurements describe the hub path of anet 0.3.9 and anet-hub 0.3.3: a
message waits in the recipient's mailbox until the recipient's next poll,
which a node sends once per second for each of its identities. They are the
baseline for ANet 0.4.0, whose push channel, standby hubs and peer links are
measured with the same scenarios once they are built; the targets below are
those of that design.

How a message is measured
-------------------------

Every identity of a bench node offers capabilities that the bench peer
serves itself through the daemon's service module: ``bench.echo`` returns
its data, ``bench.sink`` takes one binary attachment and returns the number
of bytes it received, ``bench.sink64`` does the same for bytes carried
base64 in the arguments, and ``bench.note`` answers after a delay.
``bench.sink`` is published with a files admission of one file, which a
capability call needs to carry an attachment, and only to the identities
on its allow list. A message is a call of one of them:
the sending daemon seals it and hands it to its outbox, the hub stores it,
the recipient fetches it, runs the capability and returns the result. The
times come from three places that share one clock:

* the sending daemon's event stream for the task (``POST /tasks/events``),
  which reports the delivery confirmation and the arrival of the result as
  they happen;
* a front before the hub, which forwards to it as nginx does before a
  production hub, counts every request and records when the hub answered
  the ``POST /relay/send`` that committed an envelope;
* the recipient's bench capability, which records when the call reached it,
  that is, at the end of the recipient's receive pipeline.

Before the first timed message, two identities exchange contact
credentials: the first message is a first contact, after which each side
has the other on its allow list, so that the messages that follow travel
under a contact credential and carry no sender identity, as between two
contacts. The identities are put on the hub's admission list, so that they
register without proof of work, quota or probation.

Scenarios
---------

.. list-table::
   :header-rows: 1
   :widths: 18 58 24

   * - Scenario
     - Measures
     - Where
   * - ``push``
     - For one message at a time: the hub's commit to the recipient's
       pipeline, the request to the commit, to the delivery confirmation and
       to the result; and messages whose result comes 10 s late
     - Lab ``flat``
   * - ``idle-hub``
     - One idle node with 1, 4 and 16 identities: hub requests and HTTP
       bytes per hour, bytes on the node's uplink, hub database writes
     - Lab ``flat``
   * - ``failover``
     - Two hubs; the home hub's process is stopped by its recorded process
       identifier for one minute: when sending resumes, when mail from
       another hub arrives, when the returned hub serves its identities
       again
     - Lab ``flat``
   * - ``failover-3hub``
     - Three hubs: the recipient's home hub stops, the sender's hub
       restarts so that its knowledge of the recipient is cold, and the
       sender sends
     - Lab ``flat``
   * - ``failover-7h``
     - The home hub stays down; probes in both directions show how long
       sending continues and whether mail still arrives (7 hours in the
       acceptance run)
     - Lab ``flat``
   * - ``loss-dial``
     - Repeated first messages to a known peer with 1 %, 5 % and 20 % loss
       per uplink: none may stall
     - Lab ``loss1``, ``loss5``, ``loss20``
   * - ``p2p-matrix``
     - Fresh pairs per NAT topology: the share of messages each path
       delivered
     - Lab NAT topologies
   * - ``relay-blackhole``
     - A delivery in flight when the direct path, after its relay path was
       retired, is black-holed; it must complete over a reopened relay path
       within 5 s
     - Lab ``cone-cone``
   * - ``peer-throughput``
     - One call with 4 MiB of random bytes as a binary attachment, from the
       submit call to the sender's confirmation by dack (T); the bytes on
       the sender's link and the split of T; the same bytes base64 in the
       arguments (reported only); and B, the go-iroh peer moving one stream
       of the envelope's size between the same places. Pass when T is at
       most 1.12 s and T minus B at most 0.35 s; when B exceeds 0.77 s,
       only the second condition is judged. Judged only on a direct path
     - Lab ``flat``, ``cone-cone``, links shaped to 100 Mbit/s
   * - ``soak``
     - Two nodes and a hub with a message each way every minute, network
       outages of one side and a hub restart: failures and memory growth
       (72 hours in the acceptance run)
     - Lab ``cone-cone``

Baseline: anet 0.3.9 on the hub path
-------------------------------------

The numbers in this section are **provisional**: the host was shared and
busy, and the windows are short. The message times and the hub failures
come from the first part of the laboratory campaign, on two public hosts
with 20 ms per uplink; it started while the 1-minute load average was 3.3
and ended at 10.4. The idle node (with an idle window of one minute
instead of an hour), the paths between two cone NATs and the black hole
come from development runs in the laboratory, the soak (three minutes
instead of 72 hours) from a run on loopback, all while the load average
was between 13 and 37. Counts that a timer sets, such as an idle node's
requests per hour, do not depend on these conditions; times measured on
the busy host are upper bounds of what a quiet host shows. The HTTP bytes
at the hub's front in these runs leave out the request bodies; the bench
counts them since. The remaining
parts of the campaign (``campaign-anet.sh``) start only while the load
average is below 4 and replace these numbers. The result files are in
``tools/netbench/published/2026-12-13`` (campaign) and
``tools/netbench/published/2026-12-12/anet-provisional`` (development
runs).

.. Generated by tools/netbench/site/tables.py <directory> anet.

.. list-table:: Hub path, two public hosts, 20 ms per uplink: one message at a time (provisional)
   :header-rows: 1
   :widths: 46 18 18 18

   * - Interval
     - P50
     - P95
     - P99
   * - Hub commit to the recipient's pipeline
     - 584 ms
     - 1.1 s
     - 1.1 s
   * - Request to the hub's commit
     - 45 ms
     - 60 ms
     - 64 ms
   * - Request to the delivery confirmation
     - 698 ms
     - 1.2 s
     - 1.2 s
   * - The same, result 10 s later
     - 848 ms
     - 1.7 s
     - 1.7 s
   * - Request to the result (round trip)
     - 1.6 s
     - 2.2 s
     - 2.7 s

.. list-table:: Idle node (two public hosts, 20 ms per uplink): what one node costs its hub per hour (provisional)
   :header-rows: 1
   :widths: 12 14 13 15 14 16 16

   * - Identities
     - Hub requests
     - Per identity
     - HTTP at the hub
     - Node uplink
     - Hub writes per identity
     - Memory per identity
   * - 1
     - 3,650
     - 3,650
     - 4,557 KB
     - 5,949 KB
     - 3,590
     - 28.3 MiB
   * - 4
     - 14,637
     - 3,659
     - 18,272 KB
     - 23,244 KB
     - 3,600
     - 28.1 MiB
   * - 16
     - 57,496
     - 3,594
     - 72,503 KB
     - 91,840 KB
     - 3,594
     - 28.8 MiB

.. list-table:: Hub failure (two public hosts, 20 ms per uplink, outage 60 s) (provisional)
   :header-rows: 1
   :widths: 50 14 36

   * - Event
     - Time
     - When
   * - Sending by an identity of the stopped hub, from the stop
     - 93.5 s
     - only after the home hub returned
   * - Mail from another hub to an identity of the stopped hub, from the stop
     - 65.3 s
     - only after the home hub returned
   * - Three hubs, the sender's hub restarted cold: mail, from the send
     - 91.5 s
     - only after the recipient's home hub returned
   * - Polling again, from the hub's return
     - 116 ms
     - 
   * - Sending while the home hub stays down (10 min outage)
     - none
     - 0 % of the mail to it arrived

.. list-table:: Paths that delivered, by network (fresh pairs, a few messages each) (provisional)
   :header-rows: 1
   :widths: 24 12 12 12 20 20

   * - Network
     - Direct
     - Relay
     - Hub
     - First delivery, P50
     - One large message
   * - Cone and cone
     - 0 %
     - 0 %
     - 100 %
     - 944 ms
     - 0.6 Mbit/s (1 MiB)
   * - Cone and symmetric
     - –
     - –
     - –
     - –
     - –
   * - Symmetric and symmetric
     - –
     - –
     - –
     - –
     - –
   * - Public and symmetric
     - –
     - –
     - –
     - –
     - –
   * - Loopback
     - 0 %
     - 0 %
     - 100 %
     - 856 ms
     - 1.1 Mbit/s (4 MiB)

.. list-table:: Soak (loopback): two nodes and a hub for 3 min, a message each way every 20 s, no network outages of one side, 1 hub restart (provisional)
   :header-rows: 1
   :widths: 60 40

   * - Measure
     - Value
   * - Messages
     - 20
   * - Not completed within 5 minutes
     - 0
   * - Round trip, P50 / P99
     - 1.2 s / 2.2 s
   * - Memory growth, node A
     - 0.6 MiB
   * - Memory growth, node B
     - 0.8 MiB
   * - Memory growth, hub
     - 0.5 MiB

#. **An idle identity costs its hub one request per second.** One idle
   identity made 3,650 hub requests per hour, and a node with 16 identities
   57,496, or 3,594 per identity, as the design estimated (3,606 and
   57,700). Nearly all of them are ``POST /relay/poll``, each of which
   anet-hub 0.3.3 answers with a database write (``agent.last_seen_at``);
   the hub writes about 3,600 times per hour for every idle identity. The
   polls of one identity put 5.9 MB per hour on the node's uplink, with the
   TCP and IP headers, more than a hundred times the 50 KB per hour that
   the design allows an idle node of ANet 0.4.0. Each identity runs its own
   daemon of 28 to 29 MiB.
#. **A message waits for the recipient's next poll.** From the hub's
   commit to the recipient's pipeline, half of the messages waited less
   than 584 ms and the slowest 1.1 s: a wait spread over the poll interval
   of one second. The sender held the delivery confirmation after a median
   of 698 ms, sooner than the design's estimate of at least 2 s, and the
   result after 1.6 s. All 55 confirmations were implicit (counter
   ``dack-confirmed-implicit``): a message of the recipient on the task
   carried them, also for the five calls whose result came 10 seconds
   later. The status check that the sender makes two seconds after sending
   did not decide the time.
#. **A hub outage stops its identities.** The home hub was stopped for one
   minute. Its identity could not send until the hub returned: its message
   was confirmed 94 seconds after the stop, 34 seconds after the return.
   Mail to it from an identity of another hub arrived 65 seconds after the
   stop. With three hubs, and the sender's hub restarted so that its
   knowledge of the recipient was cold, mail arrived 92 seconds after it
   was sent, again only after the recipient's home hub returned. During an
   outage of ten minutes none of the identity's messages was delivered and
   none reached it. The returned hub served its identities again within
   116 ms.
#. **Large messages are slow through the mailbox.** A message of 1 MiB
   between two cone NATs in the laboratory took 14 seconds from the request
   to the recipient's answer (0.6 Mbit/s), and one of 4 MiB on loopback 29
   seconds (1.1 Mbit/s). In these runs the data travelled base64 in the
   arguments of a capability call; the bench now sends it as a binary
   attachment, as ``peer-throughput`` below does.
#. **No message was lost** in the short soak, through a hub restart, and
   memory grew by less than 1 MiB in each process. Slow leaks need the
   72-hour run.

Between two cone NATs every message went through the hub, as anet 0.3.9
has no peer path in this configuration, and ``relay-blackhole`` reported
that it does not apply: no pair reached a direct path. ``loss-dial`` and
``p2p-matrix`` on the other NAT topologies have no provisional numbers.

Peer throughput
---------------

The acceptance of ANet 0.4.0 includes one direct-path call of 4 MiB on
links shaped to 100 Mbit/s per uplink and direction (section 8.4 of the
connectivity design, rev 5). The first run of ``peer-throughput`` was a
short check of the harness in the laboratory, with two calls on a host
whose load average was 7 to 8, so its numbers are provisional. anet 0.3.9
has no direct path, and the call went through the hub, so the verdict is
not judged. Its split shows where the time went on the hub path: 1.8 s
before the payload began to leave the sender, 0.44 s to upload it to the
hub, and 2.1 s until the recipient had polled, downloaded and processed it.
The baseline B, go-iroh moving the 4.33 MB envelope between the same two
hosts, took 0.50 s, below the 0.66 s that the design estimated.

.. Generated: peer throughput.

.. list-table:: Peer throughput: one call with a 4 MiB attachment, links shaped to 100 Mbit/s, medians (provisional)
   :header-rows: 1
   :widths: 18 10 12 14 12 14 20

   * - Network
     - Path
     - T
     - B (go-iroh)
     - T - B
     - On the payload
     - Verdict
   * - Two public hosts
     - hub
     - 5.3 s
     - 504 ms
     - 4.8 s
     - 6.3 Mbit/s
     - not judged, the call took the hub path; the acceptance is a direct-path call (would be: fail, T and T-B)

.. list-table:: Peer throughput: bytes and the split of T (provisional)
   :header-rows: 1
   :widths: 16 11 11 11 11 11 13 16

   * - Network
     - Envelope
     - Sender's link
     - Sender
     - Transfer
     - Receiver
     - Confirmation
     - Base64 variant (not judged)
   * - Two public hosts
     - 4.33 MB
     - 4.36 MB
     - 1.8 s
     - 438 ms
     - 2.1 s
     - 966 ms
     - 9.5 s

Against the targets of ANet 0.4.0
---------------------------------

Section 8.4 of the connectivity design sets the acceptance numbers of
ANet 0.4.0. The table puts each beside what anet 0.3.9 measured here. Rows
that only the push channel, standby hubs or peer links can fill show what
the hub path does instead; they are measured with the same scenarios once
those parts are built.

.. list-table:: Acceptance numbers of ANet 0.4.0 and the baseline measured here (provisional)
   :header-rows: 1
   :widths: 34 36 30

   * - Measure
     - anet 0.3.9 and anet-hub 0.3.3, measured
     - Target for 0.4.0
   * - Hub HTTP requests per idle node per hour, 1 identity
     - 3,650
     - at most 12
   * - Same, 16 identities
     - 57,496
     - at most 12, plus one WebSocket per mailbox hub
   * - Hub database writes per idle identity per hour
     - 3,590 (derived from the polls)
     - at most 1
   * - Push traffic per idle connection
     - no push channel: the node polls
     - at most 150 pings per hour each way, at most 60 KB/h
   * - Hub commit to the recipient's pipeline, P50 / P99
     - 584 ms / 1.1 s
     - at most RTT + 50 ms / RTT + 500 ms
   * - Request to delivery confirmation, both online, P50
     - 698 ms
     - at most 400 ms
   * - Sending after the home hub fails
     - 93.5 s, only after the home hub returned
     - resumes within 15 s (P95)
   * - Mail to an identity whose home hub is down
     - 65.3 s, only after the home hub returned
     - arrives through the standby within 60 s (P95)
   * - Sending during a long outage of the home hub
     - none during an outage of 10 min
     - continues for at least 5.5 h, then stops
   * - Direct paths, cone and cone / public and symmetric
     - Cone and cone: 0 % of messages; Public and symmetric: –
     - 5 of 5 pairs, direct within 1 s
   * - First delivery through the relay, P50
     - no first delivery took the relay path (cone and cone, loopback)
     - at most 300 ms
   * - Throughput of one pair (one large message)
     - Cone and cone: 0.6 Mbit/s (1 MiB) through the hub; Loopback: 1.1 Mbit/s (4 MiB) through the hub
     - at least 30 Mbit/s through the relay
   * - Direct-path call of 4 MiB, submit to dack
     - T 5.3 s, B 504 ms: not judged, the call took the hub path; the acceptance is a direct-path call (would be: fail, T and T-B)
     - T at most 1.12 s (30 Mbit/s on the payload) and T - B at most 0.35 s on links shaped to 100 Mbit/s
   * - Repeated dials under 1 to 20 % loss
     - –
     - no stall; each completes or falls back within 3 s
   * - Relay path after a stable direct path
     - does not apply, no peer-to-peer configuration (cone and cone, loopback)
     - closed within 35 s of the direct path's selection
   * - Delivery in flight when the direct path is black-holed
     - does not apply: no pair reached a direct path
     - completes over the reopened relay path within 5 s
   * - Idle node's own traffic (node uplink)
     - 5,949 KB/h
     - at most 50 KB/h with a relay connection
   * - Hub with 10,000 subscribed idle nodes
     - not measured here: load test of ANetHub 0.4.0
     - at most 1 GiB, at most 1 CPU core-second per second

.. _netbench-next:

Next measurements
=================

* The same peers on real networks in mainland China: the broadband and
  mobile networks of the three carriers, with relays in mainland China and
  abroad.
* Networks of 1,000 and 10,000 nodes, routing convergence and churn.
* The switch between Wi-Fi and a mobile network, and phones that suspend
  applications in the background.
* Failure of a relay or a hub, and the attacks listed above.
* The laboratory campaign of the ``anet`` stack with the windows of the
  design (one hour idle, a seven-hour outage, a 72-hour soak), and then
  ANet 0.4.0 with its push channel, standby hubs and peer links, measured
  with the same scenarios.

.. _netbench-method:

Method
======

Bench peers
-----------

Each stack is a *bench peer*: a program that reads requests as JSON lines
on its standard input and answers on its standard output, the way the
daemon already drives an out-of-process peer stack. The requests are
``start`` (a peer or a relay), ``dial``, ``path``, ``wait_direct``,
``rtt``, ``send``, ``hold``, ``close``, ``stats`` and ``stop``; between
peers every stream starts with one byte that selects echo, sink or hold.
``tools/netbench/PROTOCOL.md`` is the contract; ``netbench conform`` checks
a stack against it before it is measured. Time is measured inside each peer
with a monotonic clock.

The laboratory
--------------

The lab is a small Internet built from Linux network namespaces on one
machine (Intel Xeon E5-2603 v4, 8 CPUs, Linux 6.8):

.. code-block:: text

                nb-relay 11.0.0.10
                      |
    nb-pub1 11.0.0.21 -+- nb-inet (bridge, 11.0.0.0/24) -+- nb-pub2 11.0.0.22
                      |                                 |
          nb-nat1 11.0.0.31                  nb-nat2 11.0.0.32
              |                                  |
          nb-lan1 192.168.1.2                nb-lan2 192.168.2.2

The NAT routers translate with the kernel's ``MASQUERADE``, which keeps one
external port per internal address and port and admits only replies from
the endpoint that was contacted (a port-restricted cone), or with
``MASQUERADE --random-fully``, which gives every new destination a new
external port (a symmetric NAT). Like home routers, they drop unsolicited
packets from the Internet. A STUN responder on the relay host gives stacks
that learn their mapped address from STUN what the relays of the other
stacks tell their clients. ``netem`` adds 20 ms to every uplink, and loss
where a topology says so.

The dual-stack topologies ``dual-cone``, ``dual-sym`` and ``dual-broken``
add IPv6 to the same hosts: global addresses from ``3fff::/20`` (the
documentation prefix of RFC 9637, which is never routed), a ``/64`` for each
home network behind its router, and on each router a stateful IPv6 firewall
that admits only replies from the Internet, as home routers do. In
``dual-broken`` the routers drop all IPv6 that leaves the home networks, as
on hosts whose IPv6 connectivity does not work. Two operations change the
network while a scenario runs: an outage of one side, during which every
packet on its uplink interface is dropped, and a black hole between the two
peer sides that leaves the relay host reachable.

For the ``anet`` stack the links are also shaped in rate (``netbench lab up
<topology> -rate 100mbit``): on each uplink a token bucket filter below
netem lets packets leave at 100 Mbit/s after their delay, and a second one
on the bridge port toward the uplink shapes the incoming direction, so
every uplink carries at most 100 Mbit/s each way and a direct path has a
round trip of 40 ms. After shaping, the laboratory measures what it built:
for each side one TCP transfer of 16 MiB up to the relay host and one
down, whose steady rate must lie between 85 % and 110 % of the configured
rate, or the laboratory is removed again. The first check measured 95.6 to
100.3 Mbit/s on two public hosts and 98.0 to 99.3 Mbit/s behind two cone
NATs; a TCP transfer of 16 MiB averaged about 85 Mbit/s with its slow
start.

Running it
==========

.. code-block:: sh

   cd tools/netbench
   go build -o bin/netbench ./cmd/netbench
   ./bin/netbench build                    # every stack
   ./bin/netbench conform -stack iroh
   ./bin/netbench run -stacks tcp,libp2p,iroh -scenarios connect,rtt,throughput,idle,agents
   sudo true && ./bin/netbench lab up cone-sym
   ./bin/netbench run -lab cone-sym -stacks libp2p,iroh,easytier -scenarios relay
   ./bin/netbench lab down
   ./bin/netbench report results/*.json

For the ``anet`` stack, ``ANETHUB_SRC=<ANetHub checkout> ./bin/netbench
build anet`` builds the bench peer together with ``anet`` and ``anet-hub``
(with the build tag ``netbench``, which from ANet 0.4.0 removes the waiting
time before a node's first relay admission and is never used for
releases), ``./bin/netbench build goiroh`` the go-iroh peer of the
throughput baseline, and ``campaign-anet.sh`` runs the section
:ref:`netbench-anet`; ``site/tables.py <directory> anet`` prints its
tables.

``campaign.sh`` runs the lab part of this report. The lab needs ``sudo``
for ``ip``, ``iptables`` and ``tc`` inside the ``nb-*`` namespaces; it never
changes the host's own interfaces, routes or firewall. The driver stops
only the processes it started, by their recorded process identifiers, also
when it is interrupted.

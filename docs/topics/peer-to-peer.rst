.. _topics-peer-to-peer:

Direct delivery between nodes
=============================

From anet 0.4.0, a node can deliver an envelope to a contact's node directly, without a hub
mailbox in between. The peer-to-peer endpoint runs inside the node process and is shared by every
identity the node hosts. The hub remains the path of last resort: whenever a direct delivery is not
possible or not confirmed, the same envelope goes through the hub.

.. contents::
   :local:
   :depth: 2


What a node uses
----------------

* **One endpoint per node.** The endpoint is identified by the node peer key
  (``<home>/node/peer.key``). Every identity of a node issues the same endpoint identifier. A
  contact who holds credentials from two identities of one node can therefore link them, and so can
  the operator of the relay. Identities that must not be linkable belong in separate anet homes.
* **QUIC through a relay first.** A connection is first established through a relay of the node's
  own hubs and then moves to a direct path when the two networks allow it. The relay sees that two
  endpoints exchange encrypted packets; it does not see envelopes.
* **No lookup.** A node dials only the locator a contact gave it inside a delivery credential. No
  hub, relay or directory is asked where an identity or an endpoint can be reached.


Who may deliver directly
------------------------

A locator (a *PeerCred*: the endpoint identifier, a relay address and up to four public addresses)
travels only inside a contact peer capability that an identity gives to a peer on its allow list or
trust list. It never appears in the public network card.

A node accepts a connection only from an endpoint that one of its running identities admits, and a
delivery only for an identity that admits the sending endpoint. The answer to a delivery for an
identity that is not hosted, or that does not admit the sender, is the same, so a contact of one
identity cannot learn which other identities a node hosts.

The newest locator from an identity replaces every earlier one, ordered by the time of the message
that carried it. After ``anet node rotate-peer-key``, an envelope sealed before the rotation cannot
bring the old endpoint back.

``anet node rotate-peer-key`` replaces the endpoint key in ``<home>/node/peer.key``, restarts the
endpoint and withdraws the old endpoint at every relay that admitted it. Each hosted identity then
sends, at once, a message of type ``anet.peercred/1`` (no content, only a fresh contact capability
with the new locator) to every contact that holds an unexpired locator from it and has shown that it
understands such capabilities; other contacts receive the new locator with the next ordinary
message. The same message also goes, without a rotation, to the contacts that could no longer
reach the endpoint with the locator they hold: when the endpoint's relay changes, or, for an
endpoint without a relay, when its public addresses change. A change of the public addresses alone
reaches contacts with the next ordinary message, since a contact that dials through the relay
learns the current addresses there. Such a message goes at most once an hour per identity, changes
within the hour being combined into one, and at most once a day to each contact. A message of this
type is accepted only from a peer on the allow list or trust list.


How a message chooses its path
------------------------------

.. list-table::
   :header-rows: 1
   :widths: 50 50

   * - Situation
     - Path
   * - The recipient is reachable and a direct path is open
     - Direct, any size
   * - The recipient is reachable through the relay only, envelope at most
       ``peer.relay_max_envelope`` (8 MiB)
     - Peer link through the relay
   * - Reachable through the relay only, larger envelope
     - Hub
   * - Not reachable, or the direct path is backing off
     - Hub

A recipient counts as reachable when the node's endpoint runs, the identity holds a usable locator
from the recipient, and the recipient has confirmed, by its delivery confirmation, a message that
carried this node's current locator. Only the recipient's delivery confirmation confirms a direct
delivery; a delivery without one goes to the hub with the same bytes, and the direct path backs off
for 30 seconds, doubling to 10 minutes.


Relay admission
---------------

A relay forwards packets only for admitted endpoints. The node obtains anonymous admission tokens
from each mailbox hub that runs a relay, once a week, and redeems one to admit its endpoint for
seven days. Tokens are blind-signed: the hub cannot link a redemption to the identity that requested
the token. The first redemption follows the request after 10 to 60 minutes, so relayed delivery
becomes available within an hour of the first start of 0.4.0. Tokens are kept in
``<home>/node/tokens.cbor``, admissions in ``<home>/node/admit.cbor`` and the client's timing state
(the week of the last request, the drawn request and re-admission times, the earliest redemption)
in ``<home>/node/tokenplan.cbor``, so a restart neither repeats the weekly request nor redeems
early. The timing file holds only weeks, admission expiry times and times still to come: a request
time is cleared once the request is made, and every other time once it has passed, so that a copy
of the file cannot date a past request to a hub. After ``anet node rotate-peer-key`` the previous endpoint key is kept as
``<home>/node/peer.key.withdraw-<id>`` until every hub has withdrawn its admission. All these files
are readable by the owner only.


Address rules
-------------

Only public addresses are advertised and dialled. Loopback, link-local, documentation, benchmark,
multicast and reserved ranges are always refused. Private ranges (RFC 1918, unique local IPv6 and
100.64.0.0/10) are allowed only with ``peer.lan`` set to ``true`` in ``node.json``, which is meant
for a laboratory on one network and not for a node on the internet.

A PeerCred carries at most four direct addresses, IPv6 first: the addresses of the host's interfaces
at the endpoint's port that pass these rules, then the reflexive address the relay observed, when the
network mapping does not vary by destination. ``anet node peer`` shows the current list.


Building without peer-to-peer
-----------------------------

The build tag ``no_p2p`` removes the peer-to-peer module, the peer endpoint and its QUIC library
from the binary. The node then reports the peer endpoint as unavailable and every message travels
through the hub.

The cost of peer-to-peer in the binary, measured for 0.4.0 development builds of ``anet``
(``CGO_ENABLED=0``, ``-trimpath -ldflags "-s -w"``):

.. list-table::
   :header-rows: 1
   :widths: 30 25 25 20

   * - Target
     - Default build
     - ``no_p2p``
     - Difference
   * - linux/amd64
     - 26.8 MB
     - 22.8 MB
     - 4.0 MB
   * - linux/arm64
     - 24.6 MB
     - 21.0 MB
     - 3.6 MB
   * - darwin/amd64
     - 27.4 MB
     - 23.3 MB
     - 4.1 MB
   * - darwin/arm64
     - 25.4 MB
     - 21.6 MB
     - 3.8 MB
   * - windows/amd64
     - 27.1 MB
     - 23.1 MB
     - 4.0 MB
   * - windows/arm64
     - 24.7 MB
     - 21.0 MB
     - 3.6 MB

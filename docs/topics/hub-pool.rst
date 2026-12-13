.. _topics-hub-pool:

=====================================
Hub connections and standby mailboxes
=====================================

From ANet 0.4, the node keeps the connections of all its identities to their
hubs in one component, the hub pool. The hub pool receives mail as it arrives,
keeps a verified list of the hubs of the federation, and registers a standby
mailbox at a second hub, so that mail continues to arrive when the home hub of
an identity is unavailable. This page describes how the hub pool connects, how
it chooses and uses standby hubs, and what it reports. The hub side is
described in :ref:`ops-hub` and :ref:`ops-federation`.

.. contents:: On this page
   :local:
   :depth: 2

Connections
===========

The node holds one push connection per hub, whatever the number of identities
it hosts at that hub. The connection is a WebSocket on the path ``/v4/push``
with the subprotocol ``anet.push.v4``; each identity subscribes on it with a
request signed by its current key. Mail is delivered as soon as the hub
accepts it, and each envelope is acknowledged, with its delivery token, once
the receive pipeline of the identity has decided on it.

Before the node signs anything on a connection, it compares the hub identity
that the hub states with the identity it pinned for that hub: the roster
entry for the host it dialled or, for a home hub outside the roster, the hub
identity recorded when the identity joined. A hub that states another
identity is disconnected, the event is counted as ``push-hello-mismatch``,
and nothing is signed. Every subscription is also bound to the host and port
the node dialled, so that a subscription relayed by another server is refused
by the real hub.

Endpoints and fallback
----------------------

The node tries the push URLs that the hub publishes in its record, in their
order, and otherwise the API host of the hub. When every URL has refused the
WebSocket upgrade twice in a row, for example because a proxy on the path does
not pass WebSocket, the node changes to long polling: it holds a signed
``POST /relay/poll`` request open for up to 25 seconds and tries WebSocket
again every 10 minutes. A refusal with status 400 and reason ``bad_request``
at the upgrade is reported once in the log, as it usually indicates such a
proxy. A hub that answers 429 or 503 is served by long polling until it has
capacity again.

A home hub that does not accept hub wire 4 (it answers 400
``wire_too_new``) predates ANetHub 0.4.0. The hub pool leaves such a hub to
the identity, which polls it with the protocol of ANet 0.3. The identity
returns to the hub pool after 10 minutes, then after intervals that double up
to six hours, so that a hub upgraded in the meantime is used without a
restart. While the hub refuses wire 4 the identity has no push delivery and no
standby mailbox.

Health states
-------------

Each hub of the pool has one of three states:

``up``
   The push connection is established.

``degraded``
   The push connection failed, but an HTTPS exchange with the hub succeeded
   within the last 60 seconds (for example, the node is on long polling).

``down``
   Push and HTTPS failed for 60 seconds and in three consecutive attempts.

The states are shown by ``anet status --json`` under ``hubs`` and in the node
status. A hub that goes down also causes the node to refresh the roster.

The hub roster
==============

The roster is the list of the hubs of the federation, signed with the
federation key that is compiled into the ``anet`` binary. The node fetches it
from the seed hubs and from the mailbox hubs of its identities, never from
other hosts, and accepts a roster only when its signature and sequence number
verify. A refresh asks two different roster hubs; with one answer the roster
is provisional and the node asks again every 10 minutes. Without a refresh
trigger, the roster is refreshed every six hours.

With the roster, the node also receives the signed records of the hubs: their
push URLs, their standby policy and their weekly token keys. A record is
attributed to the roster hub the node asked, never to a value contained in the
answer, so that a hub cannot confirm its own token key.

The held roster is stored in ``hubs.json`` in the node directory. When a hub
serves a roster that the federation keys of the binary do not verify, the node
keeps its current roster and ``anet doctor`` reports ``roster key transition
missed``. The remedy is ``anet update``.

.. _topics-hub-pool-standby:

Standby mailboxes
=================

A standby hub holds a second mailbox for an identity. Senders whose own hub
cannot reach the home hub of the identity deliver to the standby hub instead,
and the node collects from both. The setting ``standby_hubs`` in
``config.json`` controls the choice (see :ref:`reference-config`):

* With ``"auto"``, the default, the node chooses one standby hub from the
  roster and the records alone, without contacting any candidate: a roster
  hub with the mailbox role whose record accepts standby registrations,
  preferably in another region than the home hub, ordered by a hash of the
  identity and hub identifiers. The choice is kept for a week and replaced
  earlier only when the hub has been down for more than 24 hours, closes its
  standby registrations or leaves the roster.

* With a list, the node uses the one or two hubs listed.

The node registers the standby mailbox with ``POST /v4/mailbox/standby``,
carrying the key history, the current key set and a fresh witness notice of
the identity, and repeats the registration once per UTC day at a random time
of that day. After a key event the registration is sent again once the witness
has issued a notice about the new key state; it is not sent again while the
standby hub already holds the current key history.

The registration carries no withdrawn delivery credentials. After the first
registration that a standby hub accepts, and after a registration that follows
a gap (the hub had lost the mailbox, or its expiry had passed), the node
queues for that hub every withdrawal that the hubs still hold, before it
collects from the hub (counter ``standby-live-revoke``).

Key sets, key history updates and withdrawn delivery credentials that the
identity publishes at its home hub are also queued for every standby hub, in a
persistent queue per hub under ``hubq`` in the data directory of the identity,
and are retried until the hub accepts them. Until a standby hub has confirmed
the withdrawal of a delivery credential, an envelope it hands over under that
credential is refused (counter ``cap-revoked-pending-standby``). A withdrawal
that a standby hub refuses stays queued and continues to be retried at the
longest interval, while the publications queued behind it are sent; ``anet
doctor`` reports it under ``standby.revocations`` until the hub accepts it.

Managing standby hubs
---------------------

``anet hub standby`` shows and changes ``standby_hubs`` for the selected
identity:

.. list-table::
   :header-rows: 1
   :widths: 35 65

   * - Command
     - Effect
   * - ``anet hub standby list``
     - Shows the setting and each standby hub with its state and whether it
       has accepted the registration.
   * - ``anet hub standby add <url>``
     - Adds a hub to the list (an automatic choice becomes a list of one).
       The hub must be a roster hub with the mailbox role, other than the
       home hub and not excluded in ``node.json``; at most two hubs are
       listed.
   * - ``anet hub standby remove <url>``
     - Removes a hub from the list. Removing the automatically chosen hub
       sets the list to ``[]``, which means no standby hub.
   * - ``anet hub standby auto``
     - Returns to the automatic choice.

When the identity runs in a node, the change takes effect at once. A new
standby hub is registered and the outcome is printed. A hub that is no longer a
standby is first drained: the node reads the standby mailbox from its start,
passes each envelope to the receive pipeline and acknowledges what it
accepts. It then leaves the hub with ``POST /v4/mailbox/standby:leave``. The
hub deletes envelopes that the pipeline still defers together with the
mailbox, and the command prints their number. If the drain or the leave fails,
the node keeps collecting from the hub and tries the drain and the leave again
at increasing intervals until they succeed, also after a restart (the pending
leaves are kept in ``hubq/leaving.json``). With ``--json`` the command prints the answer of the daemon. When
the identity is not running in a node, the setting applies at its next start.

Failover
--------

A send goes through the home hub while it is up or degraded. When the home hub
is down, sends go through the standby hubs of the identity, then through the
hubs in ``node.json`` ``hubs.prefer``, then through any other roster mailbox
hub that is up. A first contact with a new peer requires a session at the home
hub and therefore waits until the home hub is reachable again. The delivery
status of a message is asked at the hub that received it, and a message is
sent again only after that hub has reported that it no longer holds it.

The recipient side fails over as well. The grants that an identity issues to
its contacts carry its standby hubs (grant key 8). Each send names the home
hub of the recipient in ``X-ANet-Home``. When a hub answers 502
``home_unreachable``, or when the node of the sender sees the home hub of the
recipient as down, the next attempt names the first standby hub of the
recipient instead, then the second, then the home hub again, in turn. An
accepted message returns the sequence to the home hub. One-shot grants carry
no standby hubs, so that only contacts learn them.

Epoch keys of the mailbox are deleted only when every mailbox hub of the
identity, the home hub and each standby hub, has been drained since the key
was replaced.

Delivery status
===============

At the first status check after a message is handed to a hub, two seconds
later, the node opens a watch connection (``/v4/watch``, subprotocol
``anet.watch.v4``) for that message on the anonymous side, without any identity
header, instead of asking. The status schedule is suspended while the watch is
open, for at most 15 minutes after the hand-over. The hub reports the state of
the message as it changes. A ``done`` report whose delivery token verifies
under the keys of the message confirms it (counter ``dack-confirmed-watch``),
and the node answers with ``got``. When the watch ends without a confirmation,
the schedule resumes; when the hub refuses the watch or closes it early (4503),
the node asks ``POST /relay/status`` once within 60 seconds (counter
``watch-fallback``). Each version of a message is watched once. When an
identity stops, the node closes its watch connections one by one at random
moments over up to 30 seconds, and ends the subscriptions of that identity
only after the last of them has closed.

Counters
========

The hub pool keeps the following counters, which name no agent, message or
token:

.. list-table::
   :header-rows: 1
   :widths: 35 65

   * - Counter
     - Meaning
   * - ``push-hello-mismatch``
     - A hub stated another hub identity than the pinned one; nothing was signed.
   * - ``push-clock-skew``
     - A subscription was refused while the clock of the hub differed from the
       node clock by more than five minutes.
   * - ``push-upgrade-refused``
     - A WebSocket upgrade was refused with 400 ``bad_request``.
   * - ``push-bye``
     - The hub ended a connection with ``bye``, or closed it with 4503.
   * - ``push-resub``
     - A subscription that the hub ended was renewed at once.
   * - ``longpoll-fallback``
     - A hub was changed to long polling.
   * - ``watch-refused``
     - A watch was refused or closed early; the node used ``/relay/status``.
   * - ``roster-key-void``
     - A roster was refused under the federation key state of the binary.
   * - ``record-equivocation``
     - A hub record changed a token key already held for the same week.
   * - ``hub-kel-fork``
     - Two key histories served for one hub fork.
   * - ``standby-posted``, ``standby-failed``
     - Standby registrations accepted and refused.
   * - ``hubq-done``, ``hubq-dropped``
     - Queued publications that a standby hub accepted, and key sets or key
       history updates that it refused permanently.
   * - ``cap-revoked-pending-standby``
     - An envelope was refused because a standby hub had not yet confirmed a
       withdrawal.
   * - ``hub-wire3``
     - A hub refused hub wire 4.
   * - ``push-window-exceeded``
     - A hub sent more undecided mail than its flow-control window allows
       (1,000 envelopes or 16 MiB); the connection was closed.
   * - ``hubq-revoke-refused``
     - A standby hub refused a queued withdrawal; it stays queued.
   * - ``standby-left``
     - Standby mailboxes left after ``anet hub standby``.
   * - ``standby-live-revoke``
     - Withdrawals queued for a standby hub after its first registration, or
       after a registration that follows a gap.
   * - ``deferred-gone``
     - Deferred envelopes that two consecutive requests to offer them again
       did not return; the node no longer waits for them.

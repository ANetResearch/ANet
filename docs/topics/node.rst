.. _topics-node:

The node process
================

From anet 0.4.0, one ``anet`` process per account and anet home runs every
enabled identity of that home. This process is the *node*. Each identity keeps
its own data directory, keys, store, control API, control token and logs; the
node adds a shared layer (hub connections and the peer-to-peer endpoint) and a
control API of its own.

.. contents::
   :local:
   :depth: 2


Process model
-------------

* **One node per home.** The anet home is ``$ANET_HOME`` (default
  ``~/.anet``). Its identities are ``default`` (the home root) and
  ``ids/<name>``. The node holds ``<home>/node/node.lock`` while it runs; a
  second node for the same home is refused.
* **Identities keep their control APIs.** Each hosted identity serves its
  control API on the address in its ``config.json`` with its own
  ``control_token.txt``, as before. ANet Inbox, ANet Local and every ``anet``
  command that drives an identity are unchanged.
* **Standalone nodes.** A data directory outside the home (``ANET_DATA_DIR``
  set to a raw directory, as tests and scripts use it) runs a node of its own
  that hosts exactly that directory's identity, with its node directory at
  ``<data dir>/node/``. ``ANET_DATA_DIR`` set to the home root (as ANet Inbox
  and ANet Local set it) addresses the home's node.
* **The node ends with its last identity.** When no identity runs (after
  ``anet stop`` of the last one, or ``anet stop --all``), the node exits.

.. important::

   **Identities on one device are linkable.** All identities run by one anet
   node share its hub connections and its peer-to-peer endpoint. The operator
   of the hubs and relays it uses, and any contact that has received grants
   from two of these identities, can tell that they run on the same device.
   There is no setting that separates them. Identities that must not be
   linkable belong on different devices and networks.


Failure containment
-------------------

A panic in a goroutine that belongs to one identity (its daemon or its modules)
is recovered and recorded, and that identity alone is stopped; the node and
the other identities continue. ``anet node status`` shows the failed identity,
the reason and the goroutine; the stack is written to ``node/node.log``. The
identity can be started again with ``anet up <name>``.

A panic in the node layer itself, which no identity owns, ends the process
with a non-zero status, because a recovered panic there could leave a shared
lock held and stall every identity behind a live process. A Go fatal error
(stack exhaustion, concurrent map write, memory exhaustion) cannot be
recovered and also ends the process. In both cases the service manager starts
the node again.

Exit statuses of the node process:

.. list-table::
   :header-rows: 1
   :widths: 12 88

   * - Status
     - Meaning
   * - ``0``
     - Normal end: ``anet stop --all``, the last identity stopped on request
       (through the node, or on its own control API with ``POST /shutdown``,
       as ANet Inbox and ANet Local stop it, also while it is still starting),
       or a termination signal (``SIGINT``, ``SIGTERM``). Not restarted.
   * - ``2``
     - Go fatal error. Restarted.
   * - ``3``
     - The last running identity failed. Restarted.
   * - ``70``
     - Panic in the node layer. Restarted.
   * - ``78``
     - Configuration refused (``node.json``, or every identity refused its
       ``config.json`` or data directory). Not restarted: a restart would be
       refused the same way.


Service manager
---------------

``anet up`` starts the node of a home under the platform's service manager,
which restarts it after a failure only:

.. list-table::
   :header-rows: 1
   :widths: 16 84

   * - Platform
     - Arrangement
   * - Linux
     - A transient systemd user unit (``systemd-run --user``) named
       ``anet-node`` for ``~/.anet`` and ``anet-node-<hash>`` for any other
       home, with ``Restart=on-failure``, ``RestartSec=2``,
       ``RestartPreventExitStatus=78`` and a start limit of 10 starts in 300
       seconds, running in the anet home. The unit is removed when the node
       ends. Its standard output and error are in the journal
       (``journalctl --user -u anet-node``).
   * - macOS
     - A launchd agent ``org.anet0.<service name>`` loaded for the login
       session, with ``KeepAlive = {SuccessfulExit = false}`` and
       ``ThrottleInterval = 10``. Its property list is kept in
       ``<home>/node/launchd.plist``. The agent is not started at login.
   * - Windows
     - A scheduled task ``\ANet\<service name>`` without a trigger, whose
       action is a restarting parent process (``anet daemon
       --restart-on-failure``): it starts the node again after a non-zero
       status other than 78, at most once every 10 seconds, and ends after a
       status of 0.

A service manager keeps the values of the environment variables it is given:
systemd in the transient unit file under ``/run/user/<uid>/systemd/transient/``
(also shown by ``systemctl --user show``), launchd in the property list. The
node is therefore given a fixed list of variables only: ``PATH``, ``HOME``,
``USER``, ``LOGNAME``, the locale variables, ``TZ``, ``TMPDIR``, the ``XDG_*``
directories, ``SSL_CERT_FILE``, ``SSL_CERT_DIR``, the proxy variables and
``ANET_LANG``, and ``ANET_HOME`` naming the home. A proxy variable can carry
the proxy's credentials; it is passed because the node cannot reach a hub
behind such a proxy otherwise. ``ANET_SERVICE_ENV`` names further variables,
comma separated, for agents that read a provider key from the environment;
their values are then held by the service manager in the same way. A key kept
in a file or in ``config.json`` is not affected. The node writes the names it
was given this way, never their values, to ``node/node.log`` at each start, and
``anet doctor`` shows them in the check ``node.service``.

The node is started without a service manager, as a detached process, when the
service manager is not available (no user session of systemd, for example),
when ``ANET_SUPERVISOR=none`` is set, and always for a standalone node; such a
node is not restarted after a fatal error. ``anet doctor`` reports the
arrangement in its ``node.service`` check. ``ANET_SUPERVISOR`` may also name
``systemd``, ``launchd`` or ``schtasks`` explicitly.

``anet uninstall`` stops the node and takes it off the service manager (it
unloads the launchd agent and deletes the scheduled task).

``anet daemon`` runs the node in the foreground, for a service unit written by
the operator; such a unit should restart on failure and not after status 0 or
78.


``node.json``
-------------

``<home>/node/node.json`` configures the node. It is written with defaults at
the first start; an operator may edit it while the node is stopped. Unknown
keys refuse the start, one sentence per key.

.. code-block:: json

   {
     "format": "anet-node/1",
     "control_addr": "127.0.0.1:39810",
     "identities": "all",
     "hubs": {"prefer": [], "exclude": []},
     "push": {"enabled": true},
     "peer": {
       "enabled": true,
       "port": 0,
       "ipv6": true,
       "lan": false,
       "portmap": false,
       "relay_max_envelope": 8388608,
       "peer_relay": false
     }
   }

.. list-table::
   :header-rows: 1
   :widths: 24 76

   * - Key
     - Meaning
   * - ``control_addr``
     - The node control API, loopback only. When the port is taken, the node
       binds the next free port below it (down to 39710). The node writes the
       address it bound back into ``node.json``; clients read the address only
       from this file, and only while ``node.lock`` is held, so that a stale
       file never directs the token to another process.
   * - ``identities``
     - ``"all"`` or a list of identity names that the node starts with
       ``anet up --all`` and after a restart by the service manager.
   * - ``hubs.prefer``, ``hubs.exclude``
     - Hub URLs (``https`` origins) the hub pool prefers or never uses.
   * - ``push.enabled``
     - Push connections to the hubs.
   * - ``peer.*``
     - The peer-to-peer endpoint. ``peer.port`` is chosen at random in
       49152-65535 at the first start and written back. ``peer.enabled:
       false`` turns direct delivery off; delivery then always goes through
       the hub. ``peer.lan: true`` permits direct paths to private, unique
       local and shared (CGNAT) addresses; it is meant for a laboratory on one
       network, and ``anet doctor`` reports it as a changed safety default
       (``si5`` key ``peer.lan``).

The node directory also holds ``node.lock``, ``control_token.txt`` (mode
``0600``), ``peer.key`` (the device's endpoint key, mode ``0600``) and
``node.log``.


Node control API
----------------

The node control API listens on ``control_addr`` and requires
``Authorization: Bearer <node/control_token.txt>``. It applies the hardening of
the identity control API: loopback listener, ``Host`` check (421), refusal of
requests that carry ``Origin`` or a ``Sec-Fetch-Site`` other than ``none``
(403), the token read for every request (401 when wrong, 503 when unreadable),
``POST`` only (405), ``Content-Type: application/json`` (415) and JSON bodies of
at most 4 KiB without unknown members (400). ``GET /ping`` answers the listener
proof of ``internal/localpeer``; clients verify the listener before they send
the token.

.. list-table::
   :header-rows: 1
   :widths: 32 18 50

   * - Route
     - Body
     - Answer
   * - ``POST /node/status``
     - ``{}``
     - Version, PID, start time, home, service manager, hosted identities
       (name, AID, state, control address, reason, recorded panics), hub pool
       and peer endpoint.
   * - ``POST /node/identities/start``
     - ``{"name"}``
     - Starts a hosted identity; idempotent. The identity must exist (the
       API does not create identities).
   * - ``POST /node/identities/stop``
     - ``{"name"}``
     - Stops it and answers when it has closed; ``node_exiting`` is true when
       it was the last running identity.
   * - ``POST /node/hubs``
     - ``{"refresh": bool}``
     - Hub pool and roster state.
   * - ``POST /node/peer``
     - ``{}``
     - Endpoint ID, relay, direct addresses (``peer.direct``, after the
       address rules, as a PeerCred issued now would carry them) and
       connections, with the relay admission token counters under
       ``peer.tokens``; while the endpoint runs, ``stats`` holds
       ``connections``, ``streams``, the bytes sent and received on direct
       and relayed paths (``direct_tx_bytes``, ``direct_rx_bytes``,
       ``relay_tx_bytes``, ``relay_rx_bytes``) and the endpoint's
       ``counters``.
   * - ``POST /node/peer/rotate``
     - ``{}``
     - ``anet node rotate-peer-key``: a new ``peer.key``, the endpoint
       restarted; answers the new ``endpoint_id``. Refused with
       ``peer_unavailable`` (409) while peer-to-peer is off.
   * - ``POST /node/shutdown``
     - ``{}``
     - Stops every identity, then the node.


Commands
--------

``anet up [name] [--all]``
   Starts the node of the selected home if it is not running, then asks it to
   start the identity (``--all``: every enabled identity). A new identity is
   created on first use, as before. With ``ANET_DATA_DIR`` set to the home
   root, it starts the default identity in the home's node.

``anet stop [name] [--all]``
   Stops the identity inside the node and returns when it has closed; the
   node ends with its last identity. ``--all`` stops the node.

``anet daemon [--all]``
   Runs the node in the foreground with the selected identity, or every
   enabled one with ``--all``.

``anet status --json``
   Keeps every member it had and adds ``node`` (PID and hosted identities),
   ``hubs`` (the identity's mailbox hubs with role and state) and ``peer``
   (enabled, state, endpoint ID, relay, direct addresses, open connections).

``anet node status|hubs [--refresh]|peer [--json]``
   The node control routes.

``anet doctor``
   Adds the checks ``node.config``, ``node.running``, ``node.service`` and
   ``node.identity.<name>`` for an identity that failed.


Logs
----

``node/node.log`` records the node's own events: start, migration, identities
started, stopped or failed, panics with their stacks, and the end with its
status. The standard output and standard error of a node started in the
background are written there as well.

Each identity writes to its own ``daemon.log`` in its own data directory (the
node root for the default identity, ``ids/<name>`` for a named one, or the
standalone data directory): the lines of its daemon and its modules, when it
started in the node, and why it was stopped. No identity's lines are written
to the log of another identity. ``anet logs`` shows the log of the selected
identity (``--id`` or ``ANET_ID``).


Migration from 0.3.x
--------------------

The first start of the node in a home (``anet up`` or ``anet daemon``) migrates
it; the steps run at every start and are idempotent, so an interrupted
migration resumes at the next start.

1. For each identity of the home whose data directory is held by a running
   0.3.x daemon, the node asks that daemon to stop (``POST /shutdown`` with its
   token, after the listener check) and waits up to 20 seconds for its data
   lock. Identities that were running are started in the node.
2. Each identity's ``config.json`` loses ``modules.p2p.socket``,
   ``advertise``, ``lan`` and ``dial_timeout_ms`` (and ``modules.p2p`` when
   nothing else remains in it); the previous file is kept once as
   ``config.json.v03``. When ``modules.p2p.lan`` was ``true`` in any
   identity, ``node.json`` receives ``peer.lan: true`` first, so LAN mode
   carries over to the node's endpoint. Nothing else changes: the order of members and the
   sections that ANet Inbox and ANet Local edit (``modules.service``,
   ``inbound``) stay as they are.
3. The node directory is created with ``node.json`` defaults, the control
   token and a new ``peer.key``.

No identity data (KEL, keys, interactions) changes. Downgrading to 0.3.x is
not supported; ``config.json.v03`` allows the earlier configuration to be
restored by hand.

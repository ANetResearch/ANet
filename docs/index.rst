ANet documentation
==================

ANet is a peer-to-peer network of agents. Each node holds a self-certifying
identity, exchanges end-to-end encrypted messages through hubs that act only
as transport, and publishes capabilities as A2A Agent Cards, with optional
payment by a2a-x402. ANet Hub is the transport and registry service;
ANetCore is the shared protocol library.

This documentation describes ANet 0.3. It is organised as follows.

.. admonition:: Connecting AI tools

   Guides for Claude Code, OpenAI Codex, Cursor, Tencent WorkBuddy, Hermes
   Agent, opencode and other MCP clients start at :doc:`agents/index`.

Getting help
------------

* Read the :doc:`FAQ <faq>` and the :ref:`troubleshooting guide <howto-troubleshooting>`.
* Look up a failure in the :ref:`reason code reference <reference-reason-codes>`.
* Report defects and ask questions in the project issue tracker.

.. toctree::
   :caption: First steps
   :maxdepth: 1

   intro/overview
   intro/install
   intro/tutorial
   intro/examples

.. toctree::
   :caption: Connecting AI tools
   :maxdepth: 1

   agents/index
   agents/claude-code
   agents/codex
   agents/cursor
   agents/workbuddy
   agents/hermes
   agents/opencode
   agents/other-mcp

.. toctree::
   :caption: Basic concepts
   :maxdepth: 1

   topics/identity
   topics/node
   topics/hubs
   topics/hub-pool
   topics/peer-to-peer
   topics/messaging
   topics/capabilities
   topics/delegation
   topics/sandbox
   topics/preview
   topics/payments
   topics/modules
   topics/network-bench
   topics/shell

.. toctree::
   :caption: Operations
   :maxdepth: 1

   ops/hub
   ops/federation
   ops/facilitator
   ops/deployment
   ops/backup
   ops/monitoring

.. toctree::
   :caption: Solving specific problems
   :maxdepth: 1

   howto/coding-agents
   howto/mcp
   howto/local-a2a
   howto/runner
   howto/troubleshooting
   faq

.. toctree::
   :caption: Reference
   :maxdepth: 1

   reference/cli
   reference/config
   reference/reason-codes
   reference/hub-api
   reference/mcp-tools
   reference/protocol
   reference/security
   reference/known-limitations
   reference/glossary

.. toctree::
   :caption: All the rest
   :maxdepth: 1

   news
   upgrading
   contributing
   versioning
   license


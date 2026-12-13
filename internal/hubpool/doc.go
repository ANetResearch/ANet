// Package hubpool is the node's hub pool (connectivity v2, sections 3.1 to 3.4, client side;
// work package D2): one push connection per hub carrying every identity homed or on standby
// there, the watch connections of handed rows, the long-poll fallback, the endpoint ladder, the
// health state of each hub, the roster cache with its federation key state, the standby
// mailboxes and the persistent per-hub publication queues. It implements nodesvc.HubPool.
//
// Security-relevant rules, each implemented in one place:
//
//   - The hub AID a sub frame is signed for is never taken from the hub (SR-1): it is the AID
//     the node pinned for the URL it dialled (pinnedAID), and a hello naming another hub closes
//     the connection with 4400 before anything is signed (push.go, onHello).
//   - Every sub signature is bound to the dialled authority (authorityOf) and to the connection's
//     nonce (relayauth.PushBody).
//   - Every record passed to fedroster.VerifyRecord carries as source the roster hub whose API
//     host answered the request over the authenticated connection, never a value from the answer
//     (roster.go, sourceOf; TestRecordSourceIsTheAnsweringHub).
//   - Every request goes on the side hubapi.Routes gives its route (http.go, transmit): the push
//     connection and the signed requests on the signed side, the watch connections, the status
//     queries and the roster reads on the anonymous side, with separate transports and no TLS
//     session shared between them (SI-13, SSR-D25).
//   - Nothing is logged under an AID, rid, handle or dack (DLV-H-6): log lines name hubs by host.
//
// Every goroutine is started with internal/safego: node-layer work under the node's context,
// work for one identity (its receive pipeline) under the identity's context (SR-14).
package hubpool

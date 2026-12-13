package hubpool

import (
	"sort"
	"sync"
)

// Counters of the pool (3.1, 3.3.4, 3.4.3). They name no AID, rid, handle or dack.
const (
	cntHelloMismatch      = "push-hello-mismatch"  // a hello named another hub; nothing was signed
	cntClockSkew          = "push-clock-skew"      // unauthorized while hello.ts was off by more than 5 min
	cntPushConnected      = "push-connected"       // push connections established
	cntPushUpgradeFailed  = "push-upgrade-failed"  // upgrades that failed (connect, TLS, non-101)
	cntPushNoUpgrade      = "push-upgrade-refused" // 400 bad_request at upgrade (a proxy without WebSocket)
	cntPushBye            = "push-bye"             // bye frames, and 4503 closes without one
	cntPushBadFrame       = "push-bad-frame"       // frames from the hub that failed strict decoding
	cntPushSubFallback    = "push-sub-longpoll"    // a refused subscription fell back to long poll
	cntPushWindow         = "push-window-exceeded" // a hub sent beyond its flow-control window
	cntPushSubErr         = "push-sub-err"         // sub_err frames
	cntPushResub          = "push-resub"           // immediate re-sub after a sub_err
	cntPushMoved          = "push-moved"           // moved frames
	cntPushMail           = "push-mail-items"      // mail items received
	cntPushLarge          = "push-large-fetch"     // large envelopes fetched by poll
	cntPushLargeGone      = "push-large-gone"      // an announced large row was gone at fetch
	cntDeferredGone       = "deferred-gone"        // deferred rows two redo rounds missed; forgotten (review R-2)
	cntLongPoll           = "longpoll-requests"    // long polls made
	cntLongPollFallback   = "longpoll-fallback"    // switches of a hub to long poll
	cntWatchOpened        = "watch-opened"         // watch connections opened
	cntWatchRefused       = "watch-refused"        // watches refused or closed early (fallback)
	cntRosterAccepted     = "roster-accepted"      // rosters accepted
	cntRosterRefused      = "roster-refused"       // roster answers refused
	cntRosterKeyVoid      = "roster-key-void"      // roster key transition missed
	cntRecordRefused      = "record-refused"       // records refused
	cntRecordEquivoc      = "record-equivocation"  // a record changed a stored token key
	cntKELFork            = "hub-kel-fork"         // two KELs of one hub fork
	cntStandbyPosted      = "standby-posted"       // standby registrations accepted
	cntStandbyFailed      = "standby-failed"       // standby registrations refused or failed
	cntStandbyRepost      = "standby-repost"       // registrations re-posted after a key event (rev 5)
	cntStandbyLeft        = "standby-left"         // standby mailboxes left (anet hub standby)
	cntStandbyLiveRevoke  = "standby-live-revoke"  // live revocations queued for a newly registered standby (review N-1)
	cntQueueDone          = "hubq-done"            // queued publications a hub accepted
	cntQueueDropped       = "hubq-dropped"         // queued publications a hub refused for good
	cntQueueRevokeRefused = "hubq-revoke-refused"  // a standby refused a revocation; it stays pending
	cntHubAIDMismatch     = "hub-aid-mismatch"     // an identity pinned another AID for a roster hub
	cntStateUp            = "hub-state-up"         // state changes to up
	cntStateDegraded      = "hub-state-degraded"   // state changes to degraded
	cntStateDown          = "hub-state-down"       // state changes to down
	cntRevokedPending     = "cap-revoked-pending-standby"
	cntHubWire3           = "hub-wire3" // a hub refused hub wire 4 (wire_too_new)
)

type counters struct {
	mu sync.Mutex
	m  map[string]uint64
}

func (c *counters) add(name string, n uint64) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]uint64{}
	}
	c.m[name] += n
	c.mu.Unlock()
}

func (c *counters) inc(name string) { c.add(name, 1) }

func (c *counters) get(name string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[name]
}

func (c *counters) snapshot() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint64, len(c.m))
	keys := make([]string, 0, len(c.m))
	for k := range c.m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out[k] = c.m[k]
	}
	return out
}

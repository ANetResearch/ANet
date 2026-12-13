package hubpool

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// Transports of a hub (nodesvc.IdentityHub.Transport).
const (
	transportPush     = "push"
	transportLongPoll = "longpoll"
	transportNone     = "none"
	// transportWire3: the hub refused hub wire 4 (400 wire_too_new): a hub older than ANetHub
	// 0.4.0. The pool leaves it alone and the identity's daemon polls it over wire 3.
	transportWire3 = "wire3"
)

// hub is one hub of the pool: its health, its endpoint ladder and the driver that keeps its push
// connection (or its long polls) for the identities it carries.
type hub struct {
	p   *Pool
	key string // API base (hubKey)
	url string
	hl  health
	bo  backoff

	mu        sync.Mutex
	aid       string
	subs      map[string]*subscription // by identity name
	transport string
	urls      []string // push URLs in preference order (the record's, or the default)
	fails     []int
	idx       int
	lpUntil   time.Time // on long poll until this time (the next WebSocket round)
	wsRound   int       // URLs left to try in a WebSocket round from long poll
	noUpgrade bool      // a 400 at upgrade was reported (a proxy without WebSocket)
	wire3     time.Time // until then the hub is left to the daemon's wire-3 loop (it refused wire 4)
	wake      chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
	conn      *pushConn
}

func newHub(p *Pool, key string) *hub {
	h := &hub{p: p, key: key, url: key, subs: map[string]*subscription{}, wake: make(chan struct{}, 1),
		done: make(chan struct{}), transport: transportNone}
	h.hl.window = p.timing.HealthWindow
	h.bo.steps = p.timing.BackoffSteps
	return h
}

// start pins the hub's AID, reads its push URLs and runs its driver under the node's context.
// It is called without the pool's lock.
func (h *hub) start() {
	h.refreshPin()
	ctx, cancel := context.WithCancel(h.p.ctx)
	h.mu.Lock()
	h.cancel = cancel
	h.mu.Unlock()
	safego.Go(h.p.ctx, "hubpool.hub", func() {
		defer close(h.done)
		h.run(ctx)
	})
}

// stop ends the driver; its push connection closes with 1000.
func (h *hub) stop() {
	h.mu.Lock()
	c := h.cancel
	h.mu.Unlock()
	if c != nil {
		c()
	} else {
		select {
		case <-h.done:
		default:
			close(h.done)
		}
	}
}

func (h *hub) poke() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// pinned is the hub's pinned AID ("" when none is known yet).
func (h *hub) pinned() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.aid
}

// refreshPin re-reads the pinned AID and the push URLs after a roster change.
func (h *hub) refreshPin() {
	aid := h.p.pinnedAID(h.key)
	urls := h.p.pushURLsFor(h.key)
	h.mu.Lock()
	changed := aid != h.aid
	old := h.aid
	h.aid = aid
	var conn *pushConn
	if changed && old != "" {
		// The hub's AID changed under an open connection (a roster change): the connection,
		// signed for the old AID, ends, and every subscription starts again with the cursors,
		// drained rounds and revocation lookups of the new AID (review L-6).
		for name, s := range h.subs {
			h.subs[name] = newSubscription(h, s.m, s.role)
		}
		conn = h.conn
	}
	h.mu.Unlock()
	if conn != nil {
		conn.cancel()
	}
	h.setURLs(urls)
	if changed {
		h.poke()
	}
}

// inRoster reports whether the hub is a roster hub (its AID pinned by the roster).
func (h *hub) inRoster() bool {
	if rs := h.p.rosterState(); rs != nil {
		if r := rs.current(); r != nil {
			return r.entryByKey(h.key) != nil
		}
	}
	return false
}

func (h *hub) setURLs(urls []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	same := len(urls) == len(h.urls)
	for i := 0; same && i < len(urls); i++ {
		same = urls[i] == h.urls[i]
	}
	if same {
		return
	}
	h.urls = append([]string(nil), urls...)
	h.fails = make([]int, len(urls))
	h.idx = 0
}

// setMembers sets the identities the hub carries (called under p.mu).
func (h *hub) setMembers(names map[string]string, members map[string]*member) {
	h.mu.Lock()
	changed := false
	for name, role := range names {
		m := members[name]
		s := h.subs[name]
		if s == nil || s.m != m {
			h.subs[name] = newSubscription(h, m, role)
			changed = true
		} else if s.role != role {
			s.role = role
			changed = true
		}
	}
	for name := range h.subs {
		if _, ok := names[name]; !ok {
			delete(h.subs, name)
			changed = true
		}
	}
	h.mu.Unlock()
	if changed {
		h.poke()
	}
}

// subsSnapshot are the subscriptions, ordered by identity name.
func (h *hub) subsSnapshot() []*subscription {
	roster := h.inRoster()
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*subscription, 0, len(h.subs))
	for _, s := range h.subs {
		if !roster && s.role == roleHome && s.m.homeAID != "" && h.aid != "" && s.m.homeAID != h.aid {
			// A hub outside the roster pinned at join by another identity as another AID: this
			// identity signs nothing for an AID it did not pin (review L-4).
			if !s.pinRefused {
				s.pinRefused = true
				h.p.cnt.inc(cntHubAIDMismatch)
				h.p.logf("hubpool: %s: %s was pinned as another hub by another identity of this node; this identity is not subscribed there", s.m.name, hostOf(h.key))
			}
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].m.name < out[j].m.name })
	return out
}

func (h *hub) setTransport(t string) {
	h.mu.Lock()
	h.transport = t
	h.mu.Unlock()
}

func (h *hub) transportNow() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.transport
}

// noteHealth applies a state change, if any.
func (h *hub) noteHealth(s nodesvc.HubState, changed bool) {
	if changed {
		h.p.hubStateChanged(h, s)
	}
}

// https records one HTTPS exchange with the hub in its health.
func (h *hub) https(ok bool) {
	s, ch := h.hl.https(ok, h.p.now())
	h.noteHealth(s, ch)
}

// status is the hub's line of POST /node/hubs.
func (h *hub) status() nodesvc.HubStatus {
	st, since := h.hl.snapshot()
	hs := nodesvc.HubStatus{AID: h.pinned(), URL: h.url, State: st, Since: since, Transport: h.transportNow()}
	for _, s := range h.subsSnapshot() {
		hs.Identities = append(hs.Identities, s.m.name)
	}
	if rs := h.p.rosterState(); rs != nil {
		if r := rs.current(); r != nil {
			if e := r.entryByKey(h.key); e != nil {
				hs.Roles = append(hs.Roles, e.Roles...)
			}
		}
	}
	return hs
}

// run is the hub's driver (3.1.7): WebSocket on each push URL in order; after two failed
// upgrades in a row on every URL, long poll on the API URL, with WebSocket retried every
// 10 minutes.
func (h *hub) run(ctx context.Context) {
	tick := time.NewTicker(max(h.p.timing.HealthWindow/4, 10*time.Millisecond))
	defer tick.Stop()
	for ctx.Err() == nil {
		subs := h.subsSnapshot()
		if until := h.wire3Until(); h.p.now().Before(until) {
			// A hub of an older wire: tried again after an hour, in case it was upgraded.
			h.setTransport(transportWire3)
			if !h.sleep(ctx, until.Sub(h.p.now()), tick) {
				return
			}
			continue
		}
		if len(subs) == 0 || h.pinned() == "" {
			h.setTransport(transportNone)
			if !h.sleep(ctx, time.Minute, tick) {
				return
			}
			continue
		}
		now := h.p.now()
		h.mu.Lock()
		lp := !h.p.cfg.Push || now.Before(h.lpUntil)
		until := h.lpUntil
		h.mu.Unlock()
		if lp {
			if !h.p.cfg.Push {
				until = now.Add(24 * time.Hour)
			}
			h.runLongPoll(ctx, until)
			continue
		}
		res := h.runPush(ctx)
		if ctx.Err() != nil {
			return
		}
		if !h.sleep(ctx, h.afterPush(res), tick) {
			return
		}
	}
}

// wire3Until is when the hub is tried at wire 4 again after it refused it (zero: it did not).
func (h *hub) wire3Until() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wire3
}

// markWire3Locked records a 400 wire_too_new: the hub is older than hub wire 4. The caller holds
// h.mu.
func (h *hub) markWire3Locked() {
	now := h.p.now()
	if !now.Before(h.wire3) {
		h.p.logf("hubpool: %s does not speak hub wire 4 (400 wire_too_new); it is polled over wire 3 until it is upgraded", hostOf(h.key))
		h.p.cnt.inc(cntHubWire3)
	}
	h.wire3 = now.Add(time.Hour)
}

// sleep waits d (or a wake-up) and re-evaluates the health on the way; false when ctx ended.
func (h *hub) sleep(ctx context.Context, d time.Duration, tick *time.Ticker) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		case <-h.wake:
			return true
		case <-tick.C:
			s, ch := h.hl.tick(h.p.now())
			h.noteHealth(s, ch)
		}
	}
}

// pushResult is how one push attempt ended.
type pushResult struct {
	established bool
	status      int           // HTTP status of a refused upgrade, 0 for none
	reason      string        // its reason code
	retryAfter  time.Duration // its Retry-After, or the bye's retry_after
	connected   time.Duration // how long the connection lived
	bye         bool          // a bye (or a 4503) asked for back-off
	mismatch    bool          // the hello named another hub
	err         error
}

// afterPush applies the ladder and the backoff to a push attempt and says how long to wait.
func (h *hub) afterPush(res pushResult) time.Duration {
	now := h.p.now()
	s, ch := h.hl.pushFailed(now)
	h.noteHealth(s, ch)
	h.mu.Lock()
	defer h.mu.Unlock()
	if res.established {
		for i := range h.fails {
			h.fails[i] = 0
		}
		h.wsRound = 0
		if res.connected >= h.p.timing.BackoffReset {
			h.bo.reset()
		}
		d := h.bo.next()
		if res.bye && res.retryAfter > d {
			d = res.retryAfter
		}
		return d
	}
	if res.status == 400 && res.reason == "wire_too_new" {
		h.markWire3Locked()
		return 0
	}
	if res.status == 429 || res.status == 503 {
		// A refused push stays on long poll until a slot frees (3.1.2).
		wait := max(res.retryAfter, 10*time.Second)
		h.lpUntil = now.Add(min(wait, h.p.timing.WSRetry))
		h.wsRound = len(h.urls)
		h.p.cnt.inc(cntLongPollFallback)
		return 0
	}
	if res.status == 400 && res.reason == "bad_request" && !h.noUpgrade {
		// A proxy that strips the upgrade: counted as a failed URL and reported once.
		h.noUpgrade = true
		h.p.logf("hubpool: %s refused the WebSocket upgrade (400 bad_request): a proxy on the path may not pass WebSocket; trying the next push URL", hostOf(h.urls[h.idx%max(len(h.urls), 1)]))
	}
	if len(h.urls) == 0 {
		return h.bo.next()
	}
	h.fails[h.idx%len(h.urls)]++
	h.idx = (h.idx + 1) % len(h.urls)
	if h.wsRound > 0 {
		// A WebSocket round from long poll: each URL once, then back to long poll.
		h.wsRound--
		if h.wsRound == 0 {
			h.lpUntil = now.Add(h.p.timing.WSRetry)
			h.wsRound = len(h.urls)
		}
		return 0
	}
	all := true
	for _, f := range h.fails {
		if f < 2 {
			all = false
		}
	}
	if all {
		h.lpUntil = now.Add(h.p.timing.WSRetry)
		h.wsRound = len(h.urls)
		for i := range h.fails {
			h.fails[i] = 0
		}
		h.p.cnt.inc(cntLongPollFallback)
		h.p.logf("hubpool: %s: no push URL took a WebSocket twice in a row; on long poll, WebSocket retried every %s", hostOf(h.url), h.p.timing.WSRetry)
		return 0
	}
	return h.bo.next()
}

// currentURL is the push URL to try next.
func (h *hub) currentURL() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.urls) == 0 {
		return ""
	}
	return h.urls[h.idx%len(h.urls)]
}

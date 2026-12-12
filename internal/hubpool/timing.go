package hubpool

import (
	"crypto/rand"
	"encoding/binary"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// Timing holds the pool's intervals (3.1.5 to 3.4.5). The zero value of a field takes the
// specified default; tests shorten them.
type Timing struct {
	BackoffSteps []time.Duration // reconnect backoff, ±25 % jitter: 1, 2, 4, 8, 16, 32, 60 s
	BackoffReset time.Duration   // connected this long resets the backoff: 5 min
	LongPollWait time.Duration   // wait_ms of a long poll: 25 s
	WSRetry      time.Duration   // WebSocket retried while on long poll: 10 min
	PingIdle     time.Duration   // the node pings after this much silence: 40 s
	Silence      time.Duration   // a silent connection is closed (4408): 60 s
	AckDelay     time.Duration   // acks are sent this long after the first pending one: 200 ms
	RedoEvery    time.Duration   // redo while rows are deferred: 60 s
	NoticeAge    time.Duration   // notice_req when the newest notice is older: 30 min
	HealthWindow time.Duration   // degraded and down windows: 60 s
	DrainEvery   time.Duration   // a drained round is recorded at most this often while idle: 30 s
	Roster       time.Duration   // roster refresh: 6 h, ±10 %
	Provisional  time.Duration   // refresh while only one roster hub answered: 10 min
	WatchSpread  time.Duration   // graceful close spreads watch closes over: 30 s
	QueueSteps   []time.Duration // publication queue retries: as BackoffSteps
	StandbyDay   time.Duration   // one standby re-post per UTC day: 24 h
	LargeFetch   time.Duration   // a large envelope's fetch: 15 min
	Dial         time.Duration   // a WebSocket upgrade: 20 s
}

func (t Timing) withDefaults() Timing {
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	if len(t.BackoffSteps) == 0 {
		t.BackoffSteps = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
			16 * time.Second, 32 * time.Second, 60 * time.Second}
	}
	if len(t.QueueSteps) == 0 {
		t.QueueSteps = t.BackoffSteps
	}
	def(&t.BackoffReset, 5*time.Minute)
	def(&t.LongPollWait, 25*time.Second)
	def(&t.WSRetry, 10*time.Minute)
	def(&t.PingIdle, 40*time.Second)
	def(&t.Silence, 60*time.Second)
	def(&t.AckDelay, 200*time.Millisecond)
	def(&t.RedoEvery, 60*time.Second)
	def(&t.NoticeAge, 30*time.Minute)
	def(&t.HealthWindow, 60*time.Second)
	def(&t.DrainEvery, 30*time.Second)
	def(&t.Roster, 6*time.Hour)
	def(&t.Provisional, 10*time.Minute)
	def(&t.WatchSpread, 30*time.Second)
	def(&t.StandbyDay, 24*time.Hour)
	def(&t.LargeFetch, 15*time.Minute)
	def(&t.Dial, 20*time.Second)
	return t
}

// randFloat is a uniform float in [0, 1) from crypto/rand (the jitter and the random times of
// day must not be predictable by a hub, N-4).
func randFloat() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return float64(binary.BigEndian.Uint64(b[:])>>11) / float64(1<<53)
}

// jitter returns d ± frac.
func jitter(d time.Duration, frac float64) time.Duration {
	return time.Duration(float64(d) * (1 - frac + 2*frac*randFloat()))
}

// backoff is the reconnect backoff of one hub (3.1.7).
type backoff struct {
	steps []time.Duration
	n     int
}

// next is the next delay (with ±25 % jitter) and advances.
func (b *backoff) next() time.Duration {
	d := b.steps[min(b.n, len(b.steps)-1)]
	if b.n < len(b.steps) {
		b.n++
	}
	return jitter(d, 0.25)
}

func (b *backoff) reset() { b.n = 0 }

// health is a hub's state machine (3.3.4).
type health struct {
	mu        sync.Mutex
	state     nodesvc.HubState
	since     time.Time
	lastOK    time.Time // last HTTPS success
	failures  int       // consecutive failures of push and HTTPS
	firstFail time.Time
	pushUp    bool
	window    time.Duration
}

// pushUpNow: the push connection is established.
func (h *health) pushUpNow(now time.Time) (nodesvc.HubState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pushUp, h.failures, h.firstFail = true, 0, time.Time{}
	return h.set(nodesvc.HubUp, now)
}

// pushFailed: the push connection failed or could not be established.
func (h *health) pushFailed(now time.Time) (nodesvc.HubState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pushUp = false
	h.fail(now)
	return h.eval(now)
}

// https records one HTTPS exchange with the hub.
func (h *health) https(ok bool, now time.Time) (nodesvc.HubState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok {
		h.lastOK, h.failures, h.firstFail = now, 0, time.Time{}
	} else {
		h.fail(now)
	}
	return h.eval(now)
}

// tick re-evaluates the state as time passes (the 60 s windows).
func (h *health) tick(now time.Time) (nodesvc.HubState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.eval(now)
}

func (h *health) fail(now time.Time) {
	h.failures++
	if h.firstFail.IsZero() {
		h.firstFail = now
	}
}

func (h *health) eval(now time.Time) (nodesvc.HubState, bool) {
	switch {
	case h.pushUp:
		return h.set(nodesvc.HubUp, now)
	case !h.lastOK.IsZero() && now.Sub(h.lastOK) <= h.window && h.failures < 3:
		return h.set(nodesvc.HubDegraded, now)
	case h.failures >= 3 && !h.firstFail.IsZero() && now.Sub(h.firstFail) >= h.window &&
		(h.lastOK.IsZero() || now.Sub(h.lastOK) > h.window):
		return h.set(nodesvc.HubDown, now)
	case !h.lastOK.IsZero() && now.Sub(h.lastOK) <= h.window:
		return h.set(nodesvc.HubDegraded, now)
	case h.state == nodesvc.HubUp:
		// Push just failed and no HTTPS exchange succeeded lately: degraded until the down
		// criteria hold.
		return h.set(nodesvc.HubDegraded, now)
	}
	return h.state, false
}

func (h *health) set(s nodesvc.HubState, now time.Time) (nodesvc.HubState, bool) {
	if h.state == s {
		return s, false
	}
	h.state, h.since = s, now
	return s, true
}

func (h *health) snapshot() (nodesvc.HubState, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == "" {
		return nodesvc.HubUnknown, time.Time{}
	}
	return h.state, h.since
}

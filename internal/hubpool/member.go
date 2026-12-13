package hubpool

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// Roles of a hub for one identity (3.3.1).
const (
	roleHome    = "home"
	roleStandby = "standby"
)

// member is one attached identity.
type member struct {
	p                *Pool
	id               nodesvc.HubIdentity
	name, aid        string
	homeKey, homeAID string
	view             *identityView
	leaving          bool            // Detach is closing its watches (under the pool's lock)
	ctx              context.Context // the identity's context: its owner, its lifetime
	cancel           context.CancelFunc

	// chooseMu serialises the standby choice (the member's loop and anet hub standby), postMu
	// the registrations.
	chooseMu sync.Mutex
	postMu   sync.Mutex

	mu         sync.Mutex
	standbys   []standbyHub           // the identity's standby hubs, in order
	owedLeaves map[string]*leavingHub // standby hubs a leave is still owed to (review R-4)
	sbState    map[string]*standbyState
	noticeAt   time.Time // when the newest notice from the home hub arrived
	queues     map[string]*queue
	watches    map[*watchConn]struct{}
	wake       chan struct{}
}

// standbyKeys are the hub keys of the identity's standby hubs.
func (m *member) standbyKeys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.standbys))
	for _, s := range m.standbys {
		out = append(out, s.key)
	}
	return out
}

// registeredStandbyKeys are the standby hubs whose registration the hub accepted: only these are
// subscribed, so a hub that refused it, or was never sent one, learns nothing of the identity
// (review L-1).
func (m *member) registeredStandbyKeys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, s := range m.standbys {
		if st := m.sbState[s.key]; st != nil && st.registered {
			out = append(out, s.key)
		}
	}
	// A hub a leave is still owed to stays subscribed: mail failed over to it is received until
	// the leave succeeds (review R-4).
	for k, l := range m.owedLeaves {
		if !l.draining && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// standbyUnregistered records that the standby hub at key does not hold the identity's mailbox
// (unknown_aid): its subscription ends and the registration is sent again.
func (m *member) standbyUnregistered(key string) {
	m.mu.Lock()
	if st := m.sbState[key]; st != nil {
		st.registered, st.retryAt = false, time.Time{}
	}
	if _, ok := m.owedLeaves[key]; ok {
		// A hub a leave was owed to no longer holds the mailbox: nothing is left to leave.
		delete(m.owedLeaves, key)
		delete(m.sbState, key)
		m.saveLeavingLocked()
	}
	m.mu.Unlock()
	m.wakeStandby()
	safego.Go(m.p.ctx, "hubpool.reconcile", m.p.reconcile)
}

// standbyList is a copy of the standby hubs.
func (m *member) standbyList() []standbyHub {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]standbyHub(nil), m.standbys...)
}

// noteNotice records that a notice from the home hub arrived.
func (m *member) noteNotice(now time.Time) {
	m.mu.Lock()
	m.noticeAt = now
	m.mu.Unlock()
}

// noticeAge is how old the newest notice from the home hub is (a large value before the first).
func (m *member) noticeAge(now time.Time) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noticeAt.IsZero() {
		return 365 * 24 * time.Hour
	}
	return now.Sub(m.noticeAt)
}

// wakeStandby asks the member loop to re-evaluate its standbys and queues.
func (m *member) wakeStandby() {
	m.mu.Lock()
	if m.wake == nil {
		m.wake = make(chan struct{}, 1)
	}
	w := m.wake
	m.mu.Unlock()
	select {
	case w <- struct{}{}:
	default:
	}
}

func (m *member) wakeCh() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.wake == nil {
		m.wake = make(chan struct{}, 1)
	}
	return m.wake
}

// run is the member's background work: the standby choice and registrations with their daily
// re-post (3.3.3, 3.3.4) and the publication queues (3.3.4). It runs under the identity's context.
func (m *member) run() {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-timer.C:
		case <-m.wakeCh():
		}
		next := m.step(m.p.now())
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(max(next, 10*time.Millisecond))
	}
}

// step does what is due and says how long until the next thing is due.
func (m *member) step(now time.Time) time.Duration {
	wait := time.Hour
	m.chooseMu.Lock()
	changed := m.chooseStandbys(now)
	m.chooseMu.Unlock()
	if changed {
		m.p.reconcile()
	}
	if d := m.standbyStep(now); d < wait {
		wait = d
	}
	if d := m.queueStep(now); d < wait {
		wait = d
	}
	if d := m.leaveStep(now); d < wait {
		wait = d
	}
	return wait
}

// addWatch and dropWatch keep the member's open watches (closed on Detach).
func (m *member) addWatch(w *watchConn) {
	m.mu.Lock()
	if m.watches == nil {
		m.watches = map[*watchConn]struct{}{}
	}
	m.watches[w] = struct{}{}
	m.mu.Unlock()
}

func (m *member) dropWatch(w *watchConn) {
	m.mu.Lock()
	delete(m.watches, w)
	m.mu.Unlock()
}

func (m *member) closeWatches() {
	for _, w := range m.watchList() {
		w.Close()
	}
}

// watchList is a copy of the member's open watches.
func (m *member) watchList() []*watchConn {
	m.mu.Lock()
	defer m.mu.Unlock()
	ws := make([]*watchConn, 0, len(m.watches))
	for w := range m.watches {
		ws = append(ws, w)
	}
	return ws
}

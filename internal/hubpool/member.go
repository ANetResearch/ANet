package hubpool

import (
	"context"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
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
	ctx              context.Context // the identity's context: its owner, its lifetime
	cancel           context.CancelFunc

	mu       sync.Mutex
	standbys []standbyHub // the identity's standby hubs, in order
	sbState  map[string]*standbyState
	noticeAt time.Time // when the newest notice from the home hub arrived
	queues   map[string]*queue
	watches  map[*watchConn]struct{}
	wake     chan struct{}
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
	if changed := m.chooseStandbys(now); changed {
		m.p.reconcile()
	}
	if d := m.standbyStep(now); d < wait {
		wait = d
	}
	if d := m.queueStep(now); d < wait {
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
	m.mu.Lock()
	ws := make([]*watchConn, 0, len(m.watches))
	for w := range m.watches {
		ws = append(ws, w)
	}
	m.mu.Unlock()
	for _, w := range ws {
		w.Close()
	}
}

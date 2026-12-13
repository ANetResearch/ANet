package hubpool

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/ANetResearch/ANet/internal/fedkeys"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// Options configure a Pool beyond what the node passes at Start. The zero value is the
// production pool.
type Options struct {
	// FedKeys and Epoch replace the compiled federation keys and key epoch (internal/fedkeys);
	// tests and lab builds set them.
	FedKeys []ed25519.PublicKey
	Epoch   uint64
	// Seeds replace the compiled seed hubs.
	Seeds []string
	// RootCAs replaces the system roots on both sides (tests).
	RootCAs *x509.CertPool
	// Timing shortens the intervals (tests).
	Timing Timing
	// Now replaces the clock (tests); nil is time.Now.
	Now func() time.Time
	// DialContext replaces the dialer of every connection (tests map roster host names to
	// local test hubs).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Pool is the node's hub pool; it implements nodesvc.HubPool.
type Pool struct {
	opts   Options
	timing Timing
	cfg    nodesvc.HubPoolConfig
	httpc  *clients
	cnt    counters

	ctx    context.Context // the node layer's context (its goroutines belong to the node)
	cancel context.CancelFunc
	// detachCtx carries the background closing of a detached identity's watches; Close ends it.
	detachCtx    context.Context
	detachCancel context.CancelFunc
	detaching    sync.WaitGroup
	shared       sharedAnswers // anonymous answers every identity at a hub shares

	mu      sync.Mutex
	started bool
	closed  bool
	members map[string]*member // attached identities by name
	hubs    map[string]*hub    // hubs by hubKey
	watches map[*watchConn]struct{}

	roster *rosterState
	lastTS map[[2]string]uint64 // per (identity AID, hub AID): the highest ts a sub was signed with
}

var _ nodesvc.HubPool = (*Pool)(nil)

// New returns a pool; the node calls Start.
func New(opts Options) *Pool {
	return &Pool{opts: opts, timing: opts.Timing.withDefaults(), members: map[string]*member{},
		hubs: map[string]*hub{}, watches: map[*watchConn]struct{}{}}
}

func (p *Pool) now() time.Time {
	if p.opts.Now != nil {
		return p.opts.Now()
	}
	return time.Now()
}

func (p *Pool) nowMS() uint64 { return uint64(p.now().UnixMilli()) }

func (p *Pool) logf(format string, args ...any) {
	if p.cfg.Logf != nil {
		p.cfg.Logf(format, args...)
	}
}

func (p *Pool) event(e nodesvc.HubEvent) {
	if p.cfg.Events != nil {
		p.cfg.Events(e)
	}
}

func (p *Pool) fedKeys() []ed25519.PublicKey {
	if len(p.opts.FedKeys) > 0 {
		return p.opts.FedKeys
	}
	return fedkeys.Keys()
}

func (p *Pool) epoch() uint64 {
	if p.opts.Epoch > 0 {
		return p.opts.Epoch
	}
	return fedkeys.Epoch
}

func (p *Pool) seeds() []string {
	if len(p.opts.Seeds) > 0 {
		return p.opts.Seeds
	}
	return fedkeys.Seeds()
}

// rosterState is the roster cache (nil before Start).
func (p *Pool) rosterState() *rosterState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.roster
}

// Counters returns the pool's counters (anet doctor, tests).
func (p *Pool) Counters() map[string]uint64 { return p.cnt.snapshot() }

// Start loads hubs.json and starts the background work (roster refresh).
func (p *Pool) Start(ctx context.Context, cfg nodesvc.HubPoolConfig) error {
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return errors.New("hubpool: started twice")
	}
	p.started = true
	p.cfg = cfg
	p.ctx, p.cancel = context.WithCancel(ctx)
	p.detachCtx, p.detachCancel = context.WithCancel(context.Background())
	p.httpc = newClients(p.opts.RootCAs, cfg.UserAgent, p.opts.DialContext)
	p.httpc.rosterPinned = func(base string) bool {
		k, err := hubKey(base)
		if err != nil {
			return false
		}
		if rs := p.rosterState(); rs != nil {
			if r := rs.current(); r != nil {
				return r.entryByKey(k) != nil
			}
		}
		return false
	}
	p.mu.Unlock()
	rs, err := loadRosterState(p, cfg.Dir)
	if err != nil {
		p.logf("hubpool: %s: %v; starting without a held roster", hubsFile, err)
	}
	p.mu.Lock()
	p.roster = rs
	p.mu.Unlock()
	safego.Go(p.ctx, "hubpool.roster", func() { rs.run(p.ctx) })
	return nil
}

// Attach adds a running identity: it is subscribed at its home hub and its standby hubs, and its
// standby registrations are made or refreshed.
func (p *Pool) Attach(ctx context.Context, id nodesvc.HubIdentity) (nodesvc.IdentityHubs, error) {
	p.mu.Lock()
	if !p.started || p.closed {
		p.mu.Unlock()
		return nil, nodesvc.ErrUnavailable
	}
	old := p.members[id.Name()]
	if old != nil && old.leaving {
		// Still closing its watches after a Detach: replaced now; the closing goes on.
		delete(p.members, id.Name())
		old.cancel()
		old = nil
	}
	p.mu.Unlock()
	if old != nil {
		p.Detach(id.Name())
	}
	homeURL, homeAID := id.HomeHub()
	if homeURL == "" {
		return nil, errors.New("hubpool: the identity has no home hub yet")
	}
	homeKey, err := hubKey(homeURL)
	if err != nil {
		return nil, err
	}
	m := &member{p: p, id: id, name: id.Name(), aid: id.AID(), homeKey: homeKey, homeAID: homeAID,
		queues: map[string]*queue{}}
	m.view = &identityView{m: m}
	m.ctx, m.cancel = context.WithCancel(id.Context())
	m.loadLeaving()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		m.cancel()
		return nil, nodesvc.ErrUnavailable
	}
	p.members[m.name] = m
	p.mu.Unlock()
	if err := m.loadQueues(); err != nil {
		p.logf("hubpool: %s: the publication queues: %v", m.name, err)
	}
	p.reconcile()
	safego.Go(m.ctx, "hubpool.member", func() { m.run() })
	return m.view, nil
}

// Detach removes the identity: its subscriptions end and nothing more is delivered to it. Its
// watches are closed first, one by one over a random 0-30 s (SR-22), and only then do its
// subscriptions end, so that the hub cannot link the watched rows to the identity by the moment
// they close (review M-4). The closing runs in the background; the member stays subscribed until
// it is done.
func (p *Pool) Detach(name string) {
	p.mu.Lock()
	m := p.members[name]
	if m == nil || m.leaving {
		p.mu.Unlock()
		return
	}
	m.leaving = true
	dctx := p.detachCtx
	p.mu.Unlock()
	finish := func() {
		p.mu.Lock()
		if p.members[name] == m {
			delete(p.members, name)
		}
		p.mu.Unlock()
		m.cancel()
		p.reconcile()
	}
	ws := m.watchList()
	if len(ws) == 0 || dctx == nil {
		m.closeWatches()
		finish()
		return
	}
	p.detaching.Add(1)
	safego.Go(dctx, "hubpool.detach", func() {
		defer p.detaching.Done()
		closeWatchesSpread(dctx, ws, p.timing.WatchSpread)
		// The subscription ends only once the hub has seen every watch close.
		waitWatchesEnded(ws, watchHelloWait)
		finish()
	})
}

// Refresh refreshes the roster and the hub records now.
func (p *Pool) Refresh(ctx context.Context) error {
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs == nil {
		return nodesvc.ErrUnavailable
	}
	return rs.refresh(ctx, "forced")
}

// Status is the pool and roster state.
func (p *Pool) Status() nodesvc.HubPoolStatus {
	st := nodesvc.HubPoolStatus{Available: true, Hubs: []nodesvc.HubStatus{}}
	p.mu.Lock()
	rs := p.roster
	hubs := make([]*hub, 0, len(p.hubs))
	for _, h := range p.hubs {
		hubs = append(hubs, h)
	}
	p.mu.Unlock()
	if rs != nil {
		st.Roster = rs.status()
	}
	sort.Slice(hubs, func(i, j int) bool { return hubs[i].key < hubs[j].key })
	for _, h := range hubs {
		st.Hubs = append(st.Hubs, h.status())
	}
	return st
}

// Relays lists the relays of the node's mailbox hubs, the home relay first (4.1.3, SR-20).
func (p *Pool) Relays() []nodesvc.Relay {
	p.mu.Lock()
	rs := p.roster
	homes := map[string]int{}
	all := map[string]bool{}
	for _, m := range p.members {
		homes[m.homeKey]++
		all[m.homeKey] = true
		for _, sb := range m.standbyKeys() {
			all[sb] = true
		}
	}
	p.mu.Unlock()
	if rs == nil {
		return nil
	}
	r := rs.current()
	if r == nil || !r.usable(p.nowMS()) {
		return nil
	}
	var out []nodesvc.Relay
	for key := range all {
		e := r.entryByKey(key)
		if e == nil || e.Relay == "" {
			continue
		}
		out = append(out, nodesvc.Relay{URL: e.Relay, QADPort: e.QADPort, Hub: e.AID})
	}
	sort.Slice(out, func(i, j int) bool {
		ki, _ := hubKey(r.apiOf(out[i].Hub))
		kj, _ := hubKey(r.apiOf(out[j].Hub))
		if homes[ki] != homes[kj] {
			return homes[ki] > homes[kj]
		}
		return out[i].URL < out[j].URL
	})
	if len(out) > 0 && homes[func() string { k, _ := hubKey(r.apiOf(out[0].Hub)); return k }()] > 0 {
		out[0].Home = true
	}
	return out
}

// Close detaches every identity and closes the connections: the watches one by one over a
// uniformly random 0-30 s, then the push connections (3.2, SR-22).
func (p *Pool) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	watches := make([]*watchConn, 0, len(p.watches))
	for w := range p.watches {
		watches = append(watches, w)
	}
	p.mu.Unlock()
	closeWatchesSpread(ctx, watches, p.timing.WatchSpread)
	// Detaches still closing watches: those are closed now (above); they end at once.
	if p.detachCancel != nil {
		p.detachCancel()
	}
	p.detaching.Wait()
	p.mu.Lock()
	members := make([]*member, 0, len(p.members))
	for _, m := range p.members {
		members = append(members, m)
	}
	p.members = map[string]*member{}
	hubs := make([]*hub, 0, len(p.hubs))
	for _, h := range p.hubs {
		hubs = append(hubs, h)
	}
	p.hubs = map[string]*hub{}
	p.mu.Unlock()
	for _, m := range members {
		m.cancel()
	}
	for _, h := range hubs {
		h.stop()
	}
	for _, h := range hubs {
		select {
		case <-h.done:
		case <-ctx.Done():
		}
	}
	if p.roster != nil {
		p.roster.save()
	}
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

// reconcile brings the set of hubs in line with the attached identities: every home and standby
// hub has a hub with a driver, and each hub's subscriptions name exactly its identities.
func (p *Pool) reconcile() {
	p.mu.Lock()
	if p.closed || !p.started {
		p.mu.Unlock()
		return
	}
	want := map[string]map[string]string{} // hub key -> member name -> role
	for _, m := range p.members {
		if want[m.homeKey] == nil {
			want[m.homeKey] = map[string]string{}
		}
		want[m.homeKey][m.name] = roleHome
		for _, sb := range m.registeredStandbyKeys() {
			if sb == m.homeKey {
				continue
			}
			if want[sb] == nil {
				want[sb] = map[string]string{}
			}
			want[sb][m.name] = roleStandby
		}
	}
	var started, stopped []*hub
	for key, names := range want {
		h := p.hubs[key]
		if h == nil {
			h = newHub(p, key)
			p.hubs[key] = h
			started = append(started, h)
		}
		h.setMembers(names, p.members)
	}
	for key, h := range p.hubs {
		if want[key] == nil {
			delete(p.hubs, key)
			stopped = append(stopped, h)
		}
	}
	p.mu.Unlock()
	for _, h := range started {
		h.start()
	}
	for _, h := range stopped {
		h.stop()
	}
}

// hubByKey returns the hub with key, or nil.
func (p *Pool) hubByKey(key string) *hub {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hubs[key]
}

// hubByAID returns a hub of the pool whose pinned AID is aid, or nil.
func (p *Pool) hubByAID(aid string) *hub {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range p.hubs {
		if h.pinned() == aid {
			return h
		}
	}
	return nil
}

// pinnedAID is the AID the node pins for the hub at key (3.1.3, SR-1): the roster entry whose
// API host matches, else the AID an identity homed there pinned at join. It is never taken from
// the hub.
func (p *Pool) pinnedAID(key string) string {
	p.mu.Lock()
	rs := p.roster
	var fromMember string
	for _, m := range p.members {
		if m.homeKey == key && m.homeAID != "" {
			fromMember = m.homeAID
			break
		}
	}
	p.mu.Unlock()
	if rs != nil {
		if r := rs.current(); r != nil {
			if e := r.entryByKey(key); e != nil {
				if fromMember != "" && fromMember != e.AID {
					p.cnt.inc(cntHubAIDMismatch)
				}
				return e.AID
			}
		}
	}
	return fromMember
}

// rosterChanged is called when a newer roster or records were accepted.
func (p *Pool) rosterChanged() {
	p.mu.Lock()
	members := make([]*member, 0, len(p.members))
	for _, m := range p.members {
		members = append(members, m)
	}
	hubs := make([]*hub, 0, len(p.hubs))
	for _, h := range p.hubs {
		hubs = append(hubs, h)
	}
	p.mu.Unlock()
	for _, m := range members {
		m.wakeStandby()
	}
	for _, h := range hubs {
		h.refreshPin()
	}
	p.reconcile()
	p.event(nodesvc.HubEvent{Kind: nodesvc.RosterChanged})
	p.event(nodesvc.HubEvent{Kind: nodesvc.RelaysChanged})
}

// hubStateChanged logs and counts a state change once.
func (p *Pool) hubStateChanged(h *hub, s nodesvc.HubState) {
	switch s {
	case nodesvc.HubUp:
		p.cnt.inc(cntStateUp)
	case nodesvc.HubDegraded:
		p.cnt.inc(cntStateDegraded)
	case nodesvc.HubDown:
		p.cnt.inc(cntStateDown)
	}
	p.logf("hubpool: %s is now %s", hostOf(h.url), s)
	p.event(nodesvc.HubEvent{Kind: nodesvc.HubStateChanged, Hub: h.pinned(), State: s})
	if s == nodesvc.HubDown {
		p.mu.Lock()
		rs := p.roster
		p.mu.Unlock()
		if rs != nil {
			rs.kick("hub down")
		}
	}
}

func (p *Pool) String() string { return fmt.Sprintf("hubpool(%d hubs)", len(p.hubs)) }

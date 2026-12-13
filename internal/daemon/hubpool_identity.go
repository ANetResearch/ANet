package daemon

// hubpool_identity.go: the daemon as the node's hub pool sees it (connectivity v2 3.3, WP-D2).
// When the identity runs inside a node whose binary has a hub pool, the daemon attaches to the
// pool in place of its relay poll loop: the pool's push connection (or long poll) delivers the
// mailbox rows to the receive pipeline here, and the drained rounds, held rows and cursors of
// every mailbox hub (home and standbys) come back here for the epoch-key deletion rule.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// hubqDir is <data>/hubq: the pool's per-hub queues, the standby choice and the push cursors.
const hubqDir = "hubq"

// cursorsFile is <data>/hubq/cursors.json: the resume cursor of every mailbox hub, by hub AID.
const cursorsFile = "cursors.json"

// poolDrainKey is the drainState key of a mailbox hub the pool serves (by hub AID; the relay
// loop's keys are hub URLs).
func poolDrainKey(hubAID string) string { return "aid:" + hubAID }

// StandbyHubs is config.json standby_hubs (3.3.2): "auto" (also when absent) or a list of 0-2
// hub API URLs.
type StandbyHubs struct {
	Auto bool
	URLs []string
}

// MarshalJSON writes "auto" or the list.
func (s StandbyHubs) MarshalJSON() ([]byte, error) {
	if s.Auto {
		return json.Marshal("auto")
	}
	if s.URLs == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(s.URLs)
}

// UnmarshalJSON reads "auto" or an array of at most two https URLs.
func (s *StandbyHubs) UnmarshalJSON(b []byte) error {
	var str string
	if json.Unmarshal(b, &str) == nil {
		if str != "auto" {
			return fmt.Errorf("standby_hubs: %q is neither \"auto\" nor a list of hub URLs", str)
		}
		*s = StandbyHubs{Auto: true}
		return nil
	}
	var urls []string
	if err := json.Unmarshal(b, &urls); err != nil {
		return fmt.Errorf("standby_hubs: %v", err)
	}
	if len(urls) > 2 {
		return fmt.Errorf("standby_hubs: at most two hubs, not %d", len(urls))
	}
	for _, u := range urls {
		p, err := url.Parse(u)
		if err != nil || p.Scheme != "https" || p.Host == "" {
			return fmt.Errorf("standby_hubs: %q is not an https hub URL", u)
		}
	}
	*s = StandbyHubs{URLs: append([]string{}, urls...)}
	return nil
}

// poolIdentity implements nodesvc.HubIdentity for the daemon.
type poolIdentity struct {
	d *Daemon

	mu      sync.Mutex
	cursors map[string]uint64
	loaded  bool
}

var _ nodesvc.HubIdentity = (*poolIdentity)(nil)

func (p *poolIdentity) Name() string {
	if p.d.host != nil {
		return p.d.host.Name()
	}
	return p.d.identityName()
}

func (p *poolIdentity) AID() string { return p.d.AID() }

func (p *poolIdentity) HomeHub() (string, string) {
	hub := p.d.config().HubURL
	if hub == "" {
		return "", ""
	}
	return hub, p.d.knownHubAID(hub)
}

func (p *poolIdentity) StandbyHubs() (bool, []string) {
	s := p.d.config().StandbyHubs
	if s == nil || s.Auto {
		return true, nil
	}
	return false, append([]string(nil), s.URLs...)
}

// errIdentityClosing: the identity's daemon is closing; the pool's request is not served.
var errIdentityClosing = errors.New("anet: this identity is closing")

// enter admits one call of the pool into the daemon; false once Close has begun. Detach can keep
// the identity subscribed for a while after its daemon began to close (review R-4 note), so a
// call admitted is counted in bgWG, which Close waits for before it closes the store, exactly as
// goBackground admits a background loop. Each true is followed by exit.
func (p *poolIdentity) enter() bool {
	d := p.d
	d.bgMu.Lock()
	defer d.bgMu.Unlock()
	if d.ctx.Err() != nil {
		return false
	}
	d.bgWG.Add(1)
	return true
}

func (p *poolIdentity) exit() { p.d.bgWG.Done() }

// Sign signs one request of the pool. The outbound gate applies as to the daemon's own signed
// requests (KEL D-1): with a notice too old, the push subscription, the poll and its ack still
// go, as their answers bring the fresh notice that opens the gate again.
func (p *poolIdentity) Sign(req nodesvc.SignRequest) (nodesvc.Signature, error) {
	d := p.d
	if !p.enter() {
		return nodesvc.Signature{}, errIdentityClosing // nothing is signed for a closing daemon
	}
	defer p.exit()
	if req.HubAID == "" {
		return nodesvc.Signature{}, errors.New("anet: no pinned hub AID to sign for")
	}
	if req.HubURL != "" && sameHub(req.HubURL, d.config().HubURL) {
		// The home hub: only the AID this identity pinned at join, unless the roster pins
		// another for a roster hub (the pool says so with RosterPinned) (review L-4).
		if pin := d.knownHubAID(req.HubURL); pin != "" && pin != req.HubAID && !req.RosterPinned {
			return nodesvc.Signature{}, errors.New("anet: the pool asked to sign for another hub AID than this identity pinned for its home hub")
		}
	}
	if g := d.identityGate(); !g.Open {
		// With a notice too old, only the requests whose answers bring a fresh notice: the
		// poll, its ack and the push subscription, each as itself (KEL D-1; review L-5).
		path, _, _ := strings.Cut(req.PathAndQuery, "?")
		passes := g.State == IdentityNoticeStale &&
			(req.Action == relayauth.ActionPoll && req.Method == http.MethodPost && path == hubapi.RelayPollPath ||
				req.Action == relayauth.ActionAck && req.Method == http.MethodPost && path == hubapi.RelayAckPath ||
				req.Action == relayauth.ActionPush && req.Method == http.MethodGet && path == hubapi.PushPath)
		if !passes {
			return nodesvc.Signature{}, &gateClosedError{state: g.State}
		}
	}
	// The signature is made by signHubRequest, the daemon's one signer of hub requests (wire
	// registry L22), over a request with the same method, target and body.
	u, err := url.ParseRequestURI(req.PathAndQuery)
	if err != nil || u.RequestURI() != req.PathAndQuery || !relayauth.ValidAction(req.Action) {
		return nodesvc.Signature{}, errors.New("anet: the pool asked to sign a request this node does not sign")
	}
	hr := &http.Request{Method: req.Method, URL: u, Header: http.Header{}}
	d.signHubRequest(hr, req.HubAID, req.Action, req.Body)
	ts, err1 := strconv.ParseUint(hr.Header.Get(hubapi.HeaderTS), 10, 64)
	seq, err2 := strconv.ParseUint(hr.Header.Get(hubapi.HeaderSeq), 10, 64)
	if err1 != nil || err2 != nil {
		return nodesvc.Signature{}, errors.New("anet: the hub request signature does not read")
	}
	return nodesvc.Signature{AID: hr.Header.Get(hubapi.HeaderAID), TS: ts, Seq: seq, Sig: hr.Header.Get(hubapi.HeaderSig)}, nil
}

func (p *poolIdentity) NoteTSStale(hubAID string, floor uint64) bool {
	if floor > math.MaxInt64 || !p.enter() {
		return false
	}
	defer p.exit()
	return p.d.noteTSStale(hubAID, int64(floor))
}

// Mail runs the receive pipeline on one row at its arrival, as the relay loop does (pollHubOnce).
func (p *poolIdentity) Mail(ctx context.Context, item nodesvc.MailItem) (nodesvc.MailDecision, error) {
	d := p.d
	if ctx.Err() != nil || !p.enter() {
		// A closing daemon decides nothing: the row stays at the hub for the next run.
		return nodesvc.MailDecision{Verdict: nodesvc.MailDefer}, nil
	}
	defer p.exit()
	r := d.receiveEnvelopeVia(ctx, item.Env, rxPath{acceptedAt: item.AcceptedAt})
	if !r.ack() {
		return nodesvc.MailDecision{Verdict: nodesvc.MailDefer}, nil
	}
	if r.dack == nil {
		d.count(dackNone)
		return nodesvc.MailDecision{Verdict: nodesvc.MailAck}, nil
	}
	return nodesvc.MailDecision{Verdict: nodesvc.MailAck, Handle: r.dack.handle[:], DAck: r.dack.dack[:]}, nil
}

func (p *poolIdentity) cursorPath() string {
	return filepath.Join(p.d.layout.Root, hubqDir, cursorsFile)
}

func (p *poolIdentity) loadCursorsLocked() {
	if p.loaded {
		return
	}
	p.loaded = true
	p.cursors = map[string]uint64{}
	if b, err := os.ReadFile(p.cursorPath()); err == nil {
		var m map[string]uint64
		if json.Unmarshal(b, &m) == nil {
			for k, v := range m {
				if validAgentID(k) {
					p.cursors[k] = v
				}
			}
		}
	}
}

func (p *poolIdentity) Cursor(hubAID string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadCursorsLocked()
	return p.cursors[hubAID]
}

func (p *poolIdentity) SetCursor(hubAID string, after uint64) error {
	if !p.enter() {
		return errIdentityClosing
	}
	defer p.exit()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadCursorsLocked()
	if after <= p.cursors[hubAID] {
		return nil
	}
	p.cursors[hubAID] = after
	b, err := json.Marshal(p.cursors)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.cursorPath()), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(p.cursorPath(), b, 0o600)
}

// Notice passes a notice of the home hub to the gate, as a poll answer's would be.
func (p *poolIdentity) Notice(_ string, notice []byte, noticeErr string) {
	if !p.enter() {
		return
	}
	defer p.exit()
	n := ""
	if notice != nil {
		n = hubapi.B64(notice)
	}
	p.d.noteHubNoticeFrom(p.d.config().HubURL, n, noticeErr)
}

func (p *poolIdentity) Drained(hubAID string, asOf uint64) {
	if !p.enter() {
		return
	}
	defer p.exit()
	p.d.drain.markDrained(poolDrainKey(hubAID), asOf)
}

func (p *poolIdentity) Held(hubAID string, id uint64, kid []byte) {
	if id > math.MaxInt64 || !p.enter() {
		return
	}
	defer p.exit()
	p.d.drain.hold(poolDrainKey(hubAID), int64(id), kid)
}

func (p *poolIdentity) Released(hubAID string, id uint64) {
	if id > math.MaxInt64 || !p.enter() {
		return
	}
	defer p.exit()
	p.d.drain.release(poolDrainKey(hubAID), int64(id))
}

func (p *poolIdentity) Context() context.Context { return p.d.ctx }

func (p *poolIdentity) QueueDir() string { return filepath.Join(p.d.layout.Root, hubqDir) }

// StandbyMaterial is the identity's accepted KEL, its current signed key set and its newest
// witness notice (3.3.6).
func (p *poolIdentity) StandbyMaterial() (nodesvc.StandbyMaterial, error) {
	d := p.d
	if !p.enter() {
		return nodesvc.StandbyMaterial{}, errIdentityClosing
	}
	defer p.exit()
	if d.enc == nil {
		return nodesvc.StandbyMaterial{}, errors.New("anet: no key ring")
	}
	n, _, _ := d.idGate.read()
	if n == nil {
		return nodesvc.StandbyMaterial{}, errors.New("anet: no witness notice held yet")
	}
	ks, _, prev := d.enc.published()
	if len(ks) == 0 {
		return nodesvc.StandbyMaterial{}, errors.New("anet: key ring has no signed set")
	}
	accepted := d.self.Accepted()
	if len(accepted) == 0 || n.Body.Seq != uint64(len(accepted)-1) {
		// After a key event the registration waits for the witness's notice about the new tip
		// (3.3.6 check 4a; rev 5, 3.3.4): the pool posts it again when that notice arrives.
		return nodesvc.StandbyMaterial{}, errors.New("anet: the witness has not yet given a notice about the current key event")
	}
	kel, err := identity.MarshalKEL(accepted)
	if err != nil {
		return nodesvc.StandbyMaterial{}, err
	}
	return nodesvc.StandbyMaterial{KEL: kel, Keys: ks, Notice: n.Wire, PrevSeq: prev}, nil
}

// ---- drain state for pool hubs ----

func (s *drainState) init() {
	if s.held == nil {
		s.held, s.marks = map[heldRow][]byte{}, map[string]uint64{}
	}
}

func (s *drainState) markDrained(key string, asOf uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	if asOf > s.marks[key] {
		s.marks[key] = asOf
	}
}

func (s *drainState) hold(key string, id int64, kid []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	s.held[heldRow{key, id}] = kid
}

func (s *drainState) release(key string, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	delete(s.held, heldRow{key, id})
}

// ---- attach ----

// poolView is the attached pool view, nil while the relay loop runs.
func (d *Daemon) poolView() nodesvc.IdentityHubs {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.poolHubs
}

func (d *Daemon) setPoolView(v nodesvc.IdentityHubs) {
	d.mu.Lock()
	d.poolHubs = v
	d.mu.Unlock()
	d.callIdentityHubsSeam(v)
}

// receiveLoop receives the mailbox of hubURL: through the node's hub pool when the binary has
// one (until ctx ends, then detached), else with the relay poll loop.
func (d *Daemon) receiveLoop(ctx context.Context, hubURL string) {
	wait := poolReattachFirst
	for d.host != nil && d.host.Hubs().Status().Available {
		if !d.attachPool(ctx, hubURL) {
			break
		}
		attached := time.Now()
		wire3 := d.watchPoolHome(ctx)
		d.setPoolView(nil)
		d.host.Hubs().Detach(d.host.Name())
		if !wire3 {
			return
		}
		if time.Since(attached) >= poolReattachMax {
			wait = poolReattachFirst // it spoke wire 4 for a long while: a new episode
		}
		// The home hub refused hub wire 4: the relay poll loop of wire 3 runs, and the pool is
		// tried again after a back-off, so that an upgraded hub is used without a restart
		// (review N-4).
		d.logger().Printf("anet: %s does not speak hub wire 4; this identity polls it over wire 3 and tries the hub pool again in %s",
			hubURL, wait.Round(time.Second))
		rctx, cancel := context.WithTimeout(ctx, jitterDuration(wait))
		d.relayLoop(rctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		wait = min(2*wait, poolReattachMax)
	}
	if ctx.Err() != nil {
		return
	}
	d.relayLoop(ctx)
}

// poolReattachFirst and poolReattachMax bound the back-off between tries of the hub pool after
// the home hub refused hub wire 4 (variables for tests).
var (
	poolReattachFirst = 10 * time.Minute
	poolReattachMax   = 6 * time.Hour
)

// jitterDuration is d plus or minus 10 %.
func jitterDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return d - d/10 + time.Duration(randUint64(uint64(d/5)+1))
}

// poolWire3Check is how often an attached identity looks whether its home hub refused wire 4.
var poolWire3Check = 2 * time.Second

// watchPoolHome waits until ctx ends (false) or the pool reports the home hub as one of hub
// wire 3 (true): the relay poll loop then takes over.
func (d *Daemon) watchPoolHome(ctx context.Context) bool {
	t := time.NewTicker(poolWire3Check)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			if v := d.poolView(); v != nil {
				for _, h := range v.Hubs() {
					if h.Role == "home" && h.Transport == "wire3" {
						return true
					}
				}
			}
		}
	}
}

// attachPool pins the home hub's AID (GET /hub/identity once, as the relay loop's first signed
// request would) and attaches to the pool. False: the pool refused, and the relay loop runs.
func (d *Daemon) attachPool(ctx context.Context, hubURL string) bool {
	wait := time.Second
	for {
		cctx, cancel := context.WithTimeout(ctx, relayCallTimeout)
		_, _, err := d.hubIdentity(cctx, hubURL)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return false
		}
		d.logOnce("pool-pin:"+hubURL, "anet: the hub's identity could not be read yet: %v (anet tries again on its own)", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
		wait = min(2*wait, time.Minute)
	}
	v, err := d.host.Hubs().Attach(ctx, &poolIdentity{d: d})
	if err != nil {
		if !errors.Is(err, nodesvc.ErrUnavailable) {
			d.logger().Printf("anet: the node's hub pool did not take this identity: %v; the relay poll loop runs instead", err)
		}
		return false
	}
	d.setPoolView(v)
	return true
}

// poolPublish queues a publication for the identity's standby hubs when the pool is attached.
func (d *Daemon) poolPublish(pub nodesvc.Publication) {
	if v := d.poolView(); v != nil {
		if err := v.Publish(pub); err != nil {
			d.logOnce("pool-publish", "anet: queue a publication for the standby hubs: %v", err)
		}
	}
}

// poolDrainKeys are the drainState keys of the identity's mailbox hubs while the pool serves
// them (nil while the relay loop runs).
func (d *Daemon) poolDrainKeys() []string {
	v := d.poolView()
	if v == nil {
		return nil
	}
	var out []string
	for _, h := range v.Hubs() {
		if h.AID != "" {
			out = append(out, poolDrainKey(h.AID))
		}
	}
	if len(out) == 0 {
		// No hub pinned yet: a key that never drains, so nothing is deleted early.
		out = append(out, poolDrainKey("-"))
	}
	return out
}

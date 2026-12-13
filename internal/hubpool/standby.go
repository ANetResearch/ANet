package hubpool

// standby.go: the standby hubs of an identity (3.3.2, 3.3.3) and their registrations (3.3.6):
// chosen without sending anything to the candidates (SR-20), registered with a fresh witness
// notice, re-posted once per UTC day at a uniformly random time of that day (rev 3, N-4).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ANetResearch/ANetCore/fedroster"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// StandbyPath and StandbyLeavePath are the standby routes (3.3.6).
const (
	StandbyPath      = "/v4/mailbox/standby"
	StandbyLeavePath = "/v4/mailbox/standby:leave"
)

// standbyWeek is the re-evaluation interval of an automatic standby (3.3.3).
const standbyWeek = 7 * 24 * time.Hour

// standbyFile is <data>/hubq/standby.json: the automatic choice and when it was made.
const standbyFile = "standby.json"

// standbyHub is one standby hub of an identity.
type standbyHub struct {
	key string // API key
	aid string // roster AID
}

// standbyState is the registration state at one standby hub.
type standbyState struct {
	registered bool
	// repost: a key event happened; the registration is posted again as soon as the witness
	// supplies a notice about the new tip (rev 5, 3.3.4), at repostAt at the earliest.
	repost   bool
	repostAt time.Time
	nextPost time.Time // the daily re-post
	retryAt  time.Time
	failures int
	// postedKEL is the digest of the key history of the last accepted registration: a re-post
	// with the same history is not sent (review S-1). noticeAt is when a notice last cleared the
	// re-post's back-off (at most once a minute).
	postedKEL [32]byte
	noticeAt  time.Time
	// rowExp is the expiry the standby gave for the row at the last accepted registration: one
	// accepted after it follows a gap, as the standby may have deleted the row (review N-1).
	rowExp time.Time
}

// standbyChoice is standby.json.
type standbyChoice struct {
	Hub      string `json:"hub"` // roster AID of the automatic standby
	ChosenAt int64  `json:"chosen_at"`
}

// standbyRequest is the body of POST /v4/mailbox/standby.
type standbyRequest struct {
	AID     string `json:"aid"`
	KEL     string `json:"kel"`
	Keys    string `json:"keys"`
	Notice  string `json:"notice"`
	PrevSeq uint64 `json:"prev_seq"`
}

// standbyAnswer is its 200 answer.
type standbyAnswer struct {
	Status  string `json:"status"`
	Witness string `json:"witness"`
	Exp     uint64 `json:"exp"`
}

// rendezvous is SHA-256(identity AID || 0x00 || hub AID), the order of the automatic choice.
func rendezvous(identityAID, hubAID string) []byte {
	h := sha256.New()
	h.Write([]byte(identityAID))
	h.Write([]byte{0})
	h.Write([]byte(hubAID))
	return h.Sum(nil)
}

// chooseStandby is the automatic choice of 3.3.3 from the roster and the held records only:
// roster hubs with role mailbox, other than the home hub, not excluded, whose record says
// standby open; those in another region than the home hub preferred; among them the smallest
// rendezvous hash. "" when there is none.
func chooseStandby(r *heldRoster, records func(aid string) *fedroster.Record, identityAID, homeKey string, excluded map[string]bool) string {
	home := r.entryByKey(homeKey)
	if home == nil {
		return ""
	}
	var best, bestOther []byte
	var pick, pickOther string
	for _, e := range r.Hubs {
		k, err := hubKey(e.API)
		if err != nil || k == homeKey || excluded[k] || !e.Has(fedroster.RoleMailbox) {
			continue
		}
		rec := records(e.AID)
		if rec == nil || rec.Standby != fedroster.MailboxOpen {
			continue
		}
		h := rendezvous(identityAID, e.AID)
		if e.Region != home.Region {
			if pickOther == "" || bytes.Compare(h, bestOther) < 0 {
				bestOther, pickOther = h, e.AID
			}
		} else if pick == "" || bytes.Compare(h, best) < 0 {
			best, pick = h, e.AID
		}
	}
	if pickOther != "" {
		return pickOther
	}
	return pick
}

// excludedKeys are node.json hubs.exclude as keys.
func (p *Pool) excludedKeys() map[string]bool {
	out := map[string]bool{}
	for _, u := range p.cfg.Exclude {
		if k, err := hubKey(u); err == nil {
			out[k] = true
		}
	}
	return out
}

func (m *member) choicePath() string {
	if d := m.id.QueueDir(); d != "" {
		return filepath.Join(d, standbyFile)
	}
	return ""
}

func (m *member) loadChoice() standbyChoice {
	var c standbyChoice
	if p := m.choicePath(); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(b, &c)
		}
	}
	return c
}

func (m *member) saveChoice(c standbyChoice) {
	p := m.choicePath()
	if p == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	b, _ := json.Marshal(c)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, p)
	}
}

// chooseStandbys sets the identity's standby hubs from config.json standby_hubs and the roster;
// it reports whether they changed. A home hub outside the roster has none (3.4.5), and so has an
// identity while no usable roster is held.
func (m *member) chooseStandbys(now time.Time) bool {
	p := m.p
	var r *heldRoster
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs != nil {
		r = rs.current()
	}
	var want []standbyHub
	if r != nil && r.entryByKey(m.homeKey) != nil {
		auto, urls := m.id.StandbyHubs()
		excluded := p.excludedKeys()
		if !auto {
			for _, u := range urls {
				k, err := hubKey(u)
				if err != nil || k == m.homeKey || excluded[k] || len(want) == 2 {
					continue
				}
				if e := r.entryByKey(k); e != nil && e.Has(fedroster.RoleMailbox) {
					want = append(want, standbyHub{key: k, aid: e.AID})
				}
			}
		} else {
			c := m.loadChoice()
			cur := r.Hub(c.Hub)
			reeval := c.Hub == "" || now.Sub(time.UnixMilli(c.ChosenAt)) >= standbyWeek
			if reeval && cur != nil && c.Hub != "" && !m.standbyGone(r, rs, cur) {
				// Weekly: kept unless it has been down for more than 24 h, closed its standby
				// registrations or left the roster.
				reeval = false
			}
			if reeval {
				aid := chooseStandby(r, rs.record, m.aid, m.homeKey, excluded)
				if aid != c.Hub || c.Hub == "" {
					c = standbyChoice{Hub: aid, ChosenAt: now.UnixMilli()}
					m.saveChoice(c)
				}
				cur = r.Hub(c.Hub)
			}
			if cur != nil {
				if k, err := hubKey(cur.API); err == nil && k != m.homeKey {
					want = append(want, standbyHub{key: k, aid: cur.AID})
				}
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	same := len(want) == len(m.standbys)
	for i := 0; same && i < len(want); i++ {
		same = want[i] == m.standbys[i]
	}
	if same {
		return false
	}
	m.standbys = want
	if m.sbState == nil {
		m.sbState = map[string]*standbyState{}
	}
	for _, s := range want {
		if m.sbState[s.key] == nil {
			m.sbState[s.key] = &standbyState{}
		}
	}
	return true
}

// standbyGone reports whether the current automatic standby may be replaced (3.3.3).
func (m *member) standbyGone(r *heldRoster, rs *rosterState, cur *fedroster.Hub) bool {
	if r.Hub(cur.AID) == nil {
		return true
	}
	if rec := rs.record(cur.AID); rec != nil && rec.Standby != fedroster.MailboxOpen {
		return true
	}
	k, err := hubKey(cur.API)
	if err != nil {
		return true
	}
	if h := m.p.hubByKey(k); h != nil {
		st, since := h.hl.snapshot()
		if st == nodesvc.HubDown && m.p.now().Sub(since) > 24*time.Hour {
			return true
		}
	}
	return false
}

// nextUTCDayRandom is a uniformly random time of the UTC day after now's.
func nextUTCDayRandom(now time.Time) time.Time {
	day := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	return day.Add(time.Duration(randFloat() * float64(24*time.Hour)))
}

// standbyStep registers or re-posts what is due and says how long until the next is due.
func (m *member) standbyStep(now time.Time) time.Duration {
	wait := time.Hour
	for _, sb := range m.standbyList() {
		m.mu.Lock()
		st := m.sbState[sb.key]
		m.mu.Unlock()
		if st == nil {
			continue
		}
		m.mu.Lock()
		daily := st.registered && !now.Before(st.nextPost)
		repost := st.registered && st.repost && !now.Before(st.repostAt)
		due := !st.registered && !now.Before(st.retryAt) || daily || repost
		m.mu.Unlock()
		if due {
			_ = m.registerStandby(sb, st, now, repost && !daily)
		}
		m.mu.Lock()
		next := st.nextPost
		if !st.registered {
			next = st.retryAt
		} else if st.repost && st.repostAt.Before(next) {
			next = st.repostAt
		}
		m.mu.Unlock()
		if d := next.Sub(now); d < wait {
			wait = d
		}
	}
	return wait
}

// repostAfterKeyEvent makes the registration at every standby due now: after a key event the
// standby confirms the extension only through a registration that carries a notice about the new
// tip (rev 5, 3.3.4). While the witness has not supplied that notice, StandbyMaterial fails and
// the post is retried, at once when a notice arrives (noticeHanded) and else with back-off.
func (m *member) repostAfterKeyEvent() {
	m.mu.Lock()
	for _, st := range m.sbState {
		if !st.repost {
			st.repost, st.repostAt = true, time.Time{}
		}
	}
	m.mu.Unlock()
	m.wakeStandby()
}

// noticeHanded is called after a notice from the home hub reached the identity: a re-post that
// waits for one is tried at once, at most once a minute per standby (review S-1), so that a home
// hub's notices cannot drive registrations at a standby that refuses them.
func (m *member) noticeHanded() {
	now := m.p.now()
	m.mu.Lock()
	pending := false
	for _, st := range m.sbState {
		if st.repost && now.Sub(st.noticeAt) >= time.Minute {
			pending = true
			st.repostAt, st.noticeAt = time.Time{}, now
		}
	}
	m.mu.Unlock()
	if pending {
		m.wakeStandby()
	}
}

// registerStandby posts the registration at sb and records the outcome in st. repostOnly: the
// post is only the re-post after a key event; it is not sent when the standby already holds the
// key history it would carry (review S-1). The first accepted registration, and one after a gap
// (the standby had lost the mailbox), is followed by the live revocations (review N-1).
func (m *member) registerStandby(sb standbyHub, st *standbyState, now time.Time, repostOnly bool) error {
	m.postMu.Lock()
	defer m.postMu.Unlock()
	mat, err := m.id.StandbyMaterial()
	var digest [32]byte
	gap := false
	if err == nil {
		digest = sha256.Sum256(mat.KEL)
		m.mu.Lock()
		same := repostOnly && st.registered && digest == st.postedKEL
		if same {
			st.repost = false
		}
		m.mu.Unlock()
		if same {
			return nil
		}
		var exp time.Time
		exp, err = m.postStandby(sb, mat)
		if err == nil {
			m.mu.Lock()
			gap = !st.rowExp.IsZero() && now.After(st.rowExp)
			st.rowExp = exp
			m.mu.Unlock()
		}
	}
	if err == nil {
		m.mu.Lock()
		first := !st.registered
		m.mu.Unlock()
		if first || gap {
			// Queued before the subscription starts, so that the step-0 refusal covers the
			// first row the standby hands over.
			m.publishLiveRevocations(sb)
		}
		m.mu.Lock()
		if first {
			// Subscribed from now on (review L-1).
			safego.Go(m.p.ctx, "hubpool.reconcile", m.p.reconcile)
		}
		if st.repost {
			m.p.cnt.inc(cntStandbyRepost)
		}
		st.registered, st.failures, st.retryAt, st.repost, st.postedKEL = true, 0, time.Time{}, false, digest
		if !repostOnly {
			st.nextPost = nextUTCDayRandom(now)
		}
		m.mu.Unlock()
		return nil
	}
	m.mu.Lock()
	steps := m.p.timing.QueueSteps
	d := jitter(steps[min(st.failures, len(steps)-1)], 0.25)
	st.failures++
	switch {
	case repostOnly:
		st.repostAt = now.Add(d)
	case st.registered:
		// A failed re-post is retried; the registration itself stays.
		st.retryAt = now.Add(d)
		st.nextPost = st.retryAt
	default:
		st.retryAt = now.Add(d)
	}
	m.mu.Unlock()
	return err
}

// publishLiveRevocations queues the identity's live revocations for the standby sb, which has
// just accepted a first registration or one after a gap: the registration carries none, and the
// daemon publishes only new ones (review N-1). Until sb confirms them, envelopes it hands over
// under those capabilities are refused at step 0.
func (m *member) publishLiveRevocations(sb standbyHub) {
	lister, ok := m.id.(nodesvc.RevocationLister)
	if !ok {
		return
	}
	ids, err := lister.LiveRevocations()
	if err != nil {
		m.p.logf("hubpool: %s: the live revocations could not be read for %s: %v", m.name, hostOf(sb.key), err)
		return
	}
	if len(ids) == 0 {
		return
	}
	if err := m.publishTo(sb, nodesvc.Publication{Kind: nodesvc.PublishRevocations, CapIDs: ids}); err != nil {
		m.p.logf("hubpool: %s: the live revocations were not all queued for %s: %v", m.name, hostOf(sb.key), err)
	}
	m.p.cnt.add(cntStandbyLiveRevoke, uint64(len(ids)))
}

// postStandby sends POST /v4/mailbox/standby to one standby hub, signed for its roster AID.
func (m *member) postStandby(sb standbyHub, mat nodesvc.StandbyMaterial) (exp time.Time, err error) {
	body := standbyRequest{AID: m.aid, KEL: hubapi.B64(mat.KEL), Keys: hubapi.B64(mat.Keys),
		Notice: hubapi.B64(mat.Notice), PrevSeq: mat.PrevSeq}
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()
	var out standbyAnswer
	_, err = m.p.httpc.signed(ctx, m.id, sb.key, sb.aid, relayauth.ActionStandby, http.MethodPost, StandbyPath, body, &out)
	if h := m.p.hubByKey(sb.key); h != nil {
		h.https(exchangeOK(err))
	}
	if err != nil {
		m.p.cnt.inc(cntStandbyFailed)
		if s := statusOf(err); s != 0 {
			m.p.logf("hubpool: %s: the standby registration at %s was refused (%d %s)", m.name, hostOf(sb.key), s, reasonOf(err))
		}
		return time.Time{}, err
	}
	if out.Status != "standby" {
		m.p.cnt.inc(cntStandbyFailed)
		return time.Time{}, errors.New("hubpool: the standby answer does not read")
	}
	m.p.cnt.inc(cntStandbyPosted)
	// The standby holds the mailbox now: its subscription can be (re)tried at once.
	if h := m.p.hubByKey(sb.key); h != nil {
		h.poke()
	}
	if out.Exp > 0 && out.Exp <= math.MaxInt64 {
		exp = time.UnixMilli(int64(out.Exp))
	}
	return exp, nil
}

// leaveStandby sends POST /v4/mailbox/standby:leave to the hub at key (anet hub standby remove).
func (m *member) leaveStandby(ctx context.Context, key, aid string) (pending uint64, err error) {
	var out struct {
		Status  string `json:"status"`
		Pending uint64 `json:"pending"`
	}
	_, err = m.p.httpc.signed(ctx, m.id, key, aid, relayauth.ActionStandbyLeave, http.MethodPost, StandbyLeavePath, struct{}{}, &out)
	return out.Pending, err
}

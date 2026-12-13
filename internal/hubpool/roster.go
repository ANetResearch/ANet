package hubpool

// roster.go: roster bootstrap and refresh (3.4.5), the federation key state (3.4.2, SR-9, rev 4)
// and the hub records with the token-key log (3.4.3, rev 3 N-3, rev 4 F-4).
//
// The source rule: every record passed to fedroster.VerifyRecord carries as source the AID of
// the roster hub whose API URL this node requested /v4/hubs from, over its own connection to that
// URL. It is never read from the answer (sourceOf). Records are public and replayable; a source
// taken from the answer would let a hub be its own second source and void the token-key
// confirmation of 4.3.2.

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/fedroster"
	"github.com/ANetResearch/ANetCore/identity"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// hubsFile is <node dir>/hubs.json (3.5.2).
const hubsFile = "hubs.json"

// hubsFormat is the format member of hubs.json.
const hubsFormat = "hubs/1"

// Bounds of what a /v4/hubs answer may carry.
const (
	maxHubsAnswer = 2 << 20
	maxServedKEL  = 64 << 10
	maxKELEvents  = 256
)

// hubsAnswer is GET /v4/hubs (3.4.4).
type hubsAnswer struct {
	Roster  string `json:"roster"`
	Sig     string `json:"sig"`
	Records []struct {
		Record string `json:"record"`
		Sig    string `json:"sig"`
		KEL    string `json:"kel"`
	} `json:"records"`
	Chain []struct {
		Roster string `json:"roster"`
		Sig    string `json:"sig"`
	} `json:"chain,omitempty"`
}

// hubsJSON is the persisted state (hubs.json): federation key state, the held roster, the records
// and KELs the node holds per hub, and the token-key log.
type hubsJSON struct {
	Format      string                    `json:"format"`
	Epoch       uint64                    `json:"epoch"`
	CurrentKey  string                    `json:"current_key,omitempty"`
	Roster      string                    `json:"roster,omitempty"`
	Sig         string                    `json:"sig,omitempty"`
	Fetched     int64                     `json:"fetched,omitempty"`
	Provisional bool                      `json:"provisional,omitempty"`
	KeyVoid     bool                      `json:"key_void,omitempty"`
	KeyRotated  bool                      `json:"key_rotated,omitempty"`
	Records     []recordJSON              `json:"records,omitempty"`
	KELs        []kelJSON                 `json:"kels,omitempty"`
	TokenKeys   []fedroster.TokenKeyEntry `json:"token_keys,omitempty"`
}

type recordJSON struct {
	Record string `json:"record"`
	Sig    string `json:"sig"`
}

type kelJSON struct {
	AID string `json:"aid"`
	KEL string `json:"kel"`
}

// heldRoster is the held roster with its entries by API key.
type heldRoster struct {
	*fedroster.Roster
	byKey map[string]*fedroster.Hub
}

func newHeldRoster(r *fedroster.Roster) *heldRoster {
	h := &heldRoster{Roster: r, byKey: map[string]*fedroster.Hub{}}
	for _, e := range r.Hubs {
		if k, err := hubKey(e.API); err == nil {
			h.byKey[k] = e
		}
	}
	return h
}

// entryByKey is the roster entry whose API URL is key, or nil.
func (h *heldRoster) entryByKey(key string) *fedroster.Hub {
	if h == nil {
		return nil
	}
	return h.byKey[key]
}

// apiOf is the API URL of the roster hub aid.
func (h *heldRoster) apiOf(aid string) string {
	if e := h.Hub(aid); e != nil {
		return e.API
	}
	return ""
}

// usable: the held roster may still be used (until the expiry grace ends, 3.4.2).
func (h *heldRoster) usable(now uint64) bool { return h != nil && h.Usable(now) }

// rosterState is the node's roster cache.
type rosterState struct {
	p   *Pool
	dir string

	mu          sync.Mutex
	ks          fedroster.KeyState
	held        *heldRoster
	records     map[string]*fedroster.Record
	recSigs     map[string][]byte
	kels        map[string][]identity.SignedEvent
	log         *fedroster.TokenKeyLog
	fetched     time.Time
	provisional bool
	keyVoid     bool
	keyRotated  bool
	lastKick    time.Time
	// refreshMu serialises refreshes: each fetchFrom verifies against the state it read and then
	// stores what it accepted, so two at once could roll the key state back (review M-3).
	refreshMu sync.Mutex
	// broken: hubs.json exists but does not read (or its token-key log does not): the roster
	// client fetches nothing and never writes the file, so a local fault cannot reset the key
	// state to the compiled keys (review L-2, L-3); anet doctor reports it.
	broken bool
	kickCh chan string
}

// loadRosterState reads hubs.json (a missing file is a party without state) and applies the key
// epoch rule (3.4.2 rule 7).
func loadRosterState(p *Pool, dir string) (*rosterState, error) {
	rs := &rosterState{p: p, dir: dir, records: map[string]*fedroster.Record{}, recSigs: map[string][]byte{},
		kels: map[string][]identity.SignedEvent{}, log: fedroster.NewTokenKeyLog(), kickCh: make(chan string, 1)}
	rs.ks = fedroster.StartKeyState(fedroster.KeyState{}, p.epoch())
	if dir == "" {
		return rs, nil
	}
	b, err := os.ReadFile(filepath.Join(dir, hubsFile))
	if errors.Is(err, os.ErrNotExist) {
		return rs, nil
	}
	if err != nil {
		rs.broken = true
		return rs, err
	}
	var hj hubsJSON
	if err := json.Unmarshal(b, &hj); err != nil || hj.Format != hubsFormat {
		rs.broken = true
		return rs, fmt.Errorf("%s does not read; the roster is not fetched until it is repaired or removed", hubsFile)
	}
	persisted := fedroster.KeyState{Epoch: hj.Epoch}
	if k, err := hubapi.DecodeB64(hj.CurrentKey, ed25519.PublicKeySize); err == nil {
		persisted.Current = ed25519.PublicKey(k)
	}
	if hj.Roster != "" {
		rb, err1 := hubapi.DecodeB64(hj.Roster, -1)
		sig, err2 := hubapi.DecodeB64(hj.Sig, ed25519.SignatureSize)
		if err1 == nil && err2 == nil {
			if r, err := fedroster.ParseRoster(rb); err == nil {
				persisted.Held, persisted.HeldSig = r, sig
			}
		}
	}
	rs.ks = fedroster.StartKeyState(persisted, p.epoch())
	if rs.ks.Held != nil {
		rs.held = newHeldRoster(rs.ks.Held)
		rs.fetched = time.UnixMilli(hj.Fetched)
		rs.provisional = hj.Provisional
	}
	rs.keyVoid, rs.keyRotated = hj.KeyVoid, hj.KeyRotated
	log, err := fedroster.LoadTokenKeyLog(hj.TokenKeys)
	if err != nil {
		rs.broken = true
		return rs, fmt.Errorf("the token-key log in %s does not read: %v; the roster is not fetched until it is repaired or removed", hubsFile, err)
	}
	rs.log = log
	// The sightings follow the held roster: none of a roster the epoch rule discarded (review L-2).
	rs.log.Retain(rs.ks.Held)
	for _, kj := range hj.KELs {
		kb, err := hubapi.DecodeB64(kj.KEL, -1)
		if err != nil {
			continue
		}
		if kel, err := identity.UnmarshalKEL(kb); err == nil {
			rs.kels[kj.AID] = kel
		}
	}
	if rs.held != nil {
		for _, rj := range hj.Records {
			rb, err1 := hubapi.DecodeB64(rj.Record, -1)
			sig, err2 := hubapi.DecodeB64(rj.Sig, -1)
			if err1 != nil || err2 != nil {
				continue
			}
			if rec, err := fedroster.ParseRecord(rb); err == nil && rs.held.Hub(rec.AID) != nil {
				rs.records[rec.AID], rs.recSigs[rec.AID] = rec, sig
			}
		}
	}
	return rs, nil
}

// save writes hubs.json (0600, atomically).
func (rs *rosterState) save() {
	if rs.dir == "" || rs.broken {
		return
	}
	rs.mu.Lock()
	hj := hubsJSON{Format: hubsFormat, Epoch: rs.ks.Epoch, Provisional: rs.provisional, KeyVoid: rs.keyVoid,
		KeyRotated: rs.keyRotated, TokenKeys: rs.log.Entries()}
	if len(rs.ks.Current) == ed25519.PublicKeySize {
		hj.CurrentKey = hubapi.B64(rs.ks.Current)
	}
	if rs.ks.Held != nil {
		hj.Roster, hj.Sig = hubapi.B64(rs.ks.Held.Raw), hubapi.B64(rs.ks.HeldSig)
		hj.Fetched = rs.fetched.UnixMilli()
	}
	for aid, rec := range rs.records {
		hj.Records = append(hj.Records, recordJSON{Record: hubapi.B64(rec.Raw), Sig: hubapi.B64(rs.recSigs[aid])})
	}
	for aid, kel := range rs.kels {
		if b, err := identity.MarshalKEL(kel); err == nil {
			hj.KELs = append(hj.KELs, kelJSON{AID: aid, KEL: hubapi.B64(b)})
		}
	}
	rs.mu.Unlock()
	b, err := json.MarshalIndent(hj, "", " ")
	if err != nil {
		return
	}
	tmp := filepath.Join(rs.dir, hubsFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		rs.p.logf("hubpool: write %s: %v", hubsFile, err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(rs.dir, hubsFile)); err != nil {
		rs.p.logf("hubpool: write %s: %v", hubsFile, err)
	}
}

// current is the held roster while it is usable, else nil.
func (rs *rosterState) current() *heldRoster {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.held == nil || !rs.held.usable(rs.p.nowMS()) {
		return nil
	}
	return rs.held
}

// provisionalNow reports whether the held roster was confirmed by one roster hub only.
func (rs *rosterState) provisionalNow() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.provisional
}

// heldKey is the current federation key of the held state (nil for none).
func (rs *rosterState) heldKey() []byte {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.ks.Current
}

// heldSeq is the seq of the held roster (0 for none).
func (rs *rosterState) heldSeq() uint64 {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.held == nil {
		return 0
	}
	return rs.held.Seq
}

// record is the held record of hub aid.
func (rs *rosterState) record(aid string) *fedroster.Record {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.records[aid]
}

// KeyTransitionMissed reports "roster key transition missed" (3.4.2, rev 4): a served roster or
// chain was refused for roster_key_void.
func (p *Pool) KeyTransitionMissed() bool {
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.keyVoid
}

// Confirmed is fedroster's second-source test on the node's token-key log (4.3.2): the token
// client (D3) requests tokens under (hub, kid) only when it holds.
func (p *Pool) Confirmed(hub string, kid uint64) ([]byte, bool) {
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs == nil {
		return nil, false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.log.Confirmed(hub, kid)
}

// status is the roster line of POST /node/hubs.
func (rs *rosterState) status() *nodesvc.RosterStatus {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.held == nil {
		return nil
	}
	now := rs.p.nowMS()
	return &nodesvc.RosterStatus{Seq: rs.held.Seq, Issued: time.UnixMilli(int64(rs.held.Issued)),
		Expires: time.UnixMilli(int64(rs.held.Expires)), Fetched: rs.fetched, Valid: !rs.held.Expired(now),
		InGrace: rs.held.Expired(now) && rs.held.Usable(now), Hubs: len(rs.held.Hubs), KeyRotate: rs.keyRotated}
}

// kick asks for a refresh soon (at most once per 30 s).
func (rs *rosterState) kick(why string) {
	rs.mu.Lock()
	now := rs.p.now()
	if now.Sub(rs.lastKick) < 30*time.Second && !rs.lastKick.IsZero() {
		rs.mu.Unlock()
		return
	}
	rs.lastKick = now
	rs.mu.Unlock()
	select {
	case rs.kickCh <- why:
	default:
	}
}

// run refreshes at start when the held state is missing or older than the refresh interval,
// then every 6 h ±10 % (every 10 minutes while provisional), and when kicked.
func (rs *rosterState) run(ctx context.Context) {
	if rs.broken {
		rs.p.logf("hubpool: %s does not read; the roster is not fetched and the file is left as it is", hubsFile)
		return
	}
	if len(rs.p.fedKeys()) == 0 && rs.heldKey() == nil {
		// No federation key is compiled in and none is held: no roster can be verified, so none
		// is asked for. Every identity stays on its home hub (3.4.2 after the expiry grace).
		rs.p.logf("hubpool: no federation key in this build; the roster is not fetched")
		return
	}
	for {
		rs.mu.Lock()
		var wait time.Duration
		switch {
		case rs.held == nil:
			wait = 0
		case rs.provisional:
			wait = rs.p.timing.Provisional - rs.p.now().Sub(rs.fetched)
		default:
			wait = jitter(rs.p.timing.Roster, 0.10) - rs.p.now().Sub(rs.fetched)
		}
		rs.mu.Unlock()
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			case <-rs.kickCh:
				t.Stop()
			}
		} else if ctx.Err() != nil {
			return
		}
		if err := rs.refresh(ctx, "scheduled"); err != nil {
			// Nothing answered: try again after a provisional interval.
			t := time.NewTimer(rs.p.timing.Provisional)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			case <-rs.kickCh:
				t.Stop()
			}
		}
	}
}

// candidates are the hubs a refresh asks (3.4.5): every compiled seed and every mailbox hub of the
// node's identities, in random order. Nothing else is asked (SR-20).
func (rs *rosterState) candidates() []string {
	seen := map[string]bool{}
	var out []string
	add := func(raw string) {
		k, err := hubKey(raw)
		if err != nil || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	for _, s := range rs.p.seeds() {
		add(s)
	}
	rs.p.mu.Lock()
	for _, m := range rs.p.members {
		add(m.homeKey)
		for _, sb := range m.standbyKeys() {
			add(sb)
		}
	}
	rs.p.mu.Unlock()
	for i := len(out) - 1; i > 0; i-- {
		j := int(randFloat() * float64(i+1))
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// errNoAnswer: no roster hub answered a refresh.
var errNoAnswer = errors.New("hubpool: no roster hub answered")

// refresh asks the candidates until two distinct roster hubs have answered (SR-9). With one
// answer the result is provisional and the refresh repeats every 10 minutes (rev 3, N-13).
func (rs *rosterState) refresh(ctx context.Context, why string) error {
	if rs.broken || len(rs.p.fedKeys()) == 0 && rs.heldKey() == nil {
		return errNoAnswer
	}
	rs.refreshMu.Lock()
	defer rs.refreshMu.Unlock()
	answered := map[string]bool{}
	changed := false
	for _, base := range rs.candidates() {
		if len(answered) >= 2 {
			break
		}
		_, ch, ok := rs.fetchFrom(ctx, base)
		if ok {
			// Distinct roster hubs count, by roster AID; a hub outside the roster does not.
			if r := rs.current(); r != nil {
				if src := sourceOf(r, base); src != "" {
					answered[src] = true
				}
			}
		}
		changed = changed || ch
	}
	rs.mu.Lock()
	if len(answered) > 0 {
		rs.fetched = rs.p.now()
		rs.provisional = len(answered) < 2
	}
	rs.mu.Unlock()
	if len(answered) > 0 || changed {
		rs.save()
	}
	if changed {
		rs.p.rosterChanged()
	}
	if len(answered) == 0 {
		return errNoAnswer
	}
	return nil
}

// sourceOf is the AID of the roster hub whose API URL is base (the hub this node asked), "" when
// base is not a roster hub. It is the only source records are attributed to.
func sourceOf(r *heldRoster, base string) string {
	if e := r.entryByKey(base); e != nil {
		return e.AID
	}
	return ""
}

// fetchFrom asks one hub for /v4/hubs and applies the answer. ok: the hub answered with a roster
// this node verifies (its own roster, or one older than the held one).
func (rs *rosterState) fetchFrom(ctx context.Context, base string) (source string, changed, ok bool) {
	path := "/v4/hubs"
	if seq := rs.heldSeq(); seq > 0 {
		path += "?since=" + strconv.FormatUint(seq, 10)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var ans hubsAnswer
	rep, err := rs.p.httpc.anonGet(cctx, base, path, &ans)
	if h := rs.p.hubByKey(base); h != nil {
		h.https(exchangeOK(err))
	}
	if err != nil || len(rep.Body) > maxHubsAnswer {
		return "", false, false
	}
	rb, err1 := hubapi.DecodeB64(ans.Roster, -1)
	sig, err2 := hubapi.DecodeB64(ans.Sig, ed25519.SignatureSize)
	if err1 != nil || err2 != nil {
		rs.p.cnt.inc(cntRosterRefused)
		return "", false, false
	}
	var chain []fedroster.Signed
	for _, c := range ans.Chain {
		cb, e1 := hubapi.DecodeB64(c.Roster, -1)
		cs, e2 := hubapi.DecodeB64(c.Sig, ed25519.SignatureSize)
		if e1 != nil || e2 != nil {
			rs.p.cnt.inc(cntRosterRefused)
			return "", false, false
		}
		chain = append(chain, fedroster.Signed{Bytes: cb, Sig: cs})
	}
	now := rs.p.nowMS()
	rs.mu.Lock()
	ks := rs.ks
	rs.mu.Unlock()
	next, err := ks.Accept(fedroster.Signed{Bytes: rb, Sig: sig}, chain, rs.p.fedKeys(), now)
	switch {
	case err == nil:
	case errors.Is(err, fedroster.ErrRosterRollback):
		// An older roster than the held one: the hub answered, and lags. fedroster refuses the
		// seq before it checks the signature, so the answer counts only when a federation key
		// this node trusts signed it (review N-2).
		if !rollbackSigned(ks, rs.p.fedKeys(), rb, sig, now) {
			rs.p.cnt.inc(cntRosterRefused)
			return "", false, false
		}
		return "", false, true
	default:
		rs.p.cnt.inc(cntRosterRefused)
		if errors.Is(err, fedroster.ErrRosterKeyVoid) || (errors.Is(err, fedroster.ErrRosterSignature) && ks.Held != nil) {
			rs.p.cnt.inc(cntRosterKeyVoid)
			rs.mu.Lock()
			if !rs.keyVoid {
				rs.p.logf("hubpool: roster key transition missed: %s served a roster this node's federation key state refuses; update anet", hostOf(base))
			}
			rs.keyVoid = true
			rs.mu.Unlock()
		}
		return "", false, false
	}
	rs.mu.Lock()
	oldSeq := uint64(0)
	if rs.held != nil {
		oldSeq = rs.held.Seq
	}
	rotated := ks.Current != nil && !ks.Current.Equal(next.Current)
	hadHeld := rs.held != nil
	rs.ks = next
	rs.held = newHeldRoster(next.Held)
	rs.keyVoid = false
	if rotated {
		rs.keyRotated = true
	}
	if next.Held.Seq > oldSeq || !hadHeld {
		changed = true
		rs.p.cnt.inc(cntRosterAccepted)
		rs.log.Retain(next.Held)
		for aid := range rs.records {
			if next.Held.Hub(aid) == nil {
				delete(rs.records, aid)
				delete(rs.recSigs, aid)
			}
		}
	}
	held := rs.held
	rs.mu.Unlock()
	source = sourceOf(held, base)
	if source == "" {
		return "", changed, true
	}
	for _, e := range ans.Records {
		if rs.applyRecord(held, source, e.Record, e.Sig, e.KEL, now) {
			changed = true
		}
	}
	rs.mu.Lock()
	rs.log.Prune(now)
	rs.mu.Unlock()
	return source, changed, true
}

// rollbackSigned reports whether an older roster than the held one is signed by a federation key
// this node trusts: the current key, the held roster's pending next key, or a key compiled into
// the binary.
func rollbackSigned(ks fedroster.KeyState, compiled []ed25519.PublicKey, b, sig []byte, now uint64) bool {
	keys := append([]ed25519.PublicKey{ks.Current, ks.Pending(now)}, compiled...)
	for _, k := range keys {
		if k != nil && fedroster.VerifyRosterSig(k, b, sig) {
			return true
		}
	}
	return false
}

// applyRecord verifies one record served by source and keeps it when it is newer. It reports
// whether the held record changed.
func (rs *rosterState) applyRecord(held *heldRoster, source, recB64, sigB64, kelB64 string, now uint64) bool {
	rb, err1 := hubapi.DecodeB64(recB64, -1)
	sig, err2 := hubapi.DecodeB64(sigB64, -1)
	kb, err3 := hubapi.DecodeB64(kelB64, -1)
	if err1 != nil || err2 != nil || err3 != nil || len(kb) > maxServedKEL || len(rb) > fedroster.MaxRecordBytes {
		rs.p.cnt.inc(cntRecordRefused)
		return false
	}
	pre, err := fedroster.ParseRecord(rb)
	if err != nil {
		rs.p.cnt.inc(cntRecordRefused)
		return false
	}
	kel, err := identity.UnmarshalKEL(kb)
	if err != nil || len(kel) > maxKELEvents {
		rs.p.cnt.inc(cntRecordRefused)
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	h := fedroster.Held{KEL: rs.kels[pre.AID], Record: rs.records[pre.AID]}
	rec, keep, err := fedroster.VerifyRecord(held.Roster, fedroster.Signed{Bytes: rb, Sig: sig}, kel, h, rs.log, source, now)
	switch {
	case errors.Is(err, fedroster.ErrEquivocation):
		rs.p.cnt.inc(cntRecordEquivoc)
		rs.p.logf("hubpool: record equivocation: %s published a token key that differs from one held for the same week; the earlier record stays held", hostOf(held.apiOf(pre.AID)))
		return false
	case errors.Is(err, fedroster.ErrKELFork):
		rs.p.cnt.inc(cntKELFork)
		rs.p.logf("hubpool: the key histories served for %s fork; its records are ignored", hostOf(held.apiOf(pre.AID)))
		return false
	case err != nil:
		rs.p.cnt.inc(cntRecordRefused)
		return false
	}
	if len(keep) > len(h.KEL) {
		if err := identity.CheckNewEvents(h.KEL, keep, now, nil); err != nil {
			rs.p.cnt.inc(cntRecordRefused)
			return false
		}
	}
	rs.kels[rec.AID] = keep
	old := rs.records[rec.AID]
	if old != nil && old.Seq == rec.Seq {
		return false
	}
	rs.records[rec.AID], rs.recSigs[rec.AID] = rec, sig
	return true
}

// pushURLsFor are the push URLs of the hub at key: the held record's, in its preference order,
// for a roster hub; the API host's otherwise.
func (p *Pool) pushURLsFor(key string) []string {
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs != nil {
		if r := rs.current(); r != nil {
			if e := r.entryByKey(key); e != nil {
				if rec := rs.record(e.AID); rec != nil && len(rec.Push) > 0 && rec.Exp > p.nowMS() {
					return append([]string(nil), rec.Push...)
				}
			}
		}
	}
	return defaultPushURLs(key)
}

// HeldRosterState is what anet doctor reads of hubs.json without a running node.
type HeldRosterState struct {
	Present bool // hubs.json exists
	// KeyTransitionMissed: the last roster a hub served was refused under this binary's
	// federation key state (rev 4): the binary is older than a key transition.
	KeyTransitionMissed bool
	Provisional         bool // confirmed by one roster hub only
}

// ReadHeldRoster reads <dir>/hubs.json (dir is the node directory the pool was started with).
func ReadHeldRoster(dir string) (HeldRosterState, error) {
	b, err := os.ReadFile(filepath.Join(dir, hubsFile))
	if errors.Is(err, os.ErrNotExist) {
		return HeldRosterState{}, nil
	}
	if err != nil {
		return HeldRosterState{}, err
	}
	var hj hubsJSON
	if err := json.Unmarshal(b, &hj); err != nil || hj.Format != hubsFormat {
		return HeldRosterState{Present: true}, fmt.Errorf("%s does not read as %s", hubsFile, hubsFormat)
	}
	return HeldRosterState{Present: true, KeyTransitionMissed: hj.KeyVoid, Provisional: hj.Provisional}, nil
}

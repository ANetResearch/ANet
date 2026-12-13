package peerlink

// tokenplan.go: the token client's timing state across restarts (security review M-4, L-2).
//
// <home>/node/tokenplan.cbor, 0600, never leaves the node, holds no AID of an identity and no
// token: per relay hub the week of the last issuance, the drawn issuance time of the current week,
// the earliest redemption time, and the drawn re-admission time with the admission expiry it was
// drawn for. Without it a restart would send the weekly signed request again at once, redeem at
// start within 10 to 60 minutes of an issuance, and draw the re-admission time anew at every
// start, which are the timing signals the rules of 4.3.2 (N-4, N-9) exist to remove.
//
// The file is a closed, versioned, integer-keyed map like paths.cbor and admit.cbor (localfile.go)
// and is read by the same rules: entries sorted by hub and unique on write, a damaged file reads as
// empty, a damaged entry is ignored, a duplicate takes the later entry.
//
//	{1: v = 1, 2: [{1: hub tstr, 2: issued_kid uint, 3: planned_kid uint, 4: issue_at uint ms,
//	                5: redeem_after uint ms, 6: readmit uint ms, 7: readmit_exp uint ms}, ...]}
//
// Keys 6 and 7 are present together or not at all.
//
// The file keeps no past time (SR-5, registry PeerTokenPlanFile, ANetCore v0.17.3): a backup copy
// holding the time of a past signed issuance request beside the endpoint key could be joined with
// a hub's records to link an identity to the endpoint. issue_at is written as 0 once the issuance
// of planned_kid has been made or refused, and once it has passed (a request still due after a
// restart is then sent at once, as it would have been); redeem_after as 0 once it has passed; keys
// 6 and 7 are omitted once the re-admission they planned has been made or its time has passed (a
// restart draws it anew within the window). The client rewrites the file at the end of every step
// that changes what it would hold.
//
// A hub without an entry after a restart (a new hub, a damaged file) gets its earliest redemption
// drawn again from the start: never earlier than a uniformly random 10 to 60 minutes after it.
//
// The endpoint keys still to be withdrawn (rotation) are kept as <home>/node/peer.key.withdraw-<id>,
// each a PeerKeyFile (ANetCore peerwire, the encoding of peer.key, 0600), until no admission
// names their endpoint: a restart before the withdrawal succeeded does not lose them (L-2).

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/ANetResearch/ANetCore/peerwire"
)

const maxPlanFileBytes = 64 << 10

// withdrawPrefix names the files of endpoint keys to withdraw.
const withdrawPrefix = "peer.key.withdraw-"

func (c *TokenClient) planPath() string { return filepath.Join(c.cfg.Dir, "tokenplan.cbor") }

// planEntry is one hub's entry of tokenplan.cbor.
type planEntry struct {
	issuedKID, plannedKID uint64
	issueAt, redeemAfter  uint64
	readmit, readmitExp   uint64
	hasReadmit            bool
}

// encodePlan is the file for the entries by hub, sorted by hub.
func encodePlan(entries map[string]planEntry) ([]byte, error) {
	hubs := make([]string, 0, len(entries))
	for h := range entries {
		hubs = append(hubs, h)
	}
	sort.Strings(hubs)
	list := []map[uint64]any{}
	for _, h := range hubs {
		e := entries[h]
		m := map[uint64]any{1: h, 2: e.issuedKID, 3: e.plannedKID, 4: e.issueAt, 5: e.redeemAfter}
		if e.hasReadmit {
			m[6], m[7] = e.readmit, e.readmitExp
		}
		list = append(list, m)
	}
	return coredet.Marshal(map[uint64]any{1: uint64(1), 2: list})
}

// decodePlan reads tokenplan.cbor by the read rules above.
func decodePlan(b []byte) map[string]planEntry {
	out := map[string]planEntry{}
	if len(b) > maxPlanFileBytes {
		return out
	}
	top, err := closedMap(b, []uint64{1, 2}, 1, 2)
	var v uint64
	if err != nil || field(top, 1, &v) != nil || v != 1 {
		return out
	}
	items, err := listOf(top, 2)
	if err != nil {
		return out
	}
	for _, raw := range items {
		m, err := closedMap(raw, []uint64{1, 2, 3, 4, 5, 6, 7}, 1, 2, 3, 4, 5)
		if err != nil {
			continue
		}
		var hub string
		var e planEntry
		if field(m, 1, &hub) != nil || hub == "" || field(m, 2, &e.issuedKID) != nil || field(m, 3, &e.plannedKID) != nil ||
			field(m, 4, &e.issueAt) != nil || field(m, 5, &e.redeemAfter) != nil {
			continue
		}
		_, has6 := m[6]
		_, has7 := m[7]
		if has6 != has7 {
			continue
		}
		if has6 {
			if field(m, 6, &e.readmit) != nil || field(m, 7, &e.readmitExp) != nil {
				continue
			}
			e.hasReadmit = true
		}
		out[hub] = e
	}
	return out
}

func ms(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixMilli())
}

func fromMS(v uint64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(v))
}

// loadPlanLocked applies tokenplan.cbor to the hub states and admissions (load, once).
func (c *TokenClient) loadPlanLocked() {
	c.started = c.now()
	b, err := os.ReadFile(c.planPath())
	if err != nil {
		return
	}
	c.planOut = b
	for hub, e := range decodePlan(b) {
		st := &hubTokens{issuedKID: e.issuedKID, plannedKID: e.plannedKID, issueAt: fromMS(e.issueAt),
			redeemAfter: fromMS(e.redeemAfter)}
		c.hubs[hub] = st
		if a := c.admit[hub]; a != nil && e.hasReadmit && a.Exp == e.readmitExp {
			a.readmit = fromMS(e.readmit)
		}
	}
}

// savePlanLocked writes tokenplan.cbor from the hub states and admissions when that changes the
// file, keeping no past time (see the file comment).
func (c *TokenClient) savePlanLocked() {
	if c.cfg.Dir == "" || c.started.IsZero() {
		return
	}
	now := c.now()
	future := func(t time.Time) uint64 {
		if !t.After(now) {
			return 0
		}
		return ms(t)
	}
	entries := map[string]planEntry{}
	for hub, st := range c.hubs {
		e := planEntry{issuedKID: st.issuedKID, plannedKID: st.plannedKID, issueAt: future(st.issueAt),
			redeemAfter: future(st.redeemAfter)}
		if st.issuedKID != 0 && st.issuedKID == st.plannedKID {
			e.issueAt = 0 // the week's issuance is made or refused
		}
		if a := c.admit[hub]; a != nil && a.readmit.After(now) {
			e.readmit, e.readmitExp, e.hasReadmit = ms(a.readmit), a.Exp, true
		}
		entries[hub] = e
	}
	b, err := encodePlan(entries)
	if err == nil && bytes.Equal(b, c.planOut) {
		return
	}
	if err == nil {
		err = writeFileAtomic(c.planPath(), b)
	}
	if err == nil {
		c.planOut = b
	}
	if err != nil {
		c.logf("node: tokenplan.cbor: %v", err)
	}
}

// withdrawPath is the file of the endpoint key k to withdraw.
func (c *TokenClient) withdrawPath(k ed25519.PrivateKey) string {
	pub := k.Public().(ed25519.PublicKey)
	return filepath.Join(c.cfg.Dir, withdrawPrefix+hex.EncodeToString(pub[:8]))
}

// keepWithdrawKey writes k's file before the rotation takes effect.
func (c *TokenClient) keepWithdrawKey(k ed25519.PrivateKey) bool {
	if c.cfg.Dir == "" || len(k) != ed25519.PrivateKeySize {
		return false
	}
	b, err := (&peerwire.PeerKeyFile{V: peerwire.PeerKeyFileVersion, Seed: bytes.Clone(k.Seed()),
		Created: uint64(c.now().UnixMilli())}).Marshal()
	if err == nil {
		err = writeFileAtomic(c.withdrawPath(k), b)
	}
	if err != nil {
		c.logf("node: an endpoint key to withdraw could not be kept: %v", err)
	}
	return err == nil
}

// dropWithdrawKey removes k's file once no admission names its endpoint.
func (c *TokenClient) dropWithdrawKey(k ed25519.PrivateKey) {
	if c.cfg.Dir == "" {
		return
	}
	_ = os.Remove(c.withdrawPath(k))
}

// loadWithdrawKeysLocked reads the kept keys into c.old; a file that does not decode, or that holds
// the current key (a crash between keeping the old key and writing the new peer.key), is removed.
func (c *TokenClient) loadWithdrawKeysLocked() {
	ents, err := os.ReadDir(c.cfg.Dir)
	if err != nil {
		return
	}
	var cur ed25519.PublicKey
	if c.cfg.Key != nil {
		cur = c.cfg.Key.Public().(ed25519.PublicKey)
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), withdrawPrefix) || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(c.cfg.Dir, e.Name())
		b, err := os.ReadFile(path)
		var f *peerwire.PeerKeyFile
		if err == nil {
			f, err = peerwire.UnmarshalPeerKeyFile(b)
		}
		if err != nil {
			_ = os.Remove(path)
			continue
		}
		k := f.PrivateKey()
		if cur != nil && bytes.Equal(k.Public().(ed25519.PublicKey), cur) {
			_ = os.Remove(path)
			continue
		}
		c.old = append(c.old, k)
	}
}

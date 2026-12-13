package daemon

// peercred.go: credential v2 of connectivity v2 section 4.2 in the daemon, the security-relevant
// part of WP-D3 on the identity side:
//
//   - the learned-capability gate per peer (4.2.3, SR-4; rev 3 N-7): grant_v2 in {unknown, yes,
//     no}; in unknown every grant carries the probe (key 8, and key 7 when the rule-5 conditions
//     hold) until a message that carried it is confirmed by the peer's dack; the verdict is taken
//     only from a grant in a message whose inner ts is later than that dack's arrival plus
//     MaxSkewMillis; any grant with key 7 or 8 moves the peer to yes for good; no returns to
//     unknown after 7 days; the probe is never placed in a one-shot envelope;
//   - issuing key 7 (PeerCred, 4.2.2) only in a rule-5 grant (peer scope, class contact, a listed
//     peer, outside possibly-paid interactions), only while the peer stack runs and Local is ok,
//     only to a peer in state yes or probing; key 8 entries only in contact peer grants (SR-21),
//     the empty array otherwise; the refresh rule of 4.2.3 (a PeerCred is given again unchanged
//     until less than 2 days are left or the relay or the direct set changed);
//   - holding: the newest PeerCred from an AID replaces every earlier one, newest by the inner ts
//     of the message that carried it, ties broken by exp; an older one is ignored (4.2.4, SR-18,
//     rev 3 N-8). It is usable only while the capability it came with is the peer capability this
//     identity holds from that AID, valid and of class contact, and the AID is on the allow or
//     trust list;
//   - the admitted endpoints of the identity (4.1.4): the endpoint of every usable newest PeerCred;
//   - Reachable's condition of 4.4.1 (SR-13): this identity issued the AID a PeerCred that is
//     unexpired, carries the node's current endpoint ID, and travelled in a message the AID
//     confirmed by dack.
//
// The state lives in <data>/peer.db (SQLite), beside interactions.db, which is not altered
// (CORE-V4). What a version carried is written when the version is sealed and read when its row
// is confirmed: a row counts as confirming the probe, or a PeerCred, only when every version of
// it carried that (a dack confirms one version, and the engine does not say which).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/relayauth"
	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// Gate states (4.2.3).
const (
	gateUnknown = 0
	gateYes     = 1
	gateNo      = 2
)

// Timings of credential v2.
const (
	// gateReprobeMS: a peer in no returns to unknown after 7 days (rev 3 N-7).
	gateReprobeMS uint64 = 7 * 24 * 3600 * 1000
	// gateSkewMS: a verdict counts only from a message whose ts is later than the confirming
	// dack's arrival plus MaxSkewMillis (5 minutes).
	gateSkewMS uint64 = relayauth.MaxSkewMillis
	// peerCredLifeMS: exp = message time + 7 days, at most cap_exp (4.2.3).
	peerCredLifeMS uint64 = 7 * 24 * 3600 * 1000
	// peerCredRefreshMS: a fresh PeerCred once less than 2 days are left (4.2.3).
	peerCredRefreshMS uint64 = 2 * 24 * 3600 * 1000
	// peerSentKeepMS: what a version carried is kept at most 30 days.
	peerSentKeepMS uint64 = 30 * 24 * 3600 * 1000
	// peerAdmissionEvery: the admitted set is also recomputed this often (expiry).
	peerAdmissionEvery = 30 * time.Second
)

// Counters of credential v2.
const (
	cntPeerAddrRefused  = "peer-addr-refused"
	cntGateYes          = "peer-gate-yes"
	cntGateNo           = "peer-gate-no"
	cntPeerCredOlder    = "peer-cred-older-ignored"
	cntPeerCredReplaced = "peer-cred-replaced"
	// cntPeerLinkSenderMismatch: an envelope over the peer link whose sender's held PeerCred names
	// another endpoint, or none (L-4).
	cntPeerLinkSenderMismatch = "peer-link-sender-mismatch"
)

// peerDBFile is the store of credential v2 in the identity's data directory.
const peerDBFile = "peer.db"

var peerSchema = []string{
	// The gate per peer: state, when it was entered, and the arrival of the dack that confirmed a
	// probe (0 while none did).
	`CREATE TABLE IF NOT EXISTS gate (
	   peer TEXT PRIMARY KEY,
	   state INTEGER NOT NULL CHECK (state IN (0, 1, 2)),
	   since INTEGER NOT NULL,
	   dacked INTEGER NOT NULL DEFAULT 0
	 )`,
	// The last PeerCred issued to a peer (re-issued unchanged until a refresh is due), and the
	// newest one the peer confirmed by dack: its endpoint and exp.
	`CREATE TABLE IF NOT EXISTS issued (
	   peer TEXT PRIMARY KEY,
	   cred BLOB NOT NULL,
	   at INTEGER NOT NULL,
	   conf_endpoint BLOB,
	   conf_exp INTEGER NOT NULL DEFAULT 0
	 )`,
	// The newest PeerCred held from an issuer, the inner ts of the message that carried it and the
	// capability it came with.
	`CREATE TABLE IF NOT EXISTS held (
	   issuer TEXT PRIMARY KEY,
	   cred BLOB NOT NULL,
	   ts INTEGER NOT NULL,
	   cap_id BLOB NOT NULL
	 )`,
	// What each sealed version's grant carried (the probe, the PeerCred), by the SHA-256 of the
	// version's ack_key.
	`CREATE TABLE IF NOT EXISTS sent (
	   ack BLOB PRIMARY KEY,
	   peer TEXT NOT NULL,
	   probe INTEGER NOT NULL,
	   cred BLOB,
	   at INTEGER NOT NULL
	 )`,
}

// peerState is the open peer.db.
type peerState struct {
	mu sync.Mutex
	db *sql.DB
	// hubs is the hub pool's view of this identity (D2 sets it when the identity attaches to the
	// pool, through setIdentityHubs); nil before, and then key 8 is the empty array.
	hubs nodesvc.IdentityHubs
	// send coalesces anet.peercred/1 (peercred_send.go).
	send peerCredSendState
}

// The hub pool's attachment (hubpool_send.go, callIdentityHubsSeam) reaches setIdentityHubs
// through identityHubsSeam; this keeps the two from drifting apart unnoticed.
var _ identityHubsSeam = (*Daemon)(nil)

// setIdentityHubs records the pool's view of this identity (the seam D2's attachment fills).
func (d *Daemon) setIdentityHubs(ih nodesvc.IdentityHubs) {
	d.peer.mu.Lock()
	d.peer.hubs = ih
	d.peer.mu.Unlock()
}

// peerDB opens peer.db on first use; nil when it cannot be opened (credential v2 is then off for
// this identity: no key 7 or 8 is written, nothing is admitted, nothing is Reachable).
func (d *Daemon) peerDB() *sql.DB {
	d.peer.mu.Lock()
	defer d.peer.mu.Unlock()
	if d.peer.db != nil {
		return d.peer.db
	}
	if d.layout.Root == "" {
		return nil
	}
	db, err := sql.Open("sqlite", filepath.Join(d.layout.Root, peerDBFile)+
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(15000)")
	if err != nil {
		return nil
	}
	db.SetMaxOpenConns(1)
	for _, q := range peerSchema {
		if _, err := db.Exec(q); err != nil {
			d.logOnce("peer-db", "anet: %s: %v; direct delivery stays off for this identity", peerDBFile, err)
			_ = db.Close()
			return nil
		}
	}
	d.peer.db = db
	return db
}

func (d *Daemon) closePeerDB() {
	d.peer.mu.Lock()
	defer d.peer.mu.Unlock()
	if d.peer.db != nil {
		_ = d.peer.db.Close()
		d.peer.db = nil
	}
}

// ---- the gate

// gateRow is one peer's gate.
type gateRow struct {
	state  int
	since  uint64
	dacked uint64
}

// gateOf reads peer's gate at now: unknown when absent, and unknown again once no is 7 days old.
func (d *Daemon) gateOf(db *sql.DB, peer string, now uint64) gateRow {
	var g gateRow
	err := db.QueryRow(`SELECT state, since, dacked FROM gate WHERE peer = ?`, peer).Scan(&g.state, &g.since, &g.dacked)
	if err != nil {
		return gateRow{state: gateUnknown}
	}
	if g.state == gateNo && now >= g.since+gateReprobeMS {
		// (rev 3) N-7: a new probe cycle, so a lost or misjudged probe never latches a pair off.
		_, _ = db.Exec(`UPDATE gate SET state = ?, since = ?, dacked = 0 WHERE peer = ? AND state = ?`,
			gateUnknown, now, peer, gateNo)
		return gateRow{state: gateUnknown, since: now}
	}
	return g
}

// probing reports whether grants to a peer in g carry the probe now.
func (g gateRow) probing() bool { return g.state == gateUnknown && g.dacked == 0 }

// carries reports whether grants to a peer in g carry keys 7 and 8 (yes, or unknown before a probe
// was confirmed).
func (g gateRow) carries() bool { return g.state == gateYes || g.probing() }

// noteGrantV2 applies a grant received from peer in a message of inner time msgTS: v2 is whether
// it carried key 7 or key 8 (the empty array included).
func (d *Daemon) noteGrantV2(peer string, v2 bool, msgTS, now uint64) {
	db := d.peerDB()
	if db == nil {
		return
	}
	g := d.gateOf(db, peer, now)
	switch {
	case v2 && g.state != gateYes:
		// Any grant with key 7 or 8 moves the state to yes, which never reverts (D5).
		_, err := db.Exec(`INSERT INTO gate(peer, state, since, dacked) VALUES(?, ?, ?, 0)
		   ON CONFLICT(peer) DO UPDATE SET state = excluded.state, since = excluded.since, dacked = 0`, peer, gateYes, now)
		if err == nil {
			d.count(cntGateYes)
		}
	case !v2 && g.state == gateUnknown && g.dacked > 0 && msgTS > g.dacked+gateSkewMS:
		// The verdict: a grant from a message X sent after it processed the probe, without the keys.
		_, err := db.Exec(`UPDATE gate SET state = ?, since = ?, dacked = 0 WHERE peer = ? AND state = ? AND dacked = ?`,
			gateNo, now, peer, gateUnknown, g.dacked)
		if err == nil {
			d.count(cntGateNo)
		}
	}
}

// ---- issuing (4.2.3)

// grantV2 is what credential v2 adds to one grant.
type grantV2 struct {
	peer  *seal.PeerCred // key 7, nil for none
	mbox  *[]string      // key 8, nil for none
	probe bool           // the grant carries the probe (the peer is in unknown)
	cred  []byte         // the encoding of peer, for the record of what the version carried
}

// rule5Contact reports whether dec is a rule-5 grant of a contact peer capability (4.2.3).
func rule5Contact(dec GrantDecision) bool {
	return dec.Rule == 5 && dec.Scope == interactions.CapScopePeer && dec.Class == seal.CapClassContact
}

// grantV2For decides keys 7 and 8 for a grant of decision dec to `to`, under a capability that
// expires at capExp. oneShotEnv is a grant in a one-shot envelope (the reply capability of
// anet.card.get/1), which never carries the probe and never key 7 or key 8 entries.
func (d *Daemon) grantV2For(to string, dec GrantDecision, capExp uint64, oneShotEnv bool, now uint64) grantV2 {
	db := d.peerDB()
	if db == nil {
		return grantV2{}
	}
	g := d.gateOf(db, to, now)
	if !g.carries() || (oneShotEnv && g.state != gateYes) {
		return grantV2{}
	}
	out := grantV2{probe: g.state == gateUnknown}
	entries := []string{}
	if dec.Class == seal.CapClassContact {
		entries = d.standbyHubAIDs() // entries only in grants of class contact (SR-21)
	}
	out.mbox = seal.MboxList(entries...)
	if !oneShotEnv && rule5Contact(dec) {
		ts := dec.MsgTS
		if ts == 0 || ts > now {
			ts = now
		}
		if pc := d.peerCredToIssue(db, to, capExp, ts, now); pc != nil {
			if b, err := pc.Marshal(); err == nil {
				out.peer, out.cred = pc, b
			}
		}
	}
	return out
}

// standbyHubAIDs are the AIDs of this identity's standby mailbox hubs (0-2) for Grant key 8. The
// hub pool (D2) provides them through IdentityHubs; until it does, there are none and key 8 is the
// empty array.
func (d *Daemon) standbyHubAIDs() []string {
	var out []string
	for _, h := range d.identityHubs() {
		if h.Role == "standby" && h.AID != "" && h.AID != d.hubAID() && len(out) < seal.MaxMboxEntries {
			out = append(out, h.AID)
		}
	}
	return out
}

// identityHubs is this identity's mailbox hubs as the node's pool reports them (nil outside a node
// or before the pool is attached).
func (d *Daemon) identityHubs() []nodesvc.IdentityHub {
	d.peer.mu.Lock()
	ih := d.peer.hubs
	d.peer.mu.Unlock()
	if ih == nil {
		return nil
	}
	return ih.Hubs()
}

// peerStack is the node's peer stack while it runs, nil otherwise.
func (d *Daemon) peerStack() nodesvc.PeerStack {
	if d.host == nil {
		return nil
	}
	return d.host.Peer()
}

// peerCredToIssue is the PeerCred a rule-5 grant to `to` carries in a message of inner time ts,
// sealed now: the last one issued, while it has 2 days left, is within ts + 14 days, names the
// current endpoint and relay and (when it had direct addresses) the current direct set; else a
// fresh one with exp = ts + 7 days (at most capExp), 4.2.3. exp is counted from the message time,
// not the sealing time, because the recipient checks it against the message time (security
// review M-2). nil while the peer stack does not run or has no locator, and when a fresh one
// would not outlive the validity margin (a version sealed again near the end of its message's
// life carries no key 7).
func (d *Daemon) peerCredToIssue(db *sql.DB, to string, capExp, ts, now uint64) *seal.PeerCred {
	st := d.peerStack()
	if st == nil {
		return nil
	}
	loc, ok := st.Local()
	if !ok {
		return nil
	}
	fresh := locatorCred(loc)
	if fresh == nil {
		return nil
	}
	var last []byte
	_ = db.QueryRow(`SELECT cred FROM issued WHERE peer = ?`, to).Scan(&last)
	if old, err := seal.UnmarshalPeerCred(last); err == nil && len(last) > 0 &&
		old.Exp >= now+peerCredRefreshMS && old.Exp <= capExp && old.Exp <= ts+seal.PeerCredMaxLifetimeMS &&
		credNamesLocator(old, fresh) {
		return old
	}
	fresh.Exp = min(ts+peerCredLifeMS, capExp)
	if fresh.Exp <= now+capValidMarginMS {
		return nil
	}
	b, err := fresh.Marshal()
	if err != nil {
		return nil
	}
	_, _ = db.Exec(`INSERT INTO issued(peer, cred, at) VALUES(?, ?, ?)
	   ON CONFLICT(peer) DO UPDATE SET cred = excluded.cred, at = excluded.at`, to, b, now)
	return fresh
}

// locatorCred is a PeerCred (without exp) for the node's locator: its relay when it is a valid
// relay URL, its direct addresses (already filtered by the address rules of 4.1.5); nil when
// neither remains.
func locatorCred(loc nodesvc.Locator) *seal.PeerCred {
	pc := &seal.PeerCred{V: seal.PeerCredProfileIroh, ID: bytes.Clone(loc.ID[:])}
	if loc.Relay != "" && seal.ValidRelayURL(loc.Relay, false) == nil {
		pc.Relay = loc.Relay
	}
	for _, a := range loc.Direct {
		if len(pc.Direct) >= seal.PeerCredMaxDirect {
			break
		}
		if b, err := seal.EncodeDirect(a); err == nil {
			pc.Direct = append(pc.Direct, b)
		}
	}
	if pc.Relay == "" && len(pc.Direct) == 0 {
		return nil
	}
	return pc
}

func sameDirect(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// noteSentV2 records what the grant of the version sealed with ackKey (to peer) carried. A version
// whose transaction then rolls back leaves a record no confirmation finds; records are kept at most
// 30 days.
func (d *Daemon) noteSentV2(ackKey []byte, peer string, v grantV2, now uint64) {
	if !v.probe && v.cred == nil {
		return
	}
	db := d.peerDB()
	if db == nil {
		return
	}
	h := sha256.Sum256(ackKey)
	_, _ = db.Exec(`INSERT OR REPLACE INTO sent(ack, peer, probe, cred, at) VALUES(?, ?, ?, ?, ?)`,
		h[:], peer, boolInt(v.probe), v.cred, now)
	_, _ = db.Exec(`DELETE FROM sent WHERE at < ?`, int64(now)-int64(peerSentKeepMS))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// noteConfirmedV2 is called when an outbox row to peer is confirmed by the peer's dack with outcome
// o, with the versions it had. Only an accepting dack (seal.OutcomeProcessed) confirms anything: a
// refused envelope was never committed, so the peer learned neither key 8 nor the PeerCred, and
// counting it would latch the gate toward no and make Reachable true for a peer that cannot admit
// this node (security review M-1); its records are dropped. A dack confirms one version, and the
// outbox does not keep which; so the probe counts as confirmed, and a PeerCred as confirmed, only
// when every version carried it (the confirmed PeerCred's exp is the earliest of them).
func (d *Daemon) noteConfirmedV2(peer string, vers []interactions.OutboxVer, o seal.Outcome, now uint64) {
	db := d.peerDB()
	if db == nil || len(vers) == 0 || peer == "" {
		return
	}
	if o != seal.OutcomeProcessed {
		for _, v := range vers {
			h := sha256.Sum256(v.AckKey)
			_, _ = db.Exec(`DELETE FROM sent WHERE ack = ? AND peer = ?`, h[:], peer)
		}
		return
	}
	probeAll, credAll := true, true
	var endpoint []byte
	var exp uint64
	for _, v := range vers {
		h := sha256.Sum256(v.AckKey)
		var p string
		var probe int
		var cred []byte
		err := db.QueryRow(`SELECT peer, probe, cred FROM sent WHERE ack = ?`, h[:]).Scan(&p, &probe, &cred)
		if err != nil || p != peer {
			probeAll, credAll = false, false
			continue
		}
		_, _ = db.Exec(`DELETE FROM sent WHERE ack = ?`, h[:])
		probeAll = probeAll && probe == 1
		pc, err := seal.UnmarshalPeerCred(cred)
		if err != nil || len(cred) == 0 || (endpoint != nil && !bytes.Equal(endpoint, pc.ID)) {
			credAll = false
			continue
		}
		endpoint = pc.ID
		if exp == 0 || pc.Exp < exp {
			exp = pc.Exp
		}
	}
	if probeAll {
		if g := d.gateOf(db, peer, now); g.probing() {
			// The probe was confirmed: grants omit the keys until the verdict.
			_, _ = db.Exec(`INSERT INTO gate(peer, state, since, dacked) VALUES(?, ?, ?, ?)
			   ON CONFLICT(peer) DO UPDATE SET dacked = excluded.dacked WHERE gate.state = ? AND gate.dacked = 0`,
				peer, gateUnknown, now, now, gateUnknown)
		}
	}
	if credAll && endpoint != nil {
		var cur []byte
		var curExp uint64
		_ = db.QueryRow(`SELECT conf_endpoint, conf_exp FROM issued WHERE peer = ?`, peer).Scan(&cur, &curExp)
		if !bytes.Equal(cur, endpoint) || exp > curExp {
			_, _ = db.Exec(`UPDATE issued SET conf_endpoint = ?, conf_exp = ? WHERE peer = ?`, endpoint, exp, peer)
		}
	}
}

// peerConfirmed is Reachable's condition of 4.4.1: this identity issued aid a PeerCred that is
// unexpired, carries endpoint, and travelled in a message aid confirmed by dack.
func (d *Daemon) peerConfirmed(aid string, endpoint nodesvc.EndpointID, now uint64) bool {
	db := d.peerDB()
	if db == nil {
		return false
	}
	var ep []byte
	var exp uint64
	if db.QueryRow(`SELECT conf_endpoint, conf_exp FROM issued WHERE peer = ?`, aid).Scan(&ep, &exp) != nil {
		return false
	}
	return bytes.Equal(ep, endpoint[:]) && exp > now
}

// ---- holding (4.2.4)

// notePeerCredHeld keeps pc from issuer, carried by a message of inner time msgTS under the
// capability capID, when it is newer than the one held: by msgTS, ties broken by exp.
func (d *Daemon) notePeerCredHeld(issuer string, pc *seal.PeerCred, msgTS uint64, capID []byte) bool {
	db := d.peerDB()
	if db == nil || pc == nil {
		return false
	}
	b, err := pc.Marshal()
	if err != nil {
		return false
	}
	var oldCred []byte
	var oldTS uint64
	if db.QueryRow(`SELECT cred, ts FROM held WHERE issuer = ?`, issuer).Scan(&oldCred, &oldTS) == nil {
		old, err := seal.UnmarshalPeerCred(oldCred)
		if err == nil && (msgTS < oldTS || (msgTS == oldTS && pc.Exp <= old.Exp)) {
			if !(msgTS == oldTS && bytes.Equal(b, oldCred)) {
				d.count(cntPeerCredOlder) // (rev 3) N-8: an older PeerCred never comes back
			}
			return false
		}
		d.count(cntPeerCredReplaced)
	}
	_, err = db.Exec(`INSERT INTO held(issuer, cred, ts, cap_id) VALUES(?, ?, ?, ?)
	   ON CONFLICT(issuer) DO UPDATE SET cred = excluded.cred, ts = excluded.ts, cap_id = excluded.cap_id`,
		issuer, b, msgTS, capID)
	return err == nil
}

// peerCredOf is the newest usable PeerCred aid gave this identity (4.2.4), as a locator: the
// capability it came with is aid's peer capability here, valid and of class contact; it is not
// expired; aid is on the allow or trust list and not denied.
func (d *Daemon) peerCredOf(aid string, ps peerSets, now uint64) (nodesvc.Locator, bool) {
	if aid == "" || aid == d.AID() || d.ix == nil || !ps.allowed(aid) {
		return nodesvc.Locator{}, false
	}
	db := d.peerDB()
	if db == nil {
		return nodesvc.Locator{}, false
	}
	var cred, capID []byte
	if db.QueryRow(`SELECT cred, cap_id FROM held WHERE issuer = ?`, aid).Scan(&cred, &capID) != nil {
		return nodesvc.Locator{}, false
	}
	pc, err := seal.UnmarshalPeerCred(cred)
	if err != nil || pc.Exp <= now {
		return nodesvc.Locator{}, false
	}
	h, err := d.ix.HeldCap(aid, interactions.CapScopePeer, "")
	if err != nil || h == nil || !bytes.Equal(h.CapID, capID) || h.Class != seal.CapClassContact ||
		!heldValid(h, accessRow{To: aid, PeerEpoch: d.peerMboxEpoch(aid, "")}, now) {
		return nodesvc.Locator{}, false
	}
	loc := nodesvc.Locator{Profile: uint8(pc.V), Relay: pc.Relay, Pin: bytes.Clone(pc.Pin), Exp: pc.Exp}
	copy(loc.ID[:], pc.ID)
	loc.Direct = pc.Addrs()
	return loc, true
}

// peerAdmitted is the identity's admitted endpoints (4.1.4).
func (d *Daemon) peerAdmitted(now uint64) []nodesvc.EndpointID {
	db := d.peerDB()
	if db == nil || d.identityRefusesInbound() {
		return nil
	}
	rows, err := db.Query(`SELECT issuer FROM held`)
	if err != nil {
		return nil
	}
	var issuers []string
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			issuers = append(issuers, s)
		}
	}
	rows.Close()
	ps := d.readPeers()
	seen := map[nodesvc.EndpointID]bool{}
	var out []nodesvc.EndpointID
	for _, aid := range issuers {
		if loc, ok := d.peerCredOf(aid, ps, now); ok && !seen[loc.ID] {
			seen[loc.ID] = true
			out = append(out, loc.ID)
		}
	}
	return out
}

// ---- the identity in the node's peer admission and dispatch

// peerIdentity is nodesvc.PeerIdentity for this identity.
type peerIdentity struct{ d *Daemon }

var _ nodesvc.PeerIdentity = peerIdentity{}

func (p peerIdentity) AID() string { return p.d.AID() }

func (p peerIdentity) PeerAdmitted() []nodesvc.EndpointID { return p.d.peerAdmitted(p.d.nowMS()) }

// PeerReceive runs the identity's receive pipeline on an envelope that arrived over a peer link;
// the node calls it under this identity's safego owner (D1 review F-6) with the 10 s limit.
func (p peerIdentity) PeerReceive(ctx context.Context, from nodesvc.EndpointID, env []byte) ([]byte, error) {
	dack, err := p.d.Inbound().Receive(context.WithValue(ctx, linkSourceKey{}, from), env)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", nodesvc.ErrTemporary, err)
	}
	return dack, nil
}

// linkSourceKey carries, in the receive pipeline's context, the authenticated remote endpoint of
// the peer link an envelope arrived on.
type linkSourceKey struct{}

// checkLinkSource compares the endpoint an envelope arrived from over the peer link with the
// endpoint of the PeerCred held from its authenticated sender, and counts a mismatch
// (peer-link-sender-mismatch). An admitted endpoint may hand over envelopes of any sender (a
// contact relaying others' mail); the pipeline still applies in full, so the count is defence in
// depth only, for the operator to see (security review L-4).
func (d *Daemon) checkLinkSource(ctx context.Context, sender string, now uint64) {
	from, ok := ctx.Value(linkSourceKey{}).(nodesvc.EndpointID)
	if !ok {
		return
	}
	loc, held := d.peerCredOf(sender, d.readPeers(), now)
	if !held || loc.ID != from {
		d.count(cntPeerLinkSenderMismatch)
	}
}

// attachPeer registers the identity with the node's peer admission and dispatch, and keeps its
// admitted set current.
func (d *Daemon) attachPeer(ctx context.Context) {
	if d.host == nil || d.identityRefusesInbound() || d.peerDB() == nil {
		return
	}
	d.removeStaleSpool()
	d.host.AttachPeer(peerIdentity{d})
	d.goBackground(func() {
		t := time.NewTicker(peerAdmissionEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				d.peerAdmissionChanged()
			}
		}
	})
}

// removeStaleSpool removes the spool files of large peer deliveries a crashed process left under
// this identity's data directory (security review L-5). Nothing can be spooled for the identity
// before it attaches, so every file there is stale.
func (d *Daemon) removeStaleSpool() {
	dir := filepath.Join(d.layout.Root, filepath.FromSlash(nodesvc.PeerSpoolDir))
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), nodesvc.PeerSpoolPrefix) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// peerAdmissionChanged tells the node that the admitted set may have changed.
func (d *Daemon) peerAdmissionChanged() {
	if d.host != nil {
		d.host.PeerAdmissionChanged()
	}
}

// detachPeer removes the identity from the node's peer admission; idempotent.
func (d *Daemon) detachPeer() {
	if d.host != nil {
		d.host.DetachPeer()
	}
}

// ---- the transport host's view (module/p2p)

// PeerStack is module.TransportHost's: the node's peer stack, nil when none runs.
func (h transportPart) PeerStack() nodesvc.PeerStack {
	if h.d.identityRefusesInbound() {
		return nil
	}
	return h.d.peerStack()
}

// PeerCred is module.TransportHost's: the newest usable PeerCred aid gave this identity.
func (h transportPart) PeerCred(aid string) (nodesvc.Locator, bool) {
	return h.d.peerCredOf(aid, h.d.readPeers(), h.d.nowMS())
}

// PeerConfirmed is module.TransportHost's: Reachable's own-PeerCred condition (4.4.1, SR-13).
func (h transportPart) PeerConfirmed(aid string, endpoint nodesvc.EndpointID) bool {
	return h.d.peerConfirmed(aid, endpoint, h.d.nowMS())
}

// NotePeerAddrRefused counts a PeerCred with no address this node may dial (4.2.4).
func (h transportPart) NotePeerAddrRefused() { h.d.count(cntPeerAddrRefused) }

// ---- receiving (4.2.3, 4.2.4)

// rxGrantV2 is what a received grant says for credential v2.
type rxGrantV2 struct {
	v2    bool           // the grant carried key 7 or key 8 (the empty array included)
	peer  *seal.PeerCred // key 7 of a contact peer capability, checked by seal.CheckGrant
	capID []byte         // the capability it came with
}

// Drop reasons of anet.peercred/1.
const (
	dropPeerCredNoGrant = "peercred-no-grant" // anet.peercred/1 without a PeerCred in a contact peer grant
	dropPeerCredBody    = "peercred-body"     // anet.peercred/1 with a body or an interaction id
)

// authorizePeerCredMsg is step 9 for anet.peercred/1: a grant-only message with an empty body and
// no interaction, whose grant is a contact peer capability carrying a PeerCred, from a sender on
// this identity's allow or trust list and not on the deny list. Anyone else is refused before the
// shape is looked at, as an unknown sender (denied, not-allowed; both an empty refusal token):
// a PeerCred from an unlisted AID is never usable (4.2.4), the issuer sends the type only to
// peers in gate state yes that hold its PeerCred, and nothing of such a message is kept
// (security review M-3).
func (d *Daemon) authorizePeerCredMsg(m *rxMsg) *rxResult {
	ps := d.readPeers()
	if ps.denied(m.from) {
		r := d.drop(dropDenied, nil)
		return &r
	}
	if !ps.allowed(m.from) {
		r := d.drop(dropNotAllowed, nil)
		return &r
	}
	if len(m.body) != 0 || m.ix != "" {
		r := d.drop(dropPeerCredBody, nil)
		return &r
	}
	if m.grant == nil || m.grantV2 == nil || m.grantV2.peer == nil {
		r := d.drop(dropPeerCredNoGrant, nil)
		return &r
	}
	return nil
}

// noteGrantRx applies a committed message's grant to the gate and to the held PeerCred.
func (d *Daemon) noteGrantRx(m *rxMsg) {
	if m == nil || m.grant == nil || m.grantV2 == nil {
		return
	}
	now := d.nowMS()
	d.noteGrantV2(m.from, m.grantV2.v2, m.ts, now)
	if m.grantV2.peer != nil && d.notePeerCredHeld(m.from, m.grantV2.peer, m.ts, m.grantV2.capID) {
		d.peerAdmissionChanged()
	}
}

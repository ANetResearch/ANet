package peerlink

// tokens.go: the relay admission token client of connectivity v2 section 4.3.2 (D11, SR-5, SR-6;
// rev 3 N-3, N-4, N-6, N-9; rev 4 F-4).
//
// For every roster hub that runs a relay and holds a mailbox of a hosted identity (the pool's
// TokenHubs), the node
//
//   - keeps a stock of at most 8 unspent tokens (<home>/node/tokens.cbor, peertoken.TokenFile,
//     mode 0600). It requests tokens once per week at a uniformly random time in the first three
//     days of the week (weeks begin Thursday 00:00 UTC, kid = floor(unix ms / 604,800,000)), or at
//     once when it holds no unspent token for that hub; it requests them only under a key that
//     fedroster's Confirmed(hub, kid) confirms (the pool's TokenKey), signed by one hosted identity
//     with a mailbox there, chosen at random each week; it checks the answer's kid and element
//     count and the DLEQ proof against that key (peertoken.Request.Finalize); a request whose
//     answer was lost is sent again with the same blinded elements, which the hub evaluates again
//     without counting (N-6);
//   - keeps its endpoint admitted (<home>/node/admit.cbor): it redeems one token when it holds no
//     admission, at a uniformly random time while between 3 days and 1 day of the admission remain,
//     after a rotation of the peer key, and after a withdrawal; the first redemption after an
//     issuance waits a uniformly random 10 to 60 minutes (N-9; 0 in a build with the tag
//     netbench); a redemption whose answer was lost is sent again with the same token, which the
//     hub answers 200 (N-6);
//   - withdraws the old endpoint after a rotation and its endpoint when peer.enabled becomes false.
//
// Admission and withdrawal each use a fresh anonymous-side TLS connection that carries nothing
// else and is closed after the answer (N-4), so the endpoint ID is never sent on a connection that
// also carries kind-1 sends or status checks. Nothing here is logged with an endpoint ID, an AID
// or a token value.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/ANetResearch/ANetCore/peertoken"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// Token client timings (4.3.2).
const (
	// IssueWindow is the part of each week in which the weekly request is made.
	IssueWindow = 3 * 24 * time.Hour
	// ReadmitEarliest and ReadmitLatest bound the remaining admission time within which the
	// re-admission happens.
	ReadmitEarliest = 3 * 24 * time.Hour
	ReadmitLatest   = 24 * time.Hour
	// admissionLife is the lifetime of an admission (the hub's exp is a full hour after it).
	admissionLife = 7 * 24 * time.Hour
	// tokenTick is how often the client looks at its hubs.
	tokenTick = time.Minute
	// tokenRequestTimeout bounds one HTTP exchange.
	tokenRequestTimeout = 30 * time.Second
	// maxTokenAnswer bounds an answer body.
	maxTokenAnswer = 16 << 10
	// retryMin and retryMax bound the back-off after a failed exchange.
	retryMin = time.Minute
	retryMax = time.Hour
)

// Token routes (4.3.2).
const (
	routeTokens   = "/v4/peer/tokens"
	routeAdmit    = "/v4/peer/admit"
	routeWithdraw = "/v4/peer/withdraw"
)

// TokenConfig configures a TokenClient.
type TokenConfig struct {
	// Dir is the node directory (<home>/node): tokens.cbor and admit.cbor live here.
	Dir string
	// Key is the node peer key: the endpoint the client keeps admitted, and the key of every
	// proof of possession.
	Key ed25519.PrivateKey
	// Hubs is the hub pool's view of the token hubs and confirmed keys (D2).
	Hubs nodesvc.PeerTokenHubs
	// Signed is the HTTP client of the signed side (issuance); nil for a default one.
	Signed *http.Client
	// Anonymous returns a fresh client for one admission or withdrawal; nil for one whose
	// transport keeps no idle connection. It is called once per exchange.
	Anonymous func() *http.Client
	// Now, Rand and Uniform replace the clock, the nonce source and the timing source (tests).
	Now     func() time.Time
	Rand    io.Reader
	Uniform func(d time.Duration) time.Duration // uniformly random in [0, d)
	// RedeemDelay overrides the first-redemption delay (10 to 60 minutes); nil for the default.
	RedeemDelay func() time.Duration
	// Logf writes one node-level line; never an endpoint ID, an AID or a token.
	Logf func(format string, args ...any)
}

// TokenClient is the node's token client.
type TokenClient struct {
	cfg TokenConfig
	ctr *counters

	mu      sync.Mutex
	tokens  *peertoken.TokenFile
	admit   map[string]*admission // by hub AID
	hubs    map[string]*hubTokens // in-memory state by hub AID
	old     []ed25519.PrivateKey  // endpoint keys to withdraw (rotation, peer.enabled false)
	off     bool                  // withdraw and do nothing else
	kick    chan struct{}
	loaded  bool
	started time.Time // when the files were loaded (a hub without a plan entry redeems 10-60 min after)
	planOut []byte    // tokenplan.cbor as last read or written (savePlanLocked writes only a change)
	lastErr string
}

// admission is one hub's admission of an endpoint (admit.cbor).
type admission struct {
	Endpoint []byte // 32
	Exp      uint64 // unix ms, as the hub answered
	TS       uint64 // unix ms of the admission request, rounded down to the hour (hourOf)
	readmit  time.Time
}

// hubTokens is what the client keeps in memory about one hub.
type hubTokens struct {
	issuedKID   uint64 // the week of the last successful (or quota-refused) issuance; 0 none
	plannedKID  uint64 // the week issueAt was drawn for
	issueAt     time.Time
	signerKID   uint64
	signer      string // name of the identity chosen for signerKID
	pending     *pendingIssue
	redeemAfter time.Time // no redemption before (first redemption after an issuance)
	retryAt     time.Time // back-off of failed exchanges
	backoff     time.Duration
	pendingTok  *peertoken.Token // a redemption whose answer was lost
}

// pendingIssue is an issuance request whose answer has not arrived.
type pendingIssue struct {
	req  *peertoken.Request
	body []byte
	kid  uint64
}

// NewTokenClient returns a client; Run starts it.
func NewTokenClient(cfg TokenConfig) *TokenClient {
	return &TokenClient{cfg: cfg, ctr: &counters{}, admit: map[string]*admission{}, hubs: map[string]*hubTokens{},
		kick: make(chan struct{}, 1)}
}

func (c *TokenClient) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

func (c *TokenClient) uniform(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if c.cfg.Uniform != nil {
		return c.cfg.Uniform(d)
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d)))
	if err != nil {
		return d / 2
	}
	return time.Duration(n.Int64())
}

func (c *TokenClient) rnd() io.Reader {
	if c.cfg.Rand != nil {
		return c.cfg.Rand
	}
	return rand.Reader
}

func (c *TokenClient) logf(format string, args ...any) {
	if c.cfg.Logf != nil {
		c.cfg.Logf(format, args...)
	}
}

// redeemDelay is the wait between an issuance and the first redemption that follows it.
func (c *TokenClient) redeemDelay() time.Duration {
	if c.cfg.RedeemDelay != nil {
		return c.cfg.RedeemDelay()
	}
	if redeemDelayMax == 0 {
		return 0
	}
	return redeemDelayMin + c.uniform(redeemDelayMax-redeemDelayMin)
}

// Run looks at the hubs every minute and on Kick until ctx ends. Its goroutine belongs to ctx's
// safego owner (the node layer).
func (c *TokenClient) Run(ctx context.Context) {
	c.load()
	tick := time.NewTicker(tokenTick)
	defer tick.Stop()
	for {
		c.Step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.kick:
		}
	}
}

// Start runs the client on a goroutine of ctx's owner.
func (c *TokenClient) Start(ctx context.Context) {
	safego.Go(ctx, "peerlink.tokens", func() { c.Run(ctx) })
}

// Kick makes the client look at its hubs now (a pool change, a rotation).
func (c *TokenClient) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Rotate records a rotation of the peer key: the old endpoint is withdrawn at every hub that
// admitted it, and the new key is admitted with the next step.
//
// Rotate is PrepareRotate followed at once by finish(true).
func (c *TokenClient) Rotate(newKey ed25519.PrivateKey) { c.PrepareRotate(newKey)(true) }

// PrepareRotate keeps the current key in its own file until no admission names it (tokenplan.go),
// without switching to newKey: the caller calls it before it replaces peer.key, and calls finish
// once the new peer.key is durably written (true) or could not be written (false). A crash before
// finish leaves a kept key equal to the current peer.key, which the next start discards, or the
// old key beside the new peer.key, which the next start withdraws. finish(false) removes the kept
// file and leaves the client on the current key, so the endpoint still in use is not withdrawn.
func (c *TokenClient) PrepareRotate(newKey ed25519.PrivateKey) (finish func(written bool)) {
	c.load() // before the kept file exists: loading it afterwards would discard it as current
	c.mu.Lock()
	old := c.cfg.Key
	kept := old != nil && !old.Equal(newKey)
	if kept {
		kept = c.keepWithdrawKey(old)
	}
	c.mu.Unlock()
	var once sync.Once
	return func(written bool) {
		once.Do(func() {
			c.mu.Lock()
			switch {
			case !written:
				if kept && !c.holdsOld(old) {
					c.dropWithdrawKey(old)
				}
			case c.cfg.Key.Equal(old):
				c.cfg.Key = newKey
				if old != nil && !old.Equal(newKey) {
					if !kept {
						c.keepWithdrawKey(old) // retried: a crash now still withdraws it at the next start
					}
					c.old = append(c.old, old)
				}
			}
			c.mu.Unlock()
			if written {
				c.Kick()
			}
		})
	}
}

// holdsOld reports whether k is already among the keys to withdraw (its kept file then stays).
func (c *TokenClient) holdsOld(k ed25519.PrivateKey) bool {
	for _, o := range c.old {
		if o.Equal(k) {
			return true
		}
	}
	return false
}

// Disable withdraws the endpoint everywhere and stops issuing and redeeming (peer.enabled false).
func (c *TokenClient) Disable() {
	c.mu.Lock()
	if c.cfg.Key != nil {
		c.old = append(c.old, c.cfg.Key)
	}
	c.off = true
	c.mu.Unlock()
	c.Kick()
}

// Counters returns the client's counters (peer-token-issued, -redeemed, -refused).
func (c *TokenClient) Counters() map[string]uint64 {
	return map[string]uint64{
		CtrTokenIssued:   c.ctr.get(CtrTokenIssued),
		CtrTokenRedeemed: c.ctr.get(CtrTokenRedeemed),
		CtrTokenRefused:  c.ctr.get(CtrTokenRefused),
	}
}

// Admitted reports the admission expiry at hub for the current endpoint (0 for none).
func (c *TokenClient) Admitted(hub string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.admit[hub]
	if a == nil || c.cfg.Key == nil || !bytes.Equal(a.Endpoint, c.cfg.Key.Public().(ed25519.PublicKey)) {
		return 0
	}
	return a.Exp
}

// Stock returns the unspent tokens held for hub.
func (c *TokenClient) Stock(hub string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		return 0
	}
	return c.tokens.Count(hub)
}

// Step does what is due now at every hub. Exported for the node's tests and for Run.
func (c *TokenClient) Step(ctx context.Context) {
	c.load()
	// tokenplan.cbor keeps no past time (SR-5): whatever this step did, and whatever time passed
	// since the last one, the file is rewritten at its end when that drops a time.
	defer func() {
		c.mu.Lock()
		c.savePlanLocked()
		c.mu.Unlock()
	}()
	c.withdrawOld(ctx)
	c.mu.Lock()
	off := c.off
	c.mu.Unlock()
	if off || c.cfg.Hubs == nil {
		return
	}
	hubs := c.cfg.Hubs.TokenHubs()
	now := c.now()
	c.mu.Lock()
	if n := c.tokens.Prune(uint64(now.UnixMilli())); n > 0 {
		c.saveTokensLocked()
	}
	c.mu.Unlock()
	for _, h := range hubs {
		if ctx.Err() != nil {
			return
		}
		if h.AID == "" || h.API == "" || h.Relay == "" {
			continue
		}
		c.issueIfDue(ctx, h)
		c.redeemIfDue(ctx, h)
	}
}

// ---- files

// admit.cbor is {1: v = 1, 2: [{1: hub AID, 2: endpoint bstr 32, 3: exp uint ms, 4: ts uint ms},
// ...]} with the entries in hub order (localfile.go).

const maxAdmitFileBytes = 64 << 10

func (c *TokenClient) tokensPath() string { return filepath.Join(c.cfg.Dir, "tokens.cbor") }
func (c *TokenClient) admitPath() string  { return filepath.Join(c.cfg.Dir, "admit.cbor") }

// load reads both files once; a damaged file is replaced by an empty one at the next save.
func (c *TokenClient) load() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded {
		return
	}
	c.loaded = true
	c.tokens = &peertoken.TokenFile{V: peertoken.TokenFileVersion}
	if c.cfg.Dir == "" {
		return
	}
	if b, err := os.ReadFile(c.tokensPath()); err == nil {
		if f, err := peertoken.UnmarshalTokenFile(b); err == nil {
			c.tokens = f
		} else {
			c.logf("node: tokens.cbor is not a valid token file; starting with no tokens")
		}
	}
	if b, err := os.ReadFile(c.admitPath()); err == nil && len(b) <= maxAdmitFileBytes {
		exact := false
		for hub, a := range decodeAdmitFile(b) {
			exact = exact || a.TS != hourOf(a.TS)
			a.TS = hourOf(a.TS)
			c.admit[hub] = a
		}
		if exact {
			c.saveAdmitLocked() // a file an earlier build wrote with the exact request time
		}
	}
	c.loadPlanLocked()
	c.loadWithdrawKeysLocked()
}

func (c *TokenClient) saveTokensLocked() {
	if c.cfg.Dir == "" {
		return
	}
	b, err := c.tokens.Marshal()
	if err == nil {
		err = writeFileAtomic(c.tokensPath(), b)
	}
	if err != nil {
		c.logf("node: tokens.cbor: %v", err)
	}
}

func (c *TokenClient) saveAdmitLocked() {
	if c.cfg.Dir == "" {
		return
	}
	hubs := make([]string, 0, len(c.admit))
	for h := range c.admit {
		hubs = append(hubs, h)
	}
	sort.Strings(hubs)
	entries := []map[uint64]any{}
	for _, h := range hubs {
		a := c.admit[h]
		entries = append(entries, map[uint64]any{1: h, 2: a.Endpoint, 3: a.Exp, 4: a.TS})
	}
	b, err := coredet.Marshal(map[uint64]any{1: uint64(1), 2: entries})
	if err == nil {
		err = writeFileAtomic(c.admitPath(), b)
	}
	if err != nil {
		c.logf("node: admit.cbor: %v", err)
	}
}

// hourOf rounds a unix ms time down to the full hour. admit.cbor keeps the admission request's ts
// only to the hour (review of c1cb86cf): the token client reads nothing from it, since re-admission
// is planned from exp, but the registry requires key 4. To the hour it says no more than exp (a
// full hour, 7 days later) already says, so a backup copy of the file cannot date the redemption
// beside the endpoint key more precisely than the hub's own answer does.
func hourOf(ms uint64) uint64 { return ms - ms%uint64(time.Hour.Milliseconds()) }

// decodeAdmitFile reads admit.cbor; a damaged file or entry gives nothing.
func decodeAdmitFile(b []byte) map[string]*admission {
	out := map[string]*admission{}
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
		e, err := closedMap(raw, []uint64{1, 2, 3, 4}, 1, 2, 3, 4)
		if err != nil {
			continue
		}
		var hub string
		var ep []uint8
		var exp, ts uint64
		if field(e, 1, &hub) != nil || field(e, 2, &ep) != nil || field(e, 3, &exp) != nil || field(e, 4, &ts) != nil ||
			hub == "" || len(ep) != ed25519.PublicKeySize {
			continue
		}
		out[hub] = &admission{Endpoint: ep, Exp: exp, TS: ts}
	}
	return out
}

// state is hub's state. A hub the plan file did not name gets its earliest redemption drawn from
// the start of the client: never earlier than 10 to 60 minutes after it (M-4).
func (c *TokenClient) state(hub string) *hubTokens {
	st := c.hubs[hub]
	if st == nil {
		st = &hubTokens{}
		if !c.started.IsZero() {
			st.redeemAfter = c.started.Add(c.redeemDelay())
		}
		c.hubs[hub] = st
	}
	return st
}

// failed starts or doubles the back-off of a hub.
func (st *hubTokens) failed(now time.Time) {
	if st.backoff == 0 {
		st.backoff = retryMin
	} else {
		st.backoff = min(2*st.backoff, retryMax)
	}
	st.retryAt = now.Add(st.backoff)
}

func (st *hubTokens) ok() { st.backoff, st.retryAt = 0, time.Time{} }

// ---- issuance

// weekStart is the start of week kid.
func weekStart(kid uint64) time.Time { return time.UnixMilli(int64(kid * peertoken.WeekMillis)) }

// issueIfDue requests tokens at hub when they are due: at once without stock, else once per week
// at a random time of its first three days.
func (c *TokenClient) issueIfDue(ctx context.Context, h nodesvc.TokenHub) {
	now := c.now()
	kid := peertoken.KID(uint64(now.UnixMilli()))
	c.mu.Lock()
	st := c.state(h.AID)
	stock := c.tokens.Count(h.AID)
	if now.Before(st.retryAt) || st.issuedKID == kid && stock > 0 {
		c.mu.Unlock()
		return
	}
	if st.plannedKID != kid {
		st.plannedKID = kid
		st.issueAt = weekStart(kid).Add(c.uniform(IssueWindow))
		c.savePlanLocked()
	}
	due := stock == 0 || (st.issuedKID != kid && !now.Before(st.issueAt))
	if !due || stock >= peertoken.MaxTokensPerHub {
		c.mu.Unlock()
		return
	}
	n := min(peertoken.WeeklyQuota, peertoken.MaxTokensPerHub-stock)
	if st.issuedKID == kid {
		c.mu.Unlock()
		return // the week's quota is spent (or refused); the stock lasts until next week
	}
	pending := st.pending
	if pending != nil && pending.kid != kid {
		pending = nil
	}
	signer := c.signerLocked(st, h, kid)
	c.mu.Unlock()
	if signer == nil {
		return
	}
	// (rev 4) A key is used only when fedroster's Confirmed(hub, kid) holds.
	pub, ok := c.cfg.Hubs.TokenKey(h.AID, kid)
	if !ok {
		return
	}
	if pending == nil {
		req, blinded, err := peertoken.NewRequest(h.AID, kid, pub, n, c.rnd())
		if err != nil {
			return
		}
		pending = &pendingIssue{req: req, body: peertoken.IssueBody(kid, blinded), kid: kid}
		c.mu.Lock()
		st.pending = pending
		c.mu.Unlock()
	}
	status, body, err := c.post(ctx, c.signedClient(), h.API+routeTokens, pending.body, func(r *http.Request) error {
		sig, err := signer.Sign(nodesvc.SignRequest{Action: relayauth.ActionPeerToken, HubAID: h.AID, Method: http.MethodPost,
			PathAndQuery: routeTokens, Body: pending.body})
		if err != nil {
			return err
		}
		r.Header.Set(relayauth.HeaderAID, sig.AID)
		r.Header.Set(relayauth.HeaderTS, strconv.FormatUint(sig.TS, 10))
		r.Header.Set(relayauth.HeaderSeq, strconv.FormatUint(sig.Seq, 10))
		r.Header.Set(relayauth.HeaderSig, sig.Sig)
		return nil
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	// The hub may have seen a signed request now, whatever the answer: no redemption follows it
	// sooner than the first-redemption delay (N-9; security review M-4, the redemption one minute
	// after a token_quota answer).
	if next := now.Add(c.redeemDelay()); next.After(st.redeemAfter) {
		st.redeemAfter = next
	}
	defer c.savePlanLocked()
	switch {
	case err != nil:
		st.failed(now) // the same request is sent again (N-6)
		return
	case status == http.StatusOK:
		toks, ferr := decodeIssueAnswer(pending, body)
		st.pending = nil
		if ferr != nil {
			c.ctr.inc(CtrTokenRefused)
			st.failed(now)
			c.logf("node: a token answer did not verify: %v", ferr)
			return
		}
		if err := c.tokens.Add(toks...); err != nil {
			st.failed(now)
			return
		}
		c.saveTokensLocked()
		c.ctr.add(CtrTokenIssued, uint64(len(toks)))
		st.issuedKID = kid
		st.ok()
	default:
		st.pending = nil
		reason := hubReason(body)
		c.ctr.inc(CtrTokenRefused)
		switch reason {
		case "token_quota", "issuance_banned":
			st.issuedKID = kid // nothing more this week
		}
		st.failed(now)
	}
}

// signerLocked chooses the hosted identity that signs for hub in week kid, at random once a week.
func (c *TokenClient) signerLocked(st *hubTokens, h nodesvc.TokenHub, kid uint64) nodesvc.HubIdentity {
	if len(h.Signers) == 0 {
		return nil
	}
	if st.signerKID == kid {
		for _, s := range h.Signers {
			if s.Name() == st.signer {
				return s
			}
		}
	}
	i := int(c.uniform(time.Duration(len(h.Signers))))
	if i < 0 || i >= len(h.Signers) {
		i = 0
	}
	st.signerKID, st.signer = kid, h.Signers[i].Name()
	return h.Signers[i]
}

// decodeIssueAnswer reads {"kid", "evaluated", "proof"} strictly and finalizes the request.
func decodeIssueAnswer(p *pendingIssue, body []byte) ([]peertoken.Token, error) {
	var a struct {
		KID       uint64   `json:"kid"`
		Evaluated []string `json:"evaluated"`
		Proof     string   `json:"proof"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("answer: %w", err)
	}
	ev := make([][]byte, len(a.Evaluated))
	for i, s := range a.Evaluated {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("evaluated %d: %w", i, err)
		}
		ev[i] = b
	}
	proof, err := base64.RawURLEncoding.DecodeString(a.Proof)
	if err != nil {
		return nil, fmt.Errorf("proof: %w", err)
	}
	return p.req.Finalize(a.KID, ev, proof)
}

// ---- redemption

// redeemIfDue redeems a token at hub when the endpoint has no admission there, or the
// re-admission time has come, or the admission names an older endpoint.
func (c *TokenClient) redeemIfDue(ctx context.Context, h nodesvc.TokenHub) {
	now := c.now()
	c.mu.Lock()
	st := c.state(h.AID)
	key := c.cfg.Key
	if key == nil || now.Before(st.retryAt) || now.Before(st.redeemAfter) {
		c.mu.Unlock()
		return
	}
	endpoint := key.Public().(ed25519.PublicKey)
	a := c.admit[h.AID]
	nowMS := uint64(now.UnixMilli())
	due := a == nil || !bytes.Equal(a.Endpoint, endpoint) || a.Exp <= nowMS
	if !due {
		if a.readmit.IsZero() {
			// A uniformly random time while between 3 days and 1 day of the admission remain.
			exp := time.UnixMilli(int64(a.Exp))
			a.readmit = exp.Add(-ReadmitEarliest).Add(c.uniform(ReadmitEarliest - ReadmitLatest))
			c.savePlanLocked()
		}
		due = !now.Before(a.readmit)
	}
	if !due {
		c.mu.Unlock()
		return
	}
	tok := st.pendingTok
	if tok == nil {
		t, ok := c.tokens.Take(h.AID, nowMS)
		if !ok {
			c.mu.Unlock()
			return
		}
		tok = &t
		st.pendingTok = tok
	}
	c.mu.Unlock()

	body, err := admitBody(key, h.AID, uint64(c.now().UnixMilli()), *tok)
	if err != nil {
		return
	}
	status, ans, err := c.post(ctx, c.anonClient(), h.API+routeAdmit, body, nil)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err != nil:
		st.failed(now) // the same token again: a lost answer costs no token (N-6)
		return
	case status == http.StatusOK:
		var r struct {
			Admitted bool   `json:"admitted"`
			Exp      uint64 `json:"exp"`
		}
		if json.Unmarshal(ans, &r) != nil || !r.Admitted || r.Exp <= nowMS {
			st.failed(now)
			return
		}
		// An admission lasts 7 days on a full hour (4.3.2): a later exp from the hub would put off
		// re-admission without bound (security review L-3).
		r.Exp = min(r.Exp, nowMS+uint64((admissionLife+time.Hour).Milliseconds()))
		st.pendingTok = nil
		c.saveTokensLocked()
		c.admit[h.AID] = &admission{Endpoint: bytes.Clone(endpoint), Exp: r.Exp, TS: hourOf(nowMS)}
		c.saveAdmitLocked()
		c.savePlanLocked()
		c.ctr.inc(CtrTokenRedeemed)
		st.ok()
	default:
		reason := hubReason(ans)
		c.ctr.inc(CtrTokenRefused)
		switch reason {
		case "token_spent", "token_invalid", "token_kid":
			st.pendingTok = nil // this token is gone; the next one is tried at the next step
			c.saveTokensLocked()
			st.retryAt = time.Time{}
			return
		case "rate_limited", "ts_stale":
			st.failed(now)
			return
		default: // endpoint_banned, pop_invalid, bad_request and the like
			st.pendingTok = nil
			c.saveTokensLocked()
			st.failed(now)
			if reason == "endpoint_banned" {
				st.retryAt = now.Add(24 * time.Hour)
			}
		}
	}
}

// admitBody is the body of POST /v4/peer/admit for token tok at hub, with the proof of possession
// of key at ts (vector PEERADMIT-1).
func admitBody(key ed25519.PrivateKey, hub string, ts uint64, tok peertoken.Token) ([]byte, error) {
	pop, err := peertoken.SignAdmit(key, hub, ts, tok.Nonce)
	if err != nil {
		return nil, err
	}
	return peertoken.AdmitBody(key.Public().(ed25519.PublicKey), ts, tok, pop), nil
}

// withdrawBody is the body of POST /v4/peer/withdraw for key at hub and ts (PEERWITHDRAW-1).
func withdrawBody(key ed25519.PrivateKey, hub string, ts uint64) ([]byte, error) {
	pop, err := peertoken.SignWithdraw(key, hub, ts)
	if err != nil {
		return nil, err
	}
	return peertoken.WithdrawBody(key.Public().(ed25519.PublicKey), ts, pop), nil
}

// withdrawOld withdraws every old endpoint at the hubs whose admission names it.
func (c *TokenClient) withdrawOld(ctx context.Context) {
	c.mu.Lock()
	olds := append([]ed25519.PrivateKey(nil), c.old...)
	type job struct {
		hub, api string
		key      ed25519.PrivateKey
	}
	var jobs []job
	var apis map[string]string
	if c.cfg.Hubs != nil && len(olds) > 0 {
		c.mu.Unlock()
		apis = map[string]string{}
		for _, h := range c.cfg.Hubs.TokenHubs() {
			apis[h.AID] = h.API
		}
		c.mu.Lock()
	}
	for _, k := range olds {
		ep := k.Public().(ed25519.PublicKey)
		for hub, a := range c.admit {
			if bytes.Equal(a.Endpoint, ep) && a.Exp > uint64(c.now().UnixMilli()) && apis[hub] != "" {
				jobs = append(jobs, job{hub, apis[hub], k})
			}
		}
	}
	c.mu.Unlock()
	for _, j := range jobs {
		body, err := withdrawBody(j.key, j.hub, uint64(c.now().UnixMilli()))
		if err != nil {
			continue
		}
		ep := j.key.Public().(ed25519.PublicKey)
		status, _, err := c.post(ctx, c.anonClient(), j.api+routeWithdraw, body, nil)
		if err != nil || status != http.StatusOK {
			continue // tried again at the next step
		}
		c.mu.Lock()
		if a := c.admit[j.hub]; a != nil && bytes.Equal(a.Endpoint, ep) {
			delete(c.admit, j.hub)
			c.saveAdmitLocked()
		}
		c.mu.Unlock()
	}
	// An old key is kept, with its file, until no admission names it.
	c.mu.Lock()
	keep := c.old[:0]
	for _, k := range c.old {
		ep := k.Public().(ed25519.PublicKey)
		named := false
		for _, a := range c.admit {
			if bytes.Equal(a.Endpoint, ep) && a.Exp > uint64(c.now().UnixMilli()) {
				named = true
				break
			}
		}
		if named {
			keep = append(keep, k)
		} else if c.cfg.Key == nil || !k.Equal(c.cfg.Key) {
			c.dropWithdrawKey(k)
		}
	}
	c.old = keep
	c.mu.Unlock()
}

// ---- HTTP

func (c *TokenClient) signedClient() *http.Client {
	if c.cfg.Signed != nil {
		return c.cfg.Signed
	}
	return &http.Client{Timeout: tokenRequestTimeout}
}

// anonClient is a client used for one exchange: a transport of its own that keeps no idle
// connection, so the TLS connection carries this request only and closes after its answer.
func (c *TokenClient) anonClient() *http.Client {
	if c.cfg.Anonymous != nil {
		return c.cfg.Anonymous()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	tr.MaxIdleConns = 0
	return &http.Client{Timeout: tokenRequestTimeout, Transport: tr}
}

// post sends body as JSON to url with X-ANet-Wire: 4 and returns the status and answer body.
func (c *TokenClient) post(ctx context.Context, hc *http.Client, url string, body []byte, sign func(*http.Request) error) (int, []byte, error) {
	rctx, cancel := context.WithTimeout(ctx, tokenRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ANet-Wire", "4")
	if sign == nil {
		req.Close = true // one exchange per connection (N-4)
	} else if err := sign(req); err != nil {
		return 0, nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenAnswer+1))
	if err != nil {
		return 0, nil, err
	}
	if len(b) > maxTokenAnswer {
		return 0, nil, errors.New("peerlink: token answer too large")
	}
	if tr, ok := hc.Transport.(*http.Transport); ok && sign == nil {
		tr.CloseIdleConnections()
	}
	return resp.StatusCode, b, nil
}

// hubReason is the reason code of a hub refusal body, "" when there is none.
func hubReason(b []byte) string {
	var e struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(b, &e) != nil {
		return ""
	}
	r := strings.TrimSpace(e.Reason)
	if len(r) > 30 {
		return ""
	}
	return r
}

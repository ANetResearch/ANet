package peerlink

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/peertoken"

	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/peerlink/tokentest"
)

const hubAID = aidB // the test hub's AID

// fakeSigner is a hosted identity that signs anything.
type fakeSigner struct {
	nodesvc.HubIdentity
	name   string
	mu     sync.Mutex
	signed []nodesvc.SignRequest
}

func (f *fakeSigner) Name() string { return f.name }
func (f *fakeSigner) Sign(r nodesvc.SignRequest) (nodesvc.Signature, error) {
	f.mu.Lock()
	f.signed = append(f.signed, r)
	f.mu.Unlock()
	return nodesvc.Signature{AID: aidA, TS: 1, Seq: 0, Sig: "sig"}, nil
}

// fakeTokenHubs is the pool's view: one hub, and a confirmation switch.
type fakeTokenHubs struct {
	mu        sync.Mutex
	api       string
	signer    *fakeSigner
	confirmed bool
	pub       func(kid uint64) []byte
}

func (f *fakeTokenHubs) TokenHubs() []nodesvc.TokenHub {
	return []nodesvc.TokenHub{{AID: hubAID, API: f.api, Relay: "https://relay.test/", Signers: []nodesvc.HubIdentity{f.signer}}}
}

func (f *fakeTokenHubs) TokenKey(hub string, kid uint64) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if hub != hubAID || !f.confirmed {
		return nil, false
	}
	return f.pub(kid), true
}

// lossyTransport drops the answer of the next n requests to a route after the hub processed them.
type lossyTransport struct {
	mu    sync.Mutex
	drop  map[string]int
	base  http.RoundTripper
	conns atomic.Int64
}

func (l *lossyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.base.RoundTrip(r)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil && l.drop[r.URL.Path] > 0 {
		l.drop[r.URL.Path]--
		resp.Body.Close()
		return nil, errors.New("answer lost")
	}
	return resp, err
}

type tokenBench struct {
	t      *testing.T
	iss    *tokentest.Issuer
	hubs   *fakeTokenHubs
	c      *TokenClient
	clock  time.Time
	loss   *lossyTransport
	anon   atomic.Int64
	key    ed25519.PrivateKey
	dir    string
	master []byte
}

func newTokenBench(t *testing.T) *tokenBench {
	b := &tokenBench{t: t, clock: time.UnixMilli(1767225600000), dir: t.TempDir()} // Thursday 00:00 UTC, kid 2922
	b.master = make([]byte, 32)
	copy(b.master, bytes.Repeat([]byte{7}, 32))
	b.iss = tokentest.New(hubAID, b.master)
	b.iss.Now = func() time.Time { return b.clock }
	srv := httptest.NewServer(b.iss)
	t.Cleanup(srv.Close)
	b.hubs = &fakeTokenHubs{api: srv.URL, signer: &fakeSigner{name: "default"}, confirmed: true, pub: b.iss.Pub}
	b.key = newKey(t)
	b.loss = &lossyTransport{drop: map[string]int{}, base: http.DefaultTransport}
	b.c = NewTokenClient(TokenConfig{
		Dir: b.dir, Key: b.key, Hubs: b.hubs,
		Signed:    &http.Client{Transport: b.loss},
		Anonymous: func() *http.Client { b.anon.Add(1); return &http.Client{Transport: b.loss} },
		Now:       func() time.Time { return b.clock },
		Uniform:   func(d time.Duration) time.Duration { return d / 2 },
	})
	return b
}

func (b *tokenBench) step()                   { b.c.Step(context.Background()) }
func (b *tokenBench) advance(d time.Duration) { b.clock = b.clock.Add(d) }
func (b *tokenBench) endpoint() []byte        { return b.c.cfg.Key.Public().(ed25519.PublicKey) }

func TestTokenClientIssueAtOnceThenRedeemAfterDelay(t *testing.T) {
	b := newTokenBench(t)
	b.step()
	if got := b.c.Stock(hubAID); got != peertoken.WeeklyQuota {
		t.Fatalf("stock %d after the first step without stock", got)
	}
	if b.iss.HitCount("/v4/peer/admit") != 0 {
		t.Fatal("redeemed at once after an issuance")
	}
	if s := b.hubs.signer.signed; len(s) != 1 || s[0].Action != "peer_token" || s[0].PathAndQuery != "/v4/peer/tokens" || s[0].HubAID != hubAID {
		t.Fatalf("signed %+v", s)
	}
	// The first redemption comes 10 to 60 minutes after the issuance (35 with this clock).
	b.advance(34 * time.Minute)
	b.step()
	if b.iss.Admitted(b.endpoint()) != 0 {
		t.Fatal("redeemed before the delay")
	}
	b.advance(2 * time.Minute)
	b.step()
	exp := b.iss.Admitted(b.endpoint())
	if exp == 0 || b.c.Admitted(hubAID) != exp {
		t.Fatalf("not admitted: hub %d client %d", exp, b.c.Admitted(hubAID))
	}
	if exp%uint64(time.Hour/time.Millisecond) != 0 {
		t.Fatal("test issuer exp not on the hour")
	}
	if b.anon.Load() != 1 || b.c.Stock(hubAID) != peertoken.WeeklyQuota-1 {
		t.Fatalf("anonymous clients %d, stock %d", b.anon.Load(), b.c.Stock(hubAID))
	}
	// Files are private.
	for _, f := range []string{"tokens.cbor", "admit.cbor"} {
		fi, err := os.Stat(filepath.Join(b.dir, f))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", f, fi, err)
		}
	}
	// Re-admission: not before 3 days of the admission remain, at a random time between 3 and 1
	// days remaining (2 days with this clock), and with a new fresh connection.
	b.advance(time.Until(time.UnixMilli(int64(exp))) - time.Until(b.clock) - 3*24*time.Hour - time.Minute)
	b.step()
	if b.anon.Load() != 1 {
		t.Fatal("re-admitted with more than 3 days left")
	}
	b.advance(24*time.Hour + 2*time.Minute)
	b.step()
	if b.anon.Load() != 2 || b.iss.Admitted(b.endpoint()) <= exp {
		t.Fatalf("not re-admitted between 3 and 1 days: %d clients", b.anon.Load())
	}
}

func TestTokenClientNoRequestWhileUnconfirmed(t *testing.T) {
	b := newTokenBench(t)
	b.hubs.confirmed = false
	b.step()
	b.advance(4 * 24 * time.Hour)
	b.step()
	if b.iss.HitCount("/v4/peer/tokens") != 0 || b.c.Stock(hubAID) != 0 {
		t.Fatal("tokens requested under a key fedroster has not confirmed")
	}
	b.hubs.confirmed = true
	b.step()
	if b.c.Stock(hubAID) != peertoken.WeeklyQuota {
		t.Fatal("no request once confirmed")
	}
}

// A proof under another key than the confirmed one is refused by the client (8.1 peertoken row).
func TestTokenClientRefusesProofUnderAnotherKey(t *testing.T) {
	b := newTokenBench(t)
	other := tokentest.New(hubAID, bytes.Repeat([]byte{9}, 32))
	b.hubs.pub = other.Pub
	b.step()
	if b.c.Stock(hubAID) != 0 || b.c.Counters()[CtrTokenRefused] == 0 {
		t.Fatalf("stock %d counters %v", b.c.Stock(hubAID), b.c.Counters())
	}
}

// A lost issuance answer is retried with the same blinded elements, which the hub does not count
// again (N-6); a lost redemption answer is retried with the same token, which the hub answers 200.
func TestTokenClientLostAnswers(t *testing.T) {
	b := newTokenBench(t)
	b.loss.drop["/v4/peer/tokens"] = 1
	b.step()
	if b.c.Stock(hubAID) != 0 {
		t.Fatal("tokens without an answer")
	}
	b.advance(2 * time.Minute)
	b.step()
	if b.c.Stock(hubAID) != peertoken.WeeklyQuota {
		t.Fatalf("stock %d after the retry (the hub counted the request twice?)", b.c.Stock(hubAID))
	}
	b.advance(time.Hour)
	b.loss.drop["/v4/peer/admit"] = 1
	b.step()
	if b.c.Admitted(hubAID) != 0 {
		t.Fatal("admitted without an answer")
	}
	b.advance(2 * time.Minute)
	b.step()
	if b.c.Admitted(hubAID) == 0 || b.c.Stock(hubAID) != peertoken.WeeklyQuota-1 {
		t.Fatalf("admitted %d stock %d: the retry spent another token", b.c.Admitted(hubAID), b.c.Stock(hubAID))
	}
}

// A spent token is dropped and the next one is used.
func TestTokenClientSpentTokenSkipped(t *testing.T) {
	b := newTokenBench(t)
	b.step()
	b.advance(time.Hour)
	b.iss.Refuse["/v4/peer/admit"] = "token_spent"
	b.step()
	delete(b.iss.Refuse, "/v4/peer/admit")
	b.step()
	if b.c.Admitted(hubAID) == 0 || b.c.Stock(hubAID) != peertoken.WeeklyQuota-2 {
		t.Fatalf("admitted %d stock %d", b.c.Admitted(hubAID), b.c.Stock(hubAID))
	}
}

// After a rotation the old endpoint is withdrawn and the new one admitted; Disable withdraws.
func TestTokenClientRotateAndDisable(t *testing.T) {
	b := newTokenBench(t)
	b.step()
	b.advance(time.Hour)
	b.step()
	old := b.endpoint()
	if b.iss.Admitted(old) == 0 {
		t.Fatal("not admitted")
	}
	b.c.Rotate(newKey(t))
	b.step()
	if b.iss.Admitted(old) != 0 {
		t.Fatal("old endpoint not withdrawn")
	}
	if b.iss.Admitted(b.endpoint()) == 0 {
		t.Fatal("new endpoint not admitted after the rotation")
	}
	b.c.Disable()
	b.step()
	if b.iss.Admitted(b.endpoint()) != 0 {
		t.Fatal("endpoint not withdrawn when peer-to-peer is turned off")
	}
	hits := b.iss.HitCount("/v4/peer/tokens") + b.iss.HitCount("/v4/peer/admit")
	b.advance(8 * 24 * time.Hour)
	b.step()
	if b.iss.HitCount("/v4/peer/tokens")+b.iss.HitCount("/v4/peer/admit") != hits {
		t.Fatal("requests after Disable")
	}
}

// A rotation whose peer.key write fails is rolled back: the client stays on the key in use, the
// kept file is removed, and neither this client nor one started afterwards withdraws the endpoint
// (review R-1). Before finish(true) the client is not yet on the new key; after it, the old
// endpoint is withdrawn.
func TestTokenClientRotationSwitchesOnlyAfterTheWrite(t *testing.T) {
	b := newTokenBench(t)
	b.step()
	b.advance(time.Hour)
	b.step()
	inUse := b.c.cfg.Key
	endpoint := b.endpoint()
	if b.iss.Admitted(endpoint) == 0 {
		t.Fatal("not admitted")
	}
	kept := func() int {
		ents, _ := os.ReadDir(b.dir)
		n := 0
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), withdrawPrefix) {
				n++
			}
		}
		return n
	}
	finish := b.c.PrepareRotate(newKey(t))
	if kept() != 1 {
		t.Fatalf("the key in use was not kept durably before peer.key changes: %d files", kept())
	}
	b.step() // a step between prepare and finish still runs on the key in use
	if !b.c.cfg.Key.Equal(inUse) || b.iss.Admitted(endpoint) == 0 {
		t.Fatal("the client switched before peer.key was written")
	}
	finish(false)
	finish(true) // a second call does nothing
	if !b.c.cfg.Key.Equal(inUse) || kept() != 0 {
		t.Fatalf("not rolled back: key switched %v, kept files %d", !b.c.cfg.Key.Equal(inUse), kept())
	}
	b.advance(time.Minute)
	b.step()
	b.restart(half)
	b.advance(time.Minute)
	b.step()
	if b.iss.Admitted(endpoint) == 0 || b.iss.HitCount("/v4/peer/withdraw") != 0 {
		t.Fatal("the endpoint still in use was withdrawn after a failed rotation")
	}
	next := newKey(t)
	finish = b.c.PrepareRotate(next)
	finish(true)
	if !b.c.cfg.Key.Equal(next) {
		t.Fatal("not switched after the write")
	}
	b.step()
	if b.iss.Admitted(endpoint) != 0 || b.iss.Admitted(b.endpoint()) == 0 {
		t.Fatal("after the rotation the old endpoint is not withdrawn or the new one not admitted")
	}
}

// The weekly request falls in the first three days of the week, signed by the identity chosen for
// the week.
func TestTokenClientWeeklyRequest(t *testing.T) {
	b := newTokenBench(t)
	b.step() // week 2922: at once, no stock
	b.advance(time.Hour)
	b.step() // redeems one
	// Next week: the weekly request at the middle of the 3-day window (Uniform d/2 = 36 h).
	next := time.UnixMilli(int64(2923 * peertoken.WeekMillis))
	b.clock = next.Add(35 * time.Hour)
	b.step()
	if b.iss.HitCount("/v4/peer/tokens") != 1 {
		t.Fatal("requested before the drawn time")
	}
	b.clock = next.Add(37 * time.Hour)
	b.step()
	if b.iss.HitCount("/v4/peer/tokens") != 2 {
		t.Fatal("weekly request not made")
	}
	if b.c.Stock(hubAID) > peertoken.MaxTokensPerHub {
		t.Fatal("stock above 8")
	}
}

func labelKey(label string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(label))
	return ed25519.NewKeyFromSeed(seed[:])
}

// The bodies the client sends are the Appendix A vectors PEERADMIT-1 and PEERWITHDRAW-1 for the
// TOKEN-1 token, and the test issuer derives TOKEN-1's keys.
func TestTokenVectors(t *testing.T) {
	key := labelKey("anet-golden/v017/PEERCRED-1/endpoint")
	master := sha256.Sum256([]byte("anet-golden/v017/TOKEN-1/hub-master"))
	iss := tokentest.New(hubAID, master[:])
	if hex.EncodeToString(iss.Pub(2922)) != "30cbc66749f337c167df32c949b714a0423048dc793fe9132e079a4937794a4e" ||
		hex.EncodeToString(iss.Pub(2923)) != "fa6ba2c6e602858802cb004d07220e402f5dcea7dc0d5fcf14a2b77e0b69bf42" {
		t.Fatal("TOKEN-1 public keys")
	}
	nonce := make([]byte, 32)
	for i := range nonce {
		nonce[i] = byte(0x40 + i)
	}
	out, _ := hex.DecodeString("ec2098a7060349c2d00eb7f7b5eb41c1b6ea2bd507fbd1fb5be55f1d815b17db0cddab65716add02eb9c05b19ed4c57aa21acc6d82ec92712a5240f620e7a204")
	k, _ := peertoken.DeriveKey(master[:], 2922)
	if !k.VerifyFinalize(nonce, out) {
		t.Fatal("TOKEN-1 output does not verify")
	}
	body, err := admitBody(key, hubAID, 1767229200000, peertoken.Token{Hub: hubAID, KID: 2922, Nonce: nonce, Out: out})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"endpoint":"RN1OoP6I9wcSLYzVfrjptKNJwIsVr0K3oTNOUC761QQ","ts":1767229200000,"kid":2922,"nonce":"QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8","out":"7CCYpwYDScLQDrf3tetBwbbqK9UH-9H7W-VfHYFbF9sM3atlcWrdAuucBbGe1MV6ohrMbYLsknEqUkD2IOeiBA","pop":"GvQ4XcDK_ISL9RU4qeblV-SK4lEzlF4KPV9OfQ-eIawHrkKX-c6It2d9lxLch5vdysXF1ATuyjD5RMELTrXcAg"}`
	if string(body) != want {
		t.Fatalf("PEERADMIT-1\n got %s\nwant %s", body, want)
	}
	wb, err := withdrawBody(key, hubAID, 1767229260000)
	if err != nil {
		t.Fatal(err)
	}
	wantW := `{"endpoint":"RN1OoP6I9wcSLYzVfrjptKNJwIsVr0K3oTNOUC761QQ","ts":1767229260000,"pop":"IlL638oB4YveRN25zGwLtzJeXtH8p_GOf4p_oq1Pf2okD2pXCRYv3UBeWJ58OkEy6aMeg3qWlp2QrGFx9IqJBQ"}`
	if string(wb) != wantW {
		t.Fatalf("PEERWITHDRAW-1\n got %s\nwant %s", wb, wantW)
	}
}

// admit.cbor keeps the admission request's ts only to the hour (review of c1cb86cf): a redemption
// writes it rounded down, and a file an earlier build wrote with the exact time is rewritten
// rounded when the client loads it.
func TestAdmitFileKeepsTheHourOnly(t *testing.T) {
	b := newTokenBench(t)
	b.clock = b.clock.Add(17*time.Minute + 23*time.Second + 456*time.Millisecond)
	b.step()
	b.advance(time.Hour)
	b.step()
	read := func() map[string]*admission {
		raw, err := os.ReadFile(filepath.Join(b.dir, "admit.cbor"))
		if err != nil {
			t.Fatal(err)
		}
		return decodeAdmitFile(raw)
	}
	a := read()[hubAID]
	now := uint64(b.clock.UnixMilli())
	if a == nil || a.TS%3600000 != 0 || a.TS > now || now-a.TS >= 3600000 {
		t.Fatalf("admission ts %v, now %d: want the hour of the request", a, now)
	}
	// An earlier file with the exact time: rewritten to the hour at load.
	b.c.mu.Lock()
	b.c.admit[hubAID].TS = now - 1234
	b.c.saveAdmitLocked()
	b.c.mu.Unlock()
	if read()[hubAID].TS%3600000 == 0 {
		t.Fatal("the exact time was not written: the next check would prove nothing")
	}
	b.restart(half)
	b.c.load()
	if got := read()[hubAID].TS; got%3600000 != 0 || got != hourOf(now-1234) {
		t.Fatalf("after the load the file holds ts %d", got)
	}
}

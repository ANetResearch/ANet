package peerlink

// tokenplan_test.go: the token client's timing state survives a restart (security review M-4),
// the keys to withdraw survive a restart (L-2), and an admission's exp is clamped (L-3).

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/peertoken"
	"github.com/ANetResearch/ANetCore/wire"
)

// restart replaces the bench's client by a fresh one on the same directory and key, as a node
// restart does; uniform is its random source.
func (b *tokenBench) restart(uniform func(time.Duration) time.Duration) {
	b.c = NewTokenClient(TokenConfig{
		Dir: b.dir, Key: b.c.cfg.Key, Hubs: b.hubs,
		Signed:    &http.Client{Transport: b.loss},
		Anonymous: func() *http.Client { b.anon.Add(1); return &http.Client{Transport: b.loss} },
		Now:       func() time.Time { return b.clock },
		Uniform:   uniform,
	})
}

func half(d time.Duration) time.Duration { return d / 2 }
func zero(time.Duration) time.Duration   { return 0 }

// A restart neither repeats the week's signed request nor redeems before the delay drawn after
// the issuance.
func TestTokenPlanSurvivesRestart(t *testing.T) {
	b := newTokenBench(t)
	b.step() // issuance at once; first redemption 35 minutes later
	if b.iss.HitCount("/v4/peer/tokens") != 1 {
		t.Fatal("no issuance")
	}
	b.advance(5 * time.Minute)
	b.restart(zero) // a fresh draw would put issueAt at the week's start and the delay at 10 min
	b.step()
	if n := b.iss.HitCount("/v4/peer/tokens"); n != 1 {
		t.Fatalf("%d issuance requests after a restart in the same week", n)
	}
	b.advance(10 * time.Minute) // 15 minutes after the issuance
	b.step()
	if b.iss.Admitted(b.endpoint()) != 0 {
		t.Fatal("redeemed before the delay drawn after the issuance")
	}
	b.advance(21 * time.Minute) // 36 minutes
	b.step()
	exp := b.iss.Admitted(b.endpoint())
	if exp == 0 {
		t.Fatal("not redeemed after the delay")
	}
	fi, err := os.Stat(filepath.Join(b.dir, "tokenplan.cbor"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("tokenplan.cbor: %v %v", fi, err)
	}
	// The re-admission time drawn once (half of the window: 2 days left) is kept across a restart
	// whose own draw would be earlier (3 days left).
	b.restart(half)
	b.step() // draws readmit at 2 days left
	b.restart(zero)
	untilExp := time.UnixMilli(int64(exp)).Sub(b.clock)
	b.advance(untilExp - 3*24*time.Hour + time.Hour) // 3 days less an hour left
	b.step()
	if n := b.anon.Load(); n != 1 {
		t.Fatalf("re-admitted by a fresh draw after a restart (%d anonymous exchanges)", n)
	}
	b.advance(24 * time.Hour) // 2 days less an hour left: past the kept time
	b.step()
	if n := b.anon.Load(); n != 2 {
		t.Fatalf("not re-admitted at the kept time (%d anonymous exchanges)", n)
	}
}

// A hub that the plan does not name after a restart redeems no sooner than the delay from the
// start; an answer to a signed request, a refusal included, is followed by no redemption sooner
// than the delay.
func TestTokenPlanStartAndRefusalDelays(t *testing.T) {
	b := newTokenBench(t)
	b.step() // stock, no admission yet
	_ = os.Remove(filepath.Join(b.dir, "tokenplan.cbor"))
	b.restart(half)
	b.step()
	if b.iss.Admitted(b.endpoint()) != 0 {
		t.Fatal("redeemed at start without a plan entry")
	}
	b.advance(36 * time.Minute)
	b.step()
	exp := b.iss.Admitted(b.endpoint())
	if exp == 0 {
		t.Fatal("not redeemed 36 minutes after the start")
	}
	// Next week: the hub refuses the signed request (token_quota); the re-admission that falls due
	// right after must wait the delay, not the one-minute back-off.
	b.iss.Refuse["/v4/peer/tokens"] = "token_quota"
	weekNext := weekStart(peertoken.KID(uint64(b.clock.UnixMilli())) + 1)
	b.advance(weekNext.Sub(b.clock) + 36*time.Hour) // issueAt of the week (half of 3 days)
	b.step()
	if b.iss.HitCount("/v4/peer/tokens") < 2 {
		t.Fatal("no weekly request")
	}
	before := b.anon.Load()
	b.advance(2 * time.Minute)
	b.step()
	if b.anon.Load() != before {
		t.Fatal("a redemption followed a refused signed request within minutes")
	}
}

// L-2: the old key of a rotation is kept in a file until the withdrawal succeeded, also across a
// restart; L-3: an admission exp beyond 7 days and an hour is clamped.
func TestTokenWithdrawKeySurvivesRestartAndExpClamp(t *testing.T) {
	b := newTokenBench(t)
	b.iss.AdmitExp = uint64(b.clock.Add(400 * 24 * time.Hour).UnixMilli())
	b.step()
	b.advance(36 * time.Minute)
	b.step()
	if got := b.c.Admitted(hubAID); got == 0 || got > uint64(b.clock.Add(7*24*time.Hour+time.Hour).UnixMilli()) {
		t.Fatalf("admission exp %d not clamped to 7 days and an hour", got)
	}
	b.iss.AdmitExp = 0
	old := b.c.cfg.Key
	b.loss.mu.Lock()
	b.loss.drop["/v4/peer/withdraw"] = 1 // the first withdrawal's answer is lost
	b.loss.mu.Unlock()
	b.c.Rotate(newKey(t))
	files := func() []string {
		ents, _ := os.ReadDir(b.dir)
		var out []string
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), withdrawPrefix) {
				out = append(out, e.Name())
			}
		}
		return out
	}
	if len(files()) != 1 {
		t.Fatalf("withdraw files %v", files())
	}
	b.step() // the withdrawal is made, its answer lost
	b.restart(half)
	b.c.load()
	if len(b.c.old) != 1 || !bytes.Equal(b.c.old[0].Public().(ed25519.PublicKey), old.Public().(ed25519.PublicKey)) {
		t.Fatalf("the key to withdraw was not kept across the restart: %d keys", len(b.c.old))
	}
	b.advance(2 * time.Minute)
	b.step()
	if b.iss.Admitted(old.Public().(ed25519.PublicKey)) != 0 {
		t.Fatal("the old endpoint is still admitted after a restart")
	}
	if len(files()) != 0 {
		t.Fatalf("withdraw file kept after the withdrawal: %v", files())
	}
	// A kept key equal to the current one (a crash between keeping it and writing peer.key) is
	// discarded, never withdrawn.
	b.c.keepWithdrawKey(b.c.cfg.Key)
	b.restart(half)
	b.c.load()
	if len(b.c.old) != 0 || len(files()) != 0 {
		t.Fatalf("the current key was kept for withdrawal: %d %v", len(b.c.old), files())
	}
}

func TestTokenPlanReadRules(t *testing.T) {
	in := map[string]planEntry{
		aidB: {issuedKID: 3, plannedKID: 3, issueAt: 10, redeemAfter: 20, readmit: 30, readmitExp: 40, hasReadmit: true},
		aidA: {issuedKID: 1, plannedKID: 2, issueAt: 5, redeemAfter: 6},
	}
	b, err := encodePlan(in)
	if err != nil {
		t.Fatal(err)
	}
	got := decodePlan(b)
	if len(got) != 2 || got[aidB] != in[aidB] || got[aidA] != in[aidA] {
		t.Fatalf("round trip %v", got)
	}
	for _, damaged := range [][]byte{{0xff}, b[:len(b)-1], {0xa1, 0x01, 0x02}} {
		if len(decodePlan(damaged)) != 0 {
			t.Fatalf("damaged %x read as non-empty", damaged)
		}
	}
}

// planOnDisk is tokenplan.cbor as the bench's client last wrote it, checked against its registry
// entry (PeerTokenPlanFile, ANetCore v0.17.3).
func (b *tokenBench) planOnDisk() map[string]planEntry {
	b.t.Helper()
	raw, err := os.ReadFile(filepath.Join(b.dir, "tokenplan.cbor"))
	if err != nil {
		b.t.Fatal(err)
	}
	r, err := wire.Load()
	if err != nil {
		b.t.Fatal(err)
	}
	checkRegistered(b.t, r, "PeerTokenPlanFile", raw)
	return decodePlan(raw)
}

// noPastTime fails when the plan on disk holds a time that is not in the future (SR-5).
func (b *tokenBench) noPastTime(when string) planEntry {
	b.t.Helper()
	e, ok := b.planOnDisk()[hubAID]
	if !ok {
		b.t.Fatalf("%s: no plan entry", when)
	}
	now := uint64(b.clock.UnixMilli())
	for name, v := range map[string]uint64{"issue_at": e.issueAt, "redeem_after": e.redeemAfter, "readmit": e.readmit} {
		if v != 0 && v <= now {
			b.t.Fatalf("%s: %s %d is not after now %d", when, name, v, now)
		}
	}
	return e
}

// tokenplan.cbor never holds a past time after a step (SR-5, ANetCore v0.17.3): issue_at is 0 once
// the week's issuance is made, redeem_after once it has passed, and the planned re-admission
// leaves no keys 6 and 7 once it is made.
func TestTokenPlanKeepsNoPastTimes(t *testing.T) {
	b := newTokenBench(t)
	b.step() // no stock: issuance at once
	if e := b.noPastTime("after the issuance"); e.issueAt != 0 || e.redeemAfter == 0 {
		t.Fatalf("after the issuance: %+v, want issue_at 0 and redeem_after in the future", e)
	}
	b.advance(time.Hour) // past redeem_after: the next step redeems
	b.step()
	if b.iss.Admitted(b.endpoint()) == 0 {
		t.Fatal("not redeemed")
	}
	e := b.noPastTime("after the redemption")
	if e.redeemAfter != 0 {
		t.Fatalf("redeem_after %d kept after it passed", e.redeemAfter)
	}
	b.step() // draws the re-admission time
	planned := b.noPastTime("with a re-admission planned")
	if !planned.hasReadmit {
		t.Fatalf("no re-admission planned: %+v", planned)
	}
	// Time passes without a step: the next step rewrites the file even when it does nothing else.
	b.restart(half)
	b.advance(24 * time.Hour)
	b.step()
	b.noPastTime("a day later")
	// Past the planned re-admission: made, and keys 6 and 7 gone.
	b.advance(5 * 24 * time.Hour)
	b.step()
	if exp := b.iss.Admitted(b.endpoint()); exp == planned.readmitExp {
		t.Fatal("not re-admitted")
	}
	if e := b.noPastTime("after the re-admission"); e.hasReadmit && e.readmitExp == planned.readmitExp {
		t.Fatalf("after the re-admission the plan still names it: %+v", e)
	}
	// Next week: issue_at is drawn in the future while stock remains, then 0 once the request is made.
	weekNext := weekStart(peertoken.KID(uint64(b.clock.UnixMilli())) + 1)
	b.advance(weekNext.Sub(b.clock) + time.Minute)
	b.step()
	e = b.noPastTime("at the start of the next week")
	if e.issueAt == 0 || e.issuedKID == e.plannedKID {
		t.Fatalf("next week: %+v, want a future issue_at", e)
	}
	b.advance(time.UnixMilli(int64(e.issueAt)).Sub(b.clock) + time.Second)
	b.step()
	if e := b.noPastTime("after the weekly issuance"); e.issueAt != 0 || e.issuedKID != e.plannedKID {
		t.Fatalf("after the weekly issuance: %+v", e)
	}
	for i := 0; i < 20; i++ { // and at any later step
		b.advance(7 * time.Hour)
		b.step()
		b.noPastTime(fmt.Sprintf("step %d", i))
	}
}

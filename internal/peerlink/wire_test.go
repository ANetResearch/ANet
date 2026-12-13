package peerlink

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/peerwire"
)

// wireBench is a responder with a programmable admission and pipeline, served over mem streams.
type wireBench struct {
	t       *testing.T
	lim     *limits
	ctr     *counters
	r       *responder
	admit   func(from EndpointID, to string) bool
	inbound func(to string, env []byte) ([]byte, error)
	asked   atomic.Int64 // AdmittedPair calls
	got     atomic.Int64 // pipeline calls
	spool   string
	clock   atomic.Int64 // unix nanoseconds of the bench's clock, fixed unless a test moves it
}

func newWireBench(t *testing.T) *wireBench {
	b := &wireBench{t: t, lim: newLimits(), ctr: &counters{}, spool: t.TempDir()}
	b.admit = func(EndpointID, string) bool { return true }
	b.inbound = func(string, []byte) ([]byte, error) { return bytes.Repeat([]byte{0xd0}, 80), nil }
	cfg := &Config{
		AdmittedPair: func(from EndpointID, to string) bool { b.asked.Add(1); return b.admit(from, to) },
		Inbound: func(_ context.Context, _ EndpointID, to string, env []byte) ([]byte, error) {
			b.got.Add(1)
			return b.inbound(to, env)
		},
		SpoolDir: func(string) string { return b.spool },
	}
	// The responder's clock (deadlines, the token bucket) is the bench's: a test does not depend on
	// how long the host takes to run it (security review L-6). Deadlines are set from it, so it
	// follows the wall clock unless a test fixes it.
	b.r = &responder{ctx: context.Background(), cfg: func() *Config { return cfg }, lim: b.lim, ctr: b.ctr, now: b.now}
	return b
}

// now is the bench's clock: the wall clock, or the fixed time a test set with fix.
func (b *wireBench) now() time.Time {
	if ns := b.clock.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Now()
}

// fix stops the bench's clock an hour ahead of the wall clock: the bucket then refills only when
// the test moves it, and the read deadlines set from it do not expire however slow the host is.
func (b *wireBench) fix() { b.clock.Store(time.Now().Add(time.Hour).UnixNano()) }

// deliver runs one delivery from `from` against the bench and returns what the initiator saw.
func (b *wireBench) deliver(from EndpointID, to string, env []byte) ([]byte, bool, error) {
	a, s := newMemStreamPair()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.r.serveStream(s, from)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dack, handed, err := deliverStream(ctx, a, to, env, time.Now())
	<-done
	return dack, handed, err
}

func TestLinkVectors(t *testing.T) {
	// LINK-1: the framed LinkDeliver {1: agent AID, 2: 1234}.
	hdr, err := peerwire.DeliverHeader(aidA, 1234)
	if err != nil {
		t.Fatal(err)
	}
	want := "0043a201783b62616679726569686e6e6f6f656f6d7369357769646177356f63327869697369766d7569707a616c79787862" +
		"376d796271777534756a3769706179021904d2"
	if hex.EncodeToString(hdr) != want {
		t.Fatalf("LINK-1 header\n got %x\nwant %s", hdr, want)
	}
	ack, _ := peerwire.AnswerFrame(&peerwire.LinkAnswer{Code: peerwire.CodeAck, DAck: bytes.Repeat([]byte{0xd0}, 80)})
	if !strings.HasPrefix(hex.EncodeToString(ack), "0056a20100025850d0d0") || len(ack) != 88 {
		t.Fatalf("LINK-1 ack %x", ack)
	}
	nack, _ := (&peerwire.LinkAnswer{Code: peerwire.CodeNack, Reason: reasonLater}).Marshal()
	if hex.EncodeToString(nack) != "a2010103656c61746572" {
		t.Fatalf("LINK-1 nack %x", nack)
	}
	busy, _ := (&peerwire.LinkAnswer{Code: peerwire.CodeBusy, Reason: reasonBusy}).Marshal()
	if hex.EncodeToString(busy) != "a20102036462757379" {
		t.Fatalf("LINK-1 busy %x", busy)
	}
}

func TestResponderAck(t *testing.T) {
	b := newWireBench(t)
	var seen []byte
	b.inbound = func(to string, env []byte) ([]byte, error) {
		seen = bytes.Clone(env)
		return bytes.Repeat([]byte{0xd0}, 80), nil
	}
	env := []byte("sealed envelope bytes")
	dack, handed, err := b.deliver(EndpointID{1}, aidB, env)
	if err != nil || !handed || len(dack) != 80 || !bytes.Equal(seen, env) {
		t.Fatalf("dack %x handed %v err %v seen %q", dack, handed, err, seen)
	}
	// Ack without a dack (a one-shot envelope): no dack, no error.
	b.inbound = func(string, []byte) ([]byte, error) { return nil, nil }
	dack, _, err = b.deliver(EndpointID{1}, aidB, env)
	if err != nil || dack != nil {
		t.Fatalf("ack without dack: %x %v", dack, err)
	}
}

func TestResponderNack(t *testing.T) {
	b := newWireBench(t)
	b.inbound = func(string, []byte) ([]byte, error) { return nil, errors.New("not now") }
	_, handed, err := b.deliver(EndpointID{1}, aidB, []byte("x"))
	if code, ok := AnswerCode(err); !ok || code != peerwire.CodeNack || !handed {
		t.Fatalf("code %d %v handed %v", code, err, handed)
	}
}

// The limits of an admitted pair are not consulted or charged before AdmittedPair is true (rev 3).
func TestResponderBudgetsAfterAdmission(t *testing.T) {
	b := newWireBench(t)
	from := EndpointID{9}
	b.admit = func(EndpointID, string) bool { return false }
	for range PairBurst + 10 {
		_, _, err := b.deliver(from, aidC, []byte("x"))
		if code, _ := AnswerCode(err); code != peerwire.CodeUnknownTo {
			t.Fatalf("not admitted: %v", err)
		}
	}
	if len(b.lim.buckets) != 0 || b.got.Load() != 0 {
		t.Fatalf("a bucket was created for a pair that is not admitted (%d), or the pipeline ran", len(b.lim.buckets))
	}
	// Admitted: the bucket allows PairBurst deliveries at once, then busy. The clock stands still,
	// so the bucket does not refill during the loop.
	b.fix()
	b.admit = func(EndpointID, string) bool { return true }
	busy := 0
	for range PairBurst + 5 {
		_, _, err := b.deliver(from, aidB, []byte("x"))
		if code, ok := AnswerCode(err); ok && code == peerwire.CodeBusy {
			busy++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if busy != 5 {
		t.Fatalf("%d busy answers past the burst, want 5", busy)
	}
}

func TestResponderBadHeaderAndSize(t *testing.T) {
	b := newWireBench(t)
	// A header that is not a LinkDeliver: bad, and AdmittedPair is never asked.
	a, s := newMemStreamPair()
	done := make(chan struct{})
	go func() { defer close(done); b.r.serveStream(s, EndpointID{1}) }()
	frame, _ := peerwire.AppendFrame(nil, []byte{0xa1, 0x09, 0x01}) // {9: 1}
	_, _ = a.Write(frame)
	_ = a.CloseWrite()
	ans, err := peerwire.ReadAnswer(a)
	<-done
	if err != nil || ans.Code != peerwire.CodeBad {
		t.Fatalf("answer %+v %v", ans, err)
	}
	if b.asked.Load() != 0 {
		t.Fatal("admission asked for a malformed header")
	}
	// Fewer body bytes than declared: bad.
	a, s = newMemStreamPair()
	done = make(chan struct{})
	go func() { defer close(done); b.r.serveStream(s, EndpointID{1}) }()
	hdr, _ := peerwire.DeliverHeader(aidB, 10)
	_, _ = a.Write(hdr)
	_, _ = a.Write([]byte("short"))
	_ = a.CloseWrite()
	ans, err = peerwire.ReadAnswer(a)
	<-done
	if err != nil || ans.Code != peerwire.CodeBad || b.got.Load() != 0 {
		t.Fatalf("short body: %+v %v", ans, err)
	}
	// Trailing bytes after the declared size: bad.
	a, s = newMemStreamPair()
	done = make(chan struct{})
	go func() { defer close(done); b.r.serveStream(s, EndpointID{1}) }()
	hdr, _ = peerwire.DeliverHeader(aidB, 2)
	_, _ = a.Write(hdr)
	_, _ = a.Write([]byte("abc"))
	_ = a.CloseWrite()
	ans, err = peerwire.ReadAnswer(a)
	<-done
	if err != nil || ans.Code != peerwire.CodeBad || b.got.Load() != 0 {
		t.Fatalf("trailing: %+v %v", ans, err)
	}
}

func TestResponderSlotsBusyBeforeHeader(t *testing.T) {
	b := newWireBench(t)
	b.lim.maxEPSlots = 0
	_, _, err := b.deliver(EndpointID{1}, aidB, []byte("x"))
	if code, ok := AnswerCode(err); !ok || code != peerwire.CodeBusy {
		t.Fatalf("%v", err)
	}
	if b.asked.Load() != 0 {
		t.Fatal("admission asked although no slot of the endpoint was free")
	}
	// The node's slots, the identity's slots and the byte budgets give busy only after admission.
	b.lim.maxEPSlots = StreamsPerEndpoint
	b.lim.maxNodeSlots = 0
	_, _, err = b.deliver(EndpointID{1}, aidB, []byte("x"))
	if code, ok := AnswerCode(err); !ok || code != peerwire.CodeBusy || b.asked.Load() != 1 {
		t.Fatalf("node slots: %v asked %d", err, b.asked.Load())
	}
	b.lim.maxNodeSlots = StreamsPerNode
	b.lim.maxEPBytes = 3
	_, _, err = b.deliver(EndpointID{1}, aidB, []byte("four"))
	if code, ok := AnswerCode(err); !ok || code != peerwire.CodeBusy || b.asked.Load() != 2 {
		t.Fatalf("budget: %v asked %d", err, b.asked.Load())
	}
	if b.lim.epBytes[EndpointID{1}] != 0 || b.lim.nodeBytes != 0 {
		t.Fatal("a refused delivery left bytes charged")
	}
}

func TestResponderSpoolsLargeBodies(t *testing.T) {
	b := newWireBench(t)
	var during []os.DirEntry
	b.inbound = func(to string, env []byte) ([]byte, error) {
		during, _ = os.ReadDir(filepath.Join(b.spool, "spool", "peer"))
		return nil, nil
	}
	env := bytes.Repeat([]byte{3}, SpoolAbove+1)
	if _, _, err := b.deliver(EndpointID{1}, aidB, env); err != nil {
		t.Fatal(err)
	}
	if b.ctr.get(CtrInboundSpooled) != 1 {
		t.Fatal("not spooled")
	}
	fi, err := os.Stat(filepath.Join(b.spool, "spool", "peer"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("spool directory %v %v", fi, err)
	}
	after, _ := os.ReadDir(filepath.Join(b.spool, "spool", "peer"))
	if len(after) != 0 {
		t.Fatalf("spool file left: %v (during: %d)", after, len(during))
	}
	// Without a spool directory a large body is busy, never held in memory.
	b.spool = ""
	_, _, err = b.deliver(EndpointID{1}, aidB, env)
	if code, ok := AnswerCode(err); !ok || code != peerwire.CodeBusy {
		t.Fatalf("no spool: %v", err)
	}
}

func TestResponderHeaderTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the header timeout")
	}
	b := newWireBench(t)
	a, s := newMemStreamPair()
	done := make(chan struct{})
	start := time.Now()
	go func() { defer close(done); b.r.serveStream(s, EndpointID{1}) }()
	_, _ = a.Write([]byte{0x00}) // half a frame length, then nothing
	ans, err := peerwire.ReadAnswer(a)
	<-done
	if err != nil || ans.Code != peerwire.CodeBad {
		t.Fatalf("%+v %v", ans, err)
	}
	if d := time.Since(start); d < HeaderTimeout-time.Second || d > HeaderTimeout+2*time.Second {
		t.Fatalf("answered after %v", d)
	}
}

func TestInitiatorMalformedAnswer(t *testing.T) {
	a, s := newMemStreamPair()
	go func() {
		_, _ = peerwire.ReadDeliver(s)
		frame, _ := peerwire.AppendFrame(nil, []byte{0xa2, 0x01, 0x00, 0x02, 0x41, 0x00}) // dack of 1 byte
		_, _ = s.Write(frame)
		_ = s.CloseWrite()
	}()
	_, handed, err := deliverStream(context.Background(), a, aidB, []byte("x"), time.Now())
	if !errors.Is(err, ErrBadAnswer) || !handed {
		t.Fatalf("%v handed %v", err, handed)
	}
}

func TestFakeStackDeliver(t *testing.T) {
	net := NewFakeNet()
	a, b := net.NewStack("https://relay-a.test/"), net.NewStack("https://relay-b.test/")
	ka, kb := newKey(t), newKey(t)
	var bid EndpointID
	copy(bid[:], kb[32:])
	var aid EndpointID
	copy(aid[:], ka[32:])
	ctx := context.Background()
	if err := a.Start(ctx, Config{Key: ka, AdmittedConn: func(EndpointID) bool { return true },
		AdmittedPair: func(EndpointID, string) bool { return false }}); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx, Config{Key: kb,
		AdmittedConn: func(id EndpointID) bool { return id == aid },
		AdmittedPair: func(id EndpointID, to string) bool { return id == aid && to == aidB },
		Inbound: func(context.Context, EndpointID, string, []byte) ([]byte, error) {
			return bytes.Repeat([]byte{1}, 80), nil
		}}); err != nil {
		t.Fatal(err)
	}
	lb, ok := b.Local()
	if !ok || lb.ID != bid {
		t.Fatal("locator")
	}
	dack, handed, err := a.Deliver(ctx, lb, aidB, []byte("env"))
	if err != nil || !handed || len(dack) != 80 {
		t.Fatalf("%x %v %v", dack, handed, err)
	}
	if _, _, err := a.Deliver(ctx, lb, aidC, []byte("env")); err == nil {
		t.Fatal("unknown_to expected")
	}
	net.SetDown(bid, true)
	if _, handed, err := a.Deliver(ctx, lb, aidB, []byte("env")); !errors.Is(err, ErrConnect) || handed {
		t.Fatalf("down: %v %v", handed, err)
	}
}

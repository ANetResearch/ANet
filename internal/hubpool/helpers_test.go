package hubpool

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/identity/identitytest"
	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// fakeID is a hosted identity for the pool's tests.
type fakeID struct {
	name    string
	c       *identity.Controller
	home    string
	homeAID string
	auto    bool
	urls    []string
	dir     string
	ctx     context.Context

	mu         sync.Mutex
	clock      relayauth.MonoClock
	cursors    map[string]uint64
	mails      []nodesvc.MailItem
	decide     func(nodesvc.MailItem) nodesvc.MailDecision
	notices    [][]byte
	noticeErrs []string
	drained    map[string][]uint64
	held       map[uint64]bool
	released   []uint64
	signErr    error
	signs      []string // actions signed
	material   nodesvc.StandbyMaterial
	// materialErr, when set, is StandbyMaterial's answer (no notice about the tip yet).
	materialErr error
	// live is LiveRevocations' answer.
	live [][]byte
}

func (f *fakeID) LiveRevocations() ([][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.live...), nil
}

func newFakeID(t *testing.T, name, home, homeAID string) *fakeID {
	t.Helper()
	c, err := identitytest.Agent()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	kel, _ := identity.MarshalKEL(c.KEL())
	return &fakeID{name: name, c: c, home: home, homeAID: homeAID, auto: true, dir: t.TempDir(), ctx: ctx,
		cursors: map[string]uint64{}, drained: map[string][]uint64{}, held: map[uint64]bool{},
		material: nodesvc.StandbyMaterial{KEL: kel, Keys: []byte{0xa0}, Notice: []byte{0xa0}}}
}

func (f *fakeID) Name() string              { return f.name }
func (f *fakeID) AID() string               { return f.c.AID() }
func (f *fakeID) HomeHub() (string, string) { return f.home, f.homeAID }
func (f *fakeID) StandbyHubs() (bool, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auto, append([]string(nil), f.urls...)
}

// setStandbys changes standby_hubs.
func (f *fakeID) setStandbys(auto bool, urls ...string) {
	f.mu.Lock()
	f.auto, f.urls = auto, urls
	f.mu.Unlock()
}
func (f *fakeID) Context() context.Context        { return f.ctx }
func (f *fakeID) QueueDir() string                { return f.dir }
func (f *fakeID) NoteTSStale(string, uint64) bool { return false }

func (f *fakeID) Sign(req nodesvc.SignRequest) (nodesvc.Signature, error) {
	f.mu.Lock()
	err := f.signErr
	f.signs = append(f.signs, req.Action)
	ts := uint64(f.clock.Next(req.HubAID, time.Now().UnixMilli()))
	f.mu.Unlock()
	if err != nil {
		return nodesvc.Signature{}, err
	}
	sig, seq := f.c.Sign(relayauth.PreimageV2(req.Action, f.AID(), req.HubAID, ts, req.Method, req.PathAndQuery, req.Body))
	return nodesvc.Signature{AID: f.AID(), TS: ts, Seq: seq, Sig: relayauth.EncodeSig(sig)}, nil
}

func (f *fakeID) Mail(_ context.Context, item nodesvc.MailItem) (nodesvc.MailDecision, error) {
	f.mu.Lock()
	f.mails = append(f.mails, item)
	d := f.decide
	f.mu.Unlock()
	if d != nil {
		return d(item), nil
	}
	return nodesvc.MailDecision{Verdict: nodesvc.MailAck}, nil
}

func (f *fakeID) Cursor(hub string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cursors[hub]
}

func (f *fakeID) SetCursor(hub string, after uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if after > f.cursors[hub] {
		f.cursors[hub] = after
	}
	return nil
}

func (f *fakeID) Notice(_ string, n []byte, ne string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notices = append(f.notices, n)
	f.noticeErrs = append(f.noticeErrs, ne)
}

func (f *fakeID) Drained(hub string, asOf uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drained[hub] = append(f.drained[hub], asOf)
}

func (f *fakeID) Held(_ string, id uint64, _ []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[id] = true
}

func (f *fakeID) Released(_ string, id uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, id)
	f.released = append(f.released, id)
}

func (f *fakeID) StandbyMaterial() (nodesvc.StandbyMaterial, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.materialErr != nil {
		return nodesvc.StandbyMaterial{}, f.materialErr
	}
	return f.material, nil
}

func (f *fakeID) mailIDs() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []uint64
	for _, m := range f.mails {
		out = append(out, m.ID)
	}
	return out
}

// testHub is a fake hub on an httptest server.
type testHub struct {
	*hubpooltest.Hub
	srv *httptest.Server
	url string
}

func newTestHub(t *testing.T) *testHub {
	t.Helper()
	self, err := identitytest.Hub()
	if err != nil {
		t.Fatal(err)
	}
	h := hubpooltest.NewHub(self)
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	a, _ := authorityOf("ws" + strings.TrimPrefix(srv.URL, "http") + "/v4/push")
	h.Ch.AllowAuthority(a)
	return &testHub{Hub: h, srv: srv, url: srv.URL}
}

// fastTiming shortens the pool's intervals for tests.
func fastTiming() Timing {
	return Timing{
		BackoffSteps: []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond},
		BackoffReset: time.Second, LongPollWait: 300 * time.Millisecond, WSRetry: 2 * time.Second,
		PingIdle: time.Second, Silence: 3 * time.Second, AckDelay: 20 * time.Millisecond,
		RedoEvery: 200 * time.Millisecond, NoticeAge: time.Hour, HealthWindow: 300 * time.Millisecond,
		DrainEvery: 100 * time.Millisecond, Roster: time.Hour, Provisional: 300 * time.Millisecond,
		WatchSpread: 50 * time.Millisecond, Dial: 2 * time.Second,
	}
}

// startPool starts a pool with opts in dir.
func startPool(t *testing.T, opts Options, push bool) *Pool {
	t.Helper()
	if opts.Timing.BackoffSteps == nil {
		opts.Timing = fastTiming()
	}
	if opts.DialContext == nil {
		// Tests reach loopback only: never a compiled seed or any other host.
		opts.DialContext = loopbackOnly
	}
	if opts.Seeds == nil {
		opts.Seeds = []string{"http://127.0.0.1:1"}
	}
	p := New(opts)
	var logMu sync.Mutex
	if err := p.Start(context.Background(), nodesvc.HubPoolConfig{Dir: t.TempDir(), Push: push, UserAgent: "anet/test",
		Logf: func(f string, a ...any) { logMu.Lock(); t.Logf(f, a...); logMu.Unlock() }}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Close(ctx)
	})
	return p
}

// eventually waits for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---- TLS hubs with DNS names (roster tests) ----

// tlsHubs runs fake hubs under DNS names on TLS, reachable through dial.
type tlsHubs struct {
	roots *x509.CertPool
	addrs map[string]string // "name:443" -> 127.0.0.1:port
	hubs  map[string]*hubpooltest.Hub
	srvs  map[string]*httptest.Server
}

func newTLSHubs(t *testing.T, names ...string) *tlsHubs {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
	th := &tlsHubs{roots: x509.NewCertPool(), addrs: map[string]string{}, hubs: map[string]*hubpooltest.Hub{},
		srvs: map[string]*httptest.Server{}}
	th.roots.AddCert(caCert)
	for _, n := range names {
		self, err := identitytest.Hub()
		if err != nil {
			t.Fatal(err)
		}
		h := hubpooltest.NewHub(self)
		h.Ch.AllowAuthority(n)
		srv := httptest.NewUnstartedServer(h.Handler())
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		th.addrs[n+":443"] = srv.Listener.Addr().String()
		th.hubs[n], th.srvs[n] = h, srv
	}
	return th
}

func (th *tlsHubs) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	a, ok := th.addrs[addr]
	if !ok {
		return nil, errors.New("test dialer: unknown host " + addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, a)
}

// handler wraps an http.Handler with a function (fault injection).
type handlerFunc = http.HandlerFunc

type (
	hubChannels = hubpooltest.Channels
	hubpoolHub  = hubpooltest.Hub
)

// loopbackOnly dials loopback addresses only.
func loopbackOnly(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("test dialer: only loopback addresses are dialled, not " + addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

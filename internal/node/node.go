package node

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ANetResearch/ANet/internal/a2ashape"
	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/localpeer"
	"github.com/ANetResearch/ANet/internal/loopguard"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
	"github.com/ANetResearch/ANet/internal/version"
)

// ErrRunning is returned by Run when another node holds node.lock: one node per home (3.5.2).
var ErrRunning = errors.New("anet: a node is already running for this home")

// Exit statuses of the node process. A service manager restarts the node after any status but
// 0 and ExitConfig (systemd RestartPreventExitStatus, launchd KeepAlive SuccessfulExit=false and
// the scheduled task's restart rule, supervisor.go).
const (
	ExitOK = 0
	// ExitFailed: the node ended because its identities failed (a panic stopped the last one).
	ExitFailed = 3
	// ExitPanic: a goroutine of the node layer itself panicked (second review N-12 item 3).
	ExitPanic = 70
	// ExitConfig: node.json or every requested identity refused to start for a reason a restart
	// cannot change (EX_CONFIG).
	ExitConfig = 78
)

// Identity states (POST /node/status, 3.5.4).
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StateStopping = "stopping"
	StateStopped  = "stopped"
	StateFailed   = "failed"
)

// Options configure Run.
type Options struct {
	Layout Layout
	// Requested are identities to start besides the enabled ones (anet up <name>, anet daemon).
	Requested []string
	// All starts every enabled identity (node.json identities) at start; without it only the
	// requested identities start (anet daemon in the foreground, 3.5.5).
	All bool
	// Hubs and Peer are the node services; nil Hubs is nodesvc.UnavailableHubPool, nil Peer is no
	// peer endpoint (peer.enabled is then reported as unavailable).
	Hubs nodesvc.HubPool
	Peer nodesvc.PeerStack
	// Supervisor is the service manager that started this process ("systemd", "launchd",
	// "schtasks"), "" when none did (anet up's fallback, anet daemon in a terminal).
	Supervisor string
	// Ready, when set, is called once the control API is serving and the start-up identities have
	// been started (or failed).
	Ready func(n *Node)
	// exit ends the process after a panic of the node layer; tests replace it.
	exit func(code int)
	// identityCloseTimeout bounds the close of a stopping identity; tests shorten it.
	identityCloseTimeout time.Duration
}

// testHookRunning is set by builds with the anet_testhooks tag (testhooks.go) only.
var testHookRunning func(n *Node)

// Node is one running node process.
type Node struct {
	l          Layout
	cfg        Config
	opts       Options
	lock       *daemon.DataLock
	started    time.Time
	hubs       nodesvc.HubPool
	peer       nodesvc.PeerStack
	peerKey    ed25519.PrivateKey
	peerState  atomic.Value    // string: off, unavailable, failed, running (read by the services' goroutines)
	ctx        context.Context // the node layer's goroutines belong to nodeOwner
	cancel     context.CancelFunc
	logger     *log.Logger
	logFile    *os.File
	ctlAddr    string
	ln         net.Listener
	srv        *http.Server
	adm        *admission
	migrated   []string // identities a 0.3.x daemon was running at start (3.5.6 step 1)
	closeAfter time.Duration

	ops sync.Mutex // one start or stop of an identity at a time

	mu       sync.Mutex
	ids      map[string]*hosted
	quit     chan struct{} // closed when the node should end
	quitOnce sync.Once
	exitCode int
}

// hosted is one identity the node runs or ran.
type hosted struct {
	name    string
	layout  daemon.Layout
	mu      sync.Mutex
	state   string
	reason  string // why it failed, one line
	d       *daemon.Daemon
	aid     string
	ctx     context.Context // the identity's run context (its owner is identityOwner)
	cancel  context.CancelFunc
	ended   chan struct{} // closed when the run goroutine has finished (store closed)
	panics  []safego.Record
	since   time.Time
	stopped bool   // stopped on request (not by a failure)
	refused string // the StartError code of the last refused start ("config", "busy", ...)
	ran     bool   // the current run reached the running state
}

// Run is the node process: it takes node.lock, migrates the home (3.5.6), binds the control API,
// starts the services and the identities, and returns when the node ends, with the exit status
// for the process. ctx ending (SIGINT, SIGTERM) stops every identity and the node.
func Run(ctx context.Context, opts Options) (code int, err error) {
	n, err := open(opts)
	if err != nil {
		var cr *ConfigRefusal
		if errors.As(err, &cr) {
			return ExitConfig, err
		}
		return 1, err
	}
	defer n.release()
	return n.run(ctx)
}

// open prepares the node: lock, log, files, configuration.
func open(opts Options) (*Node, error) {
	l := opts.Layout
	if err := ensureDir(l); err != nil {
		return nil, fmt.Errorf("anet: node directory %s: %w", l.Dir(), err)
	}
	// A client's probe holds a shared lock for a moment (daemon.LockFileHeld); retry past it.
	lock, err := daemon.AcquireLockFileWithin(l.LockPath(), time.Second)
	if errors.Is(err, daemon.ErrDataLockHeld) {
		return nil, ErrRunning
	}
	if err != nil {
		return nil, fmt.Errorf("anet: node lock: %w", err)
	}
	n := &Node{l: l, opts: opts, lock: lock, started: time.Now(), ids: map[string]*hosted{}, quit: make(chan struct{})}
	if n.opts.exit == nil {
		n.opts.exit = os.Exit
	}
	n.closeAfter = opts.identityCloseTimeout
	if n.closeAfter == 0 {
		n.closeAfter = 30 * time.Second
	}
	lf, err := os.OpenFile(l.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		lock.Release()
		return nil, fmt.Errorf("anet: node log: %w", err)
	}
	n.logFile = lf
	n.logger = log.New(lf, "", log.LstdFlags)
	n.ctx, n.cancel = context.WithCancel(safego.WithOwner(context.Background(), nodeOwner{n}))
	// 3.5.6 step 3: the node directory with node.json defaults, the control token and a fresh
	// peer key. Each is created only when missing, so a crash at any point is resumed.
	if err := writeConfigDefault(l); err != nil {
		n.release()
		return nil, err
	}
	if err := ensureToken(l); err != nil {
		n.release()
		return nil, err
	}
	cfg, _, err := LoadConfig(l)
	if err != nil {
		n.release()
		return nil, err
	}
	n.cfg = cfg
	if k, err := ensurePeerKey(l); err != nil {
		// A damaged peer key costs the peer endpoint, not the node (the hub carries everything).
		n.logf("node: peer key: %v; the peer endpoint stays off", err)
	} else {
		n.peerKey = k
	}
	n.hubs = opts.Hubs
	if n.hubs == nil {
		n.hubs = nodesvc.UnavailableHubPool{}
	}
	n.peer = opts.Peer
	n.adm = newAdmission()
	return n, nil
}

func (n *Node) release() {
	if n.cancel != nil {
		n.cancel()
	}
	if n.logFile != nil {
		_ = n.logFile.Close()
		n.logFile = nil
	}
	n.lock.Release()
}

// logf writes one line to node.log. Never an AID, rid, handle, dack or endpoint ID.
func (n *Node) logf(format string, args ...any) {
	if n.logger != nil {
		n.logger.Printf(format, args...)
	}
}

func (n *Node) run(ctx context.Context) (int, error) {
	n.logf("node: anet %s starting (pid %d, %s)", version.V, os.Getpid(), n.kind())
	// 3.5.6 steps 1 and 2, at every start: a 0.3.x daemon still holding an identity of this
	// home is asked to stop, and every identity's config.json loses the removed p2p keys.
	n.migrated = migrateIdentities(n.l, n.logf)
	if err := n.listen(); err != nil {
		return 1, err
	}
	port := uint16(0)
	if n.cfg.Peer.Port == 0 {
		port = randomPeerPort()
		n.cfg.Peer.Port = port
	}
	if err := writeBack(n.l, n.ctlAddr, port); err != nil {
		_ = n.ln.Close()
		return 1, fmt.Errorf("anet: node.json: %w", err)
	}
	n.serve()
	if err := n.hubs.Start(n.ctx, nodesvc.HubPoolConfig{
		Dir: n.l.Dir(), Prefer: n.cfg.Hubs.Prefer, Exclude: n.cfg.Hubs.Exclude, Push: n.cfg.Push.Enabled,
		UserAgent: "anet/" + version.V, Logf: n.logf,
		Events: func(e nodesvc.HubEvent) {
			if e.Kind == nodesvc.RelaysChanged && n.peer != nil && n.peerStateNow() == "running" {
				n.peer.SetRelays(n.hubs.Relays(), homeRelay(n.hubs.Relays()))
			}
		},
	}); err != nil {
		n.logf("node: hub pool: %v", err)
	}
	n.startPeer()
	if testHookRunning != nil {
		testHookRunning(n)
	}
	for _, name := range n.startSet() {
		if _, err := n.StartIdentity(name); err != nil {
			n.logf("node: %s did not start: %v", name, oneLine(err))
		}
	}
	if n.opts.Ready != nil {
		n.opts.Ready(n)
	}
	if !n.anyRunning() {
		code := ExitFailed
		if n.allRefusedForConfig() {
			code = ExitConfig
		}
		n.logf("node: no identity is running; the node ends")
		n.shutdown(code)
	}
	select {
	case <-ctx.Done():
		n.logf("node: stop requested by a signal")
		n.shutdown(ExitOK)
	case <-n.quit:
	}
	return n.finish(), nil
}

func (n *Node) kind() string {
	s := "home " + n.l.Root
	if n.l.Standalone {
		s = "standalone data directory " + n.l.Root
	}
	if n.opts.Supervisor != "" {
		s += ", supervised by " + n.opts.Supervisor
	}
	return s
}

// startSet is who starts with the node: the enabled identities with --all (initialized ones of
// node.json identities), the requested ones, and those a 0.3.x daemon was running (3.5.6 step 1).
func (n *Node) startSet() []string {
	want := map[string]bool{}
	if n.opts.All {
		for _, c := range n.l.Candidates() {
			if n.cfg.Identities.Includes(c.Name) && (daemon.Layout{Root: c.Dir}).Initialized() {
				want[c.Name] = true
			}
		}
	}
	for _, r := range n.opts.Requested {
		want[r] = true
	}
	for _, m := range n.migrated {
		want[m] = true
	}
	return sortedNames(want)
}

// listen binds the control API: the configured address, else the next free port below it
// (3.5.3). The address must be loopback.
func (n *Node) listen() error {
	addr := n.cfg.ControlAddr
	if err := loopguard.CheckLoopbackAddr(addr); err != nil {
		return fmt.Errorf("anet: node.json control_addr: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil && loopguard.IsAddrInUse(err) {
		host, ps, _ := net.SplitHostPort(addr)
		p, _ := strconv.Atoi(ps)
		for q := p - 1; q >= controlPortFloor && q > 0; q-- {
			if l2, e2 := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(q))); e2 == nil {
				n.logf("node: control port %s was taken; bound %s", addr, l2.Addr())
				ln, err = l2, nil
				break
			}
		}
	}
	if err != nil {
		return fmt.Errorf("anet: node control API: %w", err)
	}
	n.ln = ln
	n.ctlAddr = ln.Addr().String()
	return nil
}

// ControlAddr is the address the control API is bound to.
func (n *Node) ControlAddr() string { return n.ctlAddr }

// shutdown makes the node end with code (the first code given wins).
func (n *Node) shutdown(code int) {
	n.quitOnce.Do(func() {
		n.mu.Lock()
		n.exitCode = code
		n.mu.Unlock()
		close(n.quit)
	})
}

// finish stops every identity, then the services and the control API, and returns the code.
func (n *Node) finish() int {
	n.mu.Lock()
	names := sortedNames(n.ids)
	n.mu.Unlock()
	for _, name := range names {
		_ = n.stopIdentity(name, false)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if err := n.hubs.Close(cctx); err != nil {
		n.logf("node: hub pool close: %v", err)
	}
	if n.peer != nil && n.peerStateNow() == "running" {
		_ = n.peer.Close()
	}
	sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer scancel()
	if n.srv != nil {
		_ = n.srv.Shutdown(sctx)
	}
	n.mu.Lock()
	code := n.exitCode
	n.mu.Unlock()
	n.logf("node: ended (status %d)", code)
	return code
}

// anyRunning reports an identity running or starting.
func (n *Node) anyRunning() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, h := range n.ids {
		h.mu.Lock()
		s := h.state
		h.mu.Unlock()
		if s == StateRunning || s == StateStarting {
			return true
		}
	}
	return false
}

// allRefusedForConfig reports that every identity that was tried was refused by a configuration
// check (a restart would be refused the same way).
func (n *Node) allRefusedForConfig() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.ids) == 0 {
		return true
	}
	for _, h := range n.ids {
		h.mu.Lock()
		cfg := h.state == StateFailed && (h.refused == "config" || h.refused == "absent")
		h.mu.Unlock()
		if !cfg {
			return false
		}
	}
	return true
}

// StartError is a refused start: the sentences say why, one problem each.
type StartError struct {
	Name      string
	Code      string // "config", "busy", "name", "failed"
	Sentences []string
}

func (e *StartError) Error() string {
	s := e.Name + ": "
	for i, x := range e.Sentences {
		if i > 0 {
			s += " "
		}
		s += x
	}
	return s
}

// StartIdentity starts the hosted identity name, idempotently, and returns once its control API
// is up (or it failed).
func (n *Node) StartIdentity(name string) (IdentityStatus, error) {
	n.ops.Lock()
	defer n.ops.Unlock()
	if err := n.checkName(name); err != nil {
		return IdentityStatus{Name: name, State: StateFailed}, err
	}
	n.mu.Lock()
	h := n.ids[name]
	if h == nil {
		h = &hosted{name: name, layout: daemon.Layout{Root: n.l.IdentityDir(name)}}
		n.ids[name] = h
	}
	n.mu.Unlock()
	h.mu.Lock()
	if h.state == StateRunning || h.state == StateStarting {
		h.mu.Unlock()
		return n.identityStatus(h), nil
	}
	if h.d != nil {
		// A failed identity whose close did not finish still holds its data lock.
		h.mu.Unlock()
		return n.identityStatus(h), &StartError{Name: name, Code: "busy", Sentences: []string{
			"The identity failed earlier and did not finish closing; restart the node (anet stop --all, then anet up)."}}
	}
	h.state, h.reason, h.since, h.stopped, h.refused, h.ran = StateStarting, "", time.Now(), false, "", false
	h.mu.Unlock()

	err := n.startLocked(h)
	if err != nil {
		code := "failed"
		var se *StartError
		if errors.As(err, &se) {
			code = se.Code
		}
		h.mu.Lock()
		h.state, h.reason, h.refused = StateFailed, oneLine(err), code
		h.mu.Unlock()
		n.logf("node: %s refused to start: %s", name, oneLine(err))
		n.identityLog(h, "anet: this identity did not start in the node: %s", oneLine(err))
		return n.identityStatus(h), err
	}
	return n.identityStatus(h), nil
}

func (n *Node) checkName(name string) error {
	if !validIdentityName(name) {
		return &StartError{Name: printable(name), Code: "name", Sentences: []string{"That is not an identity name: use letters, digits and ._- (at most 64)."}}
	}
	if n.l.Standalone && name != DefaultIdent {
		return &StartError{Name: name, Code: "name", Sentences: []string{
			"A node for a data directory outside the anet home hosts only that directory's identity (\"default\")."}}
	}
	return nil
}

// startLocked runs the daemon of h. Called under n.ops.
func (n *Node) startLocked(h *hosted) error {
	dl := h.layout
	// The node starts identities; it never creates one (anet id new, anet up and anet daemon do,
	// before they ask the node): the control API cannot make key material.
	if !dl.Initialized() {
		return &StartError{Name: h.name, Code: "absent", Sentences: []string{
			fmt.Sprintf("There is no identity %q in this anet home; create it with anet id new %s.", h.name, h.name)}}
	}
	if err := daemon.CheckDataDirForStart(dl); err != nil {
		return refusalError(h.name, "config", err)
	}
	if err := daemon.CheckConfigForStart(dl); err != nil {
		return refusalError(h.name, "config", err)
	}
	if daemon.DataLockHeld(dl) {
		return &StartError{Name: h.name, Code: "busy", Sentences: []string{
			"Another process holds this identity's data directory (an anet daemon of another version, or a node started for it elsewhere); stop it first."}}
	}
	if _, _, err := daemon.EnsureLayoutInit(dl); err != nil {
		return refusalError(h.name, "failed", fmt.Errorf("init: %w", err))
	}
	owner := &identityOwner{n: n, h: h}
	idctx := safego.WithOwner(context.Background(), owner)
	var d *daemon.Daemon
	var err error
	// A panic while the daemon starts is the identity's, not the node's.
	if !safego.Run(idctx, "identity.start", func() {
		d, err = daemon.NewWithOptions(dl, daemon.Options{Owner: owner, Host: &identityHost{n: n, h: h}})
	}) {
		return &StartError{Name: h.name, Code: "failed", Sentences: []string{"The identity panicked while it started; see node.log."}}
	}
	if err != nil {
		if errors.Is(err, daemon.ErrDataLockHeld) {
			return &StartError{Name: h.name, Code: "busy", Sentences: []string{"Another process holds this identity's data directory; stop it first."}}
		}
		return refusalError(h.name, "config", err)
	}
	runCtx, cancel := context.WithCancel(idctx)
	ended := make(chan struct{})
	h.mu.Lock()
	h.d, h.aid, h.ctx, h.cancel, h.ended = d, d.AID(), runCtx, cancel, ended
	h.mu.Unlock()
	n.identityLog(h, "anet: %s runs in the anet node of %s (pid %d); the process log is %s",
		h.name, n.l.Root, os.Getpid(), processLogPath(n.l))
	safego.Go(idctx, "node.identity", func() { n.runIdentity(h, d, runCtx, ended) })
	// Ready when the identity's control API accepts connections, or failed when the run ended.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ended:
			h.mu.Lock()
			why := h.reason
			h.mu.Unlock()
			if why == "" {
				why = "the identity's control API ended at once"
			}
			return &StartError{Name: h.name, Code: "failed", Sentences: []string{why}}
		default:
		}
		if identityAnswers(dl) {
			h.mu.Lock()
			if h.state == StateStarting {
				h.state, h.since, h.ran = StateRunning, time.Now(), true
			}
			h.mu.Unlock()
			n.logf("node: %s running", h.name)
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return &StartError{Name: h.name, Code: "failed", Sentences: []string{"The identity's control API did not answer within 30 seconds; see anet logs."}}
}

// runIdentity is the identity's run goroutine: its control API until it stops, then its close.
func (n *Node) runIdentity(h *hosted, d *daemon.Daemon, ctx context.Context, ended chan struct{}) {
	var serr error
	ok := safego.Run(ctx, "identity.control", func() { serr = d.ServeControl(ctx) })
	n.adm.detach(h.name)
	n.hubs.Detach(h.name)
	closed := make(chan error, 1)
	safego.Go(ctx, "identity.close", func() { closed <- d.Close() })
	var closeErr error
	timedOut := false
	select {
	case closeErr = <-closed:
	case <-time.After(n.closeAfter):
		timedOut = true
	}
	h.mu.Lock()
	switch {
	case !ok || len(h.panics) > 0:
		h.state = StateFailed
		if h.reason == "" {
			h.reason = "a goroutine of this identity panicked"
		}
	case serr != nil && !h.stopped:
		h.state, h.reason = StateFailed, oneLine(serr)
	default:
		h.state = StateStopped
	}
	if timedOut {
		h.state = StateFailed
		h.reason += "; its close did not finish within " + n.closeAfter.String()
	} else {
		h.d = nil // the data lock is released: the identity may start again
	}
	if closeErr != nil {
		n.logf("node: %s close: %v", h.name, oneLine(closeErr))
	}
	state, reason, byRequest := h.state, h.reason, h.stopped
	wasRunning := h.ran
	h.mu.Unlock()
	close(ended)
	if state == StateFailed {
		n.logf("node: %s failed: %s", h.name, reason)
		n.identityLog(h, "anet: this identity was stopped by the node: %s", reason)
	} else {
		n.logf("node: %s stopped", h.name)
	}
	// The node ends when no identity runs (3.5.4): with a failure status when a failure ended
	// the last one, so that the service manager starts it again. An identity that failed while
	// it started is the start's business (run, or the caller of the control API).
	if wasRunning && !n.anyRunning() {
		code := ExitOK
		if !byRequest {
			code = ExitFailed
		}
		n.shutdown(code)
	}
}

// StopIdentity stops the hosted identity name and returns when it has closed (its data lock is
// free again). Stopping one that does not run is not an error.
func (n *Node) StopIdentity(name string) (IdentityStatus, error) {
	if err := n.checkName(name); err != nil {
		return IdentityStatus{Name: name}, err
	}
	err := n.stopIdentity(name, true)
	n.mu.Lock()
	h := n.ids[name]
	n.mu.Unlock()
	if h == nil {
		return IdentityStatus{Name: name, State: StateStopped}, err
	}
	return n.identityStatus(h), err
}

func (n *Node) stopIdentity(name string, _ bool) error {
	n.ops.Lock()
	defer n.ops.Unlock()
	n.mu.Lock()
	h := n.ids[name]
	n.mu.Unlock()
	if h == nil {
		return nil
	}
	h.mu.Lock()
	d, cancel, ended := h.d, h.cancel, h.ended
	if h.state == StateRunning || h.state == StateStarting {
		h.state = StateStopping
		h.stopped = true // on request, or because the node stops
	}
	h.mu.Unlock()
	if d == nil || ended == nil {
		return nil
	}
	// Out of the peer admission set and the hub pool first: nothing more is delivered to it.
	n.adm.detach(name)
	n.hubs.Detach(name)
	d.RequestStop()
	cancel()
	select {
	case <-ended:
		return nil
	case <-time.After(n.closeAfter + 5*time.Second):
		return fmt.Errorf("%s did not finish stopping", name)
	}
}

// identityLog writes a line to the identity's own daemon.log (named identities: the process log
// is the node root's daemon.log, see processLogPath).
func (n *Node) identityLog(h *hosted, format string, args ...any) {
	p := daemon.Layout{Root: h.layout.Root}.LogPath()
	if p == processLogPath(n.l) {
		log.Printf(format, args...)
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	log.New(f, "", log.LstdFlags).Printf(format, args...)
}

// processLogPath is the log the process's standard logger writes to: the daemon.log of the node
// root (the default identity's, or the standalone data directory's), where it was before 0.4.0.
func processLogPath(l Layout) string { return daemon.Layout{Root: l.Root}.LogPath() }

// ProcessLog opens the process log for the standard logger.
func ProcessLog(l Layout) (io.WriteCloser, error) {
	if err := os.MkdirAll(l.Root, 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(processLogPath(l), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// refusalError turns a start refusal of the daemon into a StartError with its sentences.
func refusalError(name, code string, err error) error {
	var cr *daemon.ConfigRefusal
	if errors.As(err, &cr) {
		return &StartError{Name: name, Code: "config", Sentences: cr.Sentences(a2ashape.Lang())}
	}
	return &StartError{Name: name, Code: code, Sentences: []string{oneLine(err)}}
}

// oneLine is the first line of err, at most 300 bytes.
func oneLine(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			s = s[:i]
			break
		}
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// nodeOwner owns the goroutines of the node layer. A panic there may have left a lock of the
// shared layer held, which would hang every identity while the service manager saw a live
// process; so the node logs it and ends at once with ExitPanic (second review N-12 item 3).
type nodeOwner struct{ n *Node }

func (o nodeOwner) OwnerName() string { return "node" }

func (o nodeOwner) Panicked(r safego.Record) {
	o.n.logf("node: PANIC in the node layer (goroutine %s): %s\n%s", r.Goroutine, r.Value, r.Stack)
	if o.n.logFile != nil {
		_ = o.n.logFile.Sync()
	}
	o.n.opts.exit(ExitPanic)
}

// identityOwner owns the goroutines of one hosted identity: a panic stops that identity alone.
type identityOwner struct {
	n *Node
	h *hosted
}

func (o *identityOwner) OwnerName() string { return o.h.name }

func (o *identityOwner) Panicked(r safego.Record) {
	h := o.h
	h.mu.Lock()
	h.panics = append(h.panics, r)
	if len(h.panics) > 8 {
		h.panics = h.panics[len(h.panics)-8:]
	}
	if h.reason == "" {
		h.reason = "panic in " + r.Goroutine + ": " + r.Value
		if len(h.reason) > 300 {
			h.reason = h.reason[:300]
		}
	}
	d, cancel := h.d, h.cancel
	h.mu.Unlock()
	o.n.logf("node: panic in identity %s (goroutine %s): %s\n%s", h.name, r.Goroutine, r.Value, r.Stack)
	o.n.identityLog(h, "anet: panic (goroutine %s): %s; the node stops this identity", r.Goroutine, r.Value)
	// Stop it: the control server ends, then runIdentity closes the daemon.
	if d != nil {
		d.RequestStop()
	}
	if cancel != nil {
		cancel()
	}
}

func validIdentityName(name string) bool { return daemon.ValidIdentityName(name) }

// homeRelay is the first relay marked home, else the first, else "".
func homeRelay(rs []nodesvc.Relay) string {
	for _, r := range rs {
		if r.Home {
			return r.URL
		}
	}
	if len(rs) > 0 {
		return rs[0].URL
	}
	return ""
}

// identityAnswers reports that the identity's control listener is up and is this process's (the
// listener check of internal/localpeer, with the identity's token).
func identityAnswers(dl daemon.Layout) bool {
	addr := daemon.LocalControlAddr(dl)
	tb, err := os.ReadFile(dl.ControlTokenPath())
	if addr == "" || err != nil {
		return false
	}
	c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return false
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return localpeer.Verify(ctx, c, strings.TrimSpace(string(tb))) == nil
}

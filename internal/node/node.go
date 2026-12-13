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
	// PeerStarted, when set, is called once the peer endpoint runs, with the node's context, the
	// node directory, the peer key and the hub pool: the anet binary starts the relay admission token
	// client there (internal/peerlink, 4.3.2), which a build without peer-to-peer does not contain.
	// It returns the token client for the node's status, nil when none runs. enabled is false when
	// node.json peer.enabled is false: the client then only withdraws the endpoint's admissions
	// (4.3.2 "Node behaviour", security review L-2).
	PeerStarted func(ctx context.Context, dir string, key ed25519.PrivateKey, hubs nodesvc.HubPool, enabled bool) nodesvc.PeerTokens
	// NewPeer, when set, makes a fresh peer stack for a restart of the endpoint (anet node
	// rotate-peer-key); without it the key cannot be rotated while the node runs.
	NewPeer func() nodesvc.PeerStack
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
	// identityReadyWait bounds the wait for a started identity's control API; tests shorten it.
	identityReadyWait time.Duration
}

// testHookRunning is set by builds with the anet_testhooks tag (testhooks.go) only.
var testHookRunning func(n *Node)

// beforeMigrate, set by tests, runs after the control API is bound and written to node.json and
// before the migration.
var beforeMigrate func(n *Node)

// identityStartHook, set by tests, runs first in every identity start, under its recovery.
var identityStartHook func(name string)

// identityReadyHook, set by tests, holds back the node's view of a started identity's answer while
// it returns false.
var identityReadyHook func(name string) bool

// Node is one running node process.
type Node struct {
	l          Layout
	cfg        Config
	opts       Options
	lock       *daemon.DataLock
	started    time.Time
	hubs       nodesvc.HubPool
	peer       nodesvc.PeerStack
	peerKey    ed25519.PrivateKey // guarded by peerMu once the node runs
	peerMu     sync.RWMutex       // peer and peerKey: replaced by a rotation of the peer key
	rotateMu   sync.Mutex         // one rotation at a time
	relayMu    sync.Mutex         // relaysSet
	relaysSet  string             // the relay map last given to the peer stack (relaysKey)
	tokens     atomic.Value       // nodesvc.PeerTokens, set once the token client runs
	peerState  atomic.Value       // string: off, unavailable, failed, running (read by the services' goroutines)
	ctx        context.Context    // the node layer's goroutines belong to nodeOwner
	cancel     context.CancelFunc
	logger     *log.Logger
	serviceEnv []string // ServiceEnvNames at the start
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
	name   string
	layout daemon.Layout
	mu     sync.Mutex
	state  string
	reason string // why it failed, one line
	d      *daemon.Daemon
	aid    string
	ctx    context.Context // the identity's run context (its owner is identityOwner)
	octx   context.Context // carries identityOwner from the start on (calls into the identity's code)
	cancel context.CancelFunc
	ended  chan struct{} // closed when the run goroutine has finished (store closed)
	panics []safego.Record
	// panicked counts this identity's panics since its last start: a run with none ends stopped,
	// although panics recorded before a restart are still shown.
	panicked int
	logFile  *os.File // the identity's daemon.log while it runs (its daemon's logger writes there)
	since    time.Time
	stopped  bool   // stopped on request (not by a failure)
	refused  string // the StartError code of the last refused start ("config", "busy", ...)
	ran      bool   // the current run reached the running state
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
	// Closed but kept: a goroutine of an identity whose close timed out may still log or panic,
	// and reads n.logFile without a lock (review F-10); a write to the closed file fails quietly.
	if n.logFile != nil {
		_ = n.logFile.Close()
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
	// What ANET_SERVICE_ENV added to the service's environment, by name (re-check R-2): a list
	// left in a shell profile carries those variables into every later start.
	n.serviceEnv = ServiceEnvNames(n.opts.Supervisor, os.Getenv)
	if len(n.serviceEnv) > 0 {
		n.logf("node: the service manager passes these variables named in %s: %s", ServiceEnvList, strings.Join(n.serviceEnv, ", "))
	}
	// The control API is bound and written to node.json before anything else (security review
	// F-5): from the moment node.lock is held, node.json names this node's listener and not the
	// address of an earlier run. It is served after the migration, so that no identity is
	// started or stopped through it while a 0.3.x daemon is being stopped; a request that arrives
	// meanwhile waits in the listener's queue.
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
	if beforeMigrate != nil {
		beforeMigrate(n)
	}
	// 3.5.6 steps 1 and 2, at every start: a 0.3.x daemon still holding an identity of this
	// home is asked to stop, and every identity's config.json loses the removed p2p keys.
	n.migrated = migrateIdentities(n.l, n.logf)
	// The migration may have moved modules.p2p.lan to node.json peer.lan; the endpoint starts below.
	if cfg, _, err := LoadConfig(n.l); err == nil {
		n.cfg.Peer.LAN = cfg.Peer.LAN
	}
	n.serve()
	if err := n.hubs.Start(n.ctx, nodesvc.HubPoolConfig{
		Dir: n.l.Dir(), Prefer: n.cfg.Hubs.Prefer, Exclude: n.cfg.Hubs.Exclude, Push: n.cfg.Push.Enabled,
		UserAgent: "anet/" + version.V, Logf: n.logf,
		Events: func(e nodesvc.HubEvent) {
			if e.Kind == nodesvc.RelaysChanged {
				n.syncRelays()
			}
		},
	}); err != nil {
		n.logf("node: hub pool: %v", err)
	}
	n.startPeer()
	safego.Go(n.ctx, "node.peer-locator", func() { n.watchLocator(n.ctx) })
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
		// A failure is restarted by the service manager; a refused configuration and identities
		// that were all stopped cleanly (on request, while they started) are not (3.5.1).
		code := ExitFailed
		switch {
		case n.allRefusedForConfig():
			code = ExitConfig
		case !n.anyFailed():
			code = ExitOK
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
	if p := n.peerNow(); p != nil && n.peerStateNow() == "running" {
		_ = p.Close()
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

// anyFailed reports whether a hosted identity is in the state failed.
func (n *Node) anyFailed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, h := range n.ids {
		h.mu.Lock()
		s := h.state
		h.mu.Unlock()
		if s == StateFailed {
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
	h.state, h.reason, h.since, h.stopped, h.refused, h.ran, h.panicked = StateStarting, "", time.Now(), false, "", false, 0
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

// startLocked runs the daemon of h. Called under n.ops. Everything the start does with the
// identity's files runs as the identity (security review F-7): a panic there, from a damaged file
// or a bug, fails this start and stops no other identity.
func (n *Node) startLocked(h *hosted) error {
	owner := &identityOwner{n: n, h: h}
	idctx := safego.WithOwner(context.Background(), owner)
	h.mu.Lock()
	h.octx = idctx
	h.mu.Unlock()
	var err error
	if safego.Run(idctx, "identity.start", func() { err = n.startIdentity(h, owner, idctx) }) {
		return err
	}
	// The panic may have come after the daemon was made: its run is being stopped (identityOwner);
	// wait for its close so that a later start finds the data lock free.
	h.mu.Lock()
	ended := h.ended
	h.mu.Unlock()
	if ended != nil {
		select {
		case <-ended:
		case <-time.After(n.closeAfter + 5*time.Second):
		}
	}
	return &StartError{Name: h.name, Code: "failed", Sentences: []string{"The identity panicked while it started; see node.log."}}
}

// startIdentity is startLocked's work, under the identity's recovery.
func (n *Node) startIdentity(h *hosted, owner *identityOwner, idctx context.Context) error {
	if identityStartHook != nil {
		identityStartHook(h.name)
	}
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
	// The identity's own log, in its own data directory (3.5.1, 6.3; security review F-2): the
	// daemon and its modules write there, not to the process's standard logger.
	lf, err := os.OpenFile(dl.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return refusalError(h.name, "failed", fmt.Errorf("open daemon.log: %w", err))
	}
	lg := log.New(lf, "", log.LstdFlags)
	d, err := daemon.NewWithOptions(dl, daemon.Options{Owner: owner, Host: &identityHost{n: n, h: h}, Logger: lg})
	if err != nil {
		_ = lf.Close()
		if errors.Is(err, daemon.ErrDataLockHeld) {
			return &StartError{Name: h.name, Code: "busy", Sentences: []string{"Another process holds this identity's data directory; stop it first."}}
		}
		return refusalError(h.name, "config", err)
	}
	runCtx, cancel := context.WithCancel(idctx)
	ended := make(chan struct{})
	h.mu.Lock()
	h.d, h.aid, h.ctx, h.cancel, h.ended, h.logFile = d, d.AID(), runCtx, cancel, ended, lf
	h.mu.Unlock()
	lg.Printf("anet: %s runs in the anet node of %s (pid %d); the node's own log is %s",
		h.name, n.l.Root, os.Getpid(), n.l.LogPath())
	safego.Go(idctx, "node.identity", func() { n.runIdentity(h, d, runCtx, ended) })
	// Ready when the identity's control API accepts connections, or failed when the run ended.
	deadline := time.Now().Add(n.readyWait())
	for time.Now().Before(deadline) {
		select {
		case <-ended:
			h.mu.Lock()
			why, state := h.reason, h.state
			h.mu.Unlock()
			// Stopped on request before the node saw it answer: a client that waited for the
			// identity's own /status and then sent its /shutdown (ANet Inbox, a harness). That is
			// a clean stop, not a failed start.
			if state == StateStopped {
				n.logf("node: %s was stopped while it started", h.name)
				return nil
			}
			if why == "" {
				why = "the identity's control API ended at once"
			}
			return &StartError{Name: h.name, Code: "failed", Sentences: []string{why}}
		default:
		}
		if (identityReadyHook == nil || identityReadyHook(h.name)) && identityAnswers(dl) {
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
	// A start that timed out stops the daemon it made (security review F-8): no identity runs
	// under the state "failed", and its data lock is free for the next start.
	h.mu.Lock()
	h.reason = fmt.Sprintf("its control API did not answer within %s", n.readyWait())
	h.mu.Unlock()
	d.RequestStop()
	cancel()
	select {
	case <-ended:
	case <-time.After(n.closeAfter + 5*time.Second):
	}
	return &StartError{Name: h.name, Code: "failed", Sentences: []string{
		fmt.Sprintf("The identity's control API did not answer within %s, and the start was stopped; see anet logs.", n.readyWait())}}
}

// readyWait bounds the wait for a started identity's control API.
func (n *Node) readyWait() time.Duration {
	if n.opts.identityReadyWait > 0 {
		return n.opts.identityReadyWait
	}
	return 30 * time.Second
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
	case !ok || h.panicked > 0:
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
		if h.logFile != nil {
			_ = h.logFile.Close() // nothing of the daemon runs any more
			h.logFile = nil
		}
	}
	if closeErr != nil {
		n.logf("node: %s close: %v", h.name, oneLine(closeErr))
	}
	state, reason := h.state, h.reason
	wasRunning := h.ran
	h.mu.Unlock()
	close(ended)
	if state == StateFailed {
		n.logf("node: %s failed: %s", h.name, reason)
		n.identityLog(h, "anet: this identity was stopped by the node: %s", reason)
	} else {
		n.logf("node: %s stopped", h.name)
	}
	// The node ends when no identity runs (3.5.4): with a failure status only when a failure
	// ended the last one (a panic, a control API that ended with an error, a close that did not
	// finish), so that the service manager starts it again; every clean end is 0 and is not
	// restarted (3.5.1). A clean end is also the identity's own: POST /shutdown on its control
	// API, as ANet Inbox, ANet Local and anet 0.3.x stop it, ends its control API without a node
	// request, and was taken for a failure (status 3). An identity that failed while it started
	// is the start's business (run, or the caller of the control API).
	if wasRunning && !n.anyRunning() {
		code := ExitOK
		if state == StateFailed {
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

// identityLog writes a line about the identity, from the node, to the identity's own daemon.log.
func (n *Node) identityLog(h *hosted, format string, args ...any) {
	f, err := os.OpenFile(h.layout.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	log.New(f, "", log.LstdFlags).Printf(format, args...)
}

// ProcessLog opens the log of the process's standard logger and of its standard output and error
// (a detached start): the node's own log, node/node.log. The identities write to their own
// daemon.log (security review F-2); what reaches the standard logger is the node's.
func ProcessLog(l Layout) (io.WriteCloser, error) {
	if err := ensureDir(l); err != nil {
		return nil, err
	}
	return os.OpenFile(l.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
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
	h.panicked++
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

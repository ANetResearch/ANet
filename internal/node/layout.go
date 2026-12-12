// Package node is the anet node process (connectivity v2, section 3.5): one process per account
// and anet home hosts every enabled identity of the home, each with its own *daemon.Daemon (data
// directory, data lock, store, outbox, control listener and token, A2A listener, modules), and
// shares the node layer between them: the hub pool and the peer endpoint (D2-ext; there is no
// per-identity isolation option), behind the interfaces of internal/nodesvc.
//
// A data directory outside the home (ANET_DATA_DIR naming a raw directory, as tests and scripts
// use it) runs a standalone node hosting exactly that identity, with its node directory at
// <data dir>/node/ (3.5.1). A standalone node is never put under a service manager.
//
// The node has its own loopback control API (control.go, 3.5.4) with its own bearer token; the
// identities keep theirs, unchanged, so ANet Inbox and ANet Local keep working through the
// identity control routes, config.json and control_token.txt (7.2, 7.6).
//
// Failure containment (3.5.1, SR-14): every goroutine is started with internal/safego. A panic in
// a goroutine of one identity stops that identity alone; a panic in a goroutine of the node layer
// itself ends the process with a non-zero status, because it may have left a lock of the shared
// layer held (second review N-12), and the service manager starts the node again.
package node

import (
	"os"
	"path/filepath"

	"github.com/ANetResearch/ANet/internal/anethome"
)

// Names inside the node directory (3.5.2).
const (
	DirName      = "node"
	ConfigFile   = "node.json"
	LockFile     = "node.lock"
	TokenFile    = "control_token.txt"
	PeerKeyFile  = "peer.key"
	LogFile      = "node.log"
	HubsFile     = "hubs.json"
	PathsFile    = "paths.cbor"
	TokensFile   = "tokens.cbor"
	AdmitFile    = "admit.cbor"
	DefaultIdent = anethome.DefaultName
)

// Layout is where a node keeps its files: Root is the anet home, or the data directory of a
// standalone node.
type Layout struct {
	Root       string
	Standalone bool
}

// HomeLayout is the node of the anet home ($ANET_HOME, else ~/.anet).
func HomeLayout() Layout { return Layout{Root: anethome.Home()} }

// Dir is <root>/node.
func (l Layout) Dir() string { return filepath.Join(l.Root, DirName) }

func (l Layout) ConfigPath() string  { return filepath.Join(l.Dir(), ConfigFile) }
func (l Layout) LockPath() string    { return filepath.Join(l.Dir(), LockFile) }
func (l Layout) TokenPath() string   { return filepath.Join(l.Dir(), TokenFile) }
func (l Layout) PeerKeyPath() string { return filepath.Join(l.Dir(), PeerKeyFile) }
func (l Layout) LogPath() string     { return filepath.Join(l.Dir(), LogFile) }

// IdentityDir is the data directory of the hosted identity name: the root for "default", and
// <home>/ids/<name> for any other name of a home. A standalone node hosts only "default".
func (l Layout) IdentityDir(name string) string {
	if name == "" || name == anethome.DefaultName {
		return l.Root
	}
	return filepath.Join(l.Root, anethome.IDsDir, name)
}

// Identity is one identity directory a node may host.
type Identity struct {
	Name string
	Dir  string
}

// Candidates lists the identity directories of the node: the default (the root) first, then each
// valid name under <home>/ids in name order. Whether a directory holds an initialized identity is
// the caller's question.
func (l Layout) Candidates() []Identity {
	out := []Identity{{Name: anethome.DefaultName, Dir: l.Root}}
	if l.Standalone {
		return out
	}
	ents, err := os.ReadDir(filepath.Join(l.Root, anethome.IDsDir))
	if err != nil {
		return out
	}
	for _, e := range ents {
		if e.IsDir() && anethome.ValidName(e.Name()) {
			out = append(out, Identity{Name: e.Name(), Dir: filepath.Join(l.Root, anethome.IDsDir, e.Name())})
		}
	}
	return out
}

// ForDataDir places a data directory: inside the anet home's layout it is the home's identity of
// that name, hosted by the home's node; anywhere else it is a standalone node's only identity,
// named "default". Paths are compared after cleaning and resolving symbolic links, so ANet
// Inbox's and ANet Local's ANET_DATA_DIR=~/.anet addresses the home's node (7.2, 7.6).
func ForDataDir(dir string) (Layout, string) {
	home := anethome.Home()
	d := resolve(dir)
	if d == resolve(home) {
		return Layout{Root: home}, anethome.DefaultName
	}
	if parent := filepath.Dir(d); parent == resolve(filepath.Join(home, anethome.IDsDir)) {
		if name := filepath.Base(d); anethome.ValidName(name) && name != anethome.DefaultName {
			return Layout{Root: home}, name
		}
	}
	return Layout{Root: dir, Standalone: true}, anethome.DefaultName
}

// resolve cleans p, makes it absolute and resolves symbolic links where the path exists.
func resolve(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	// The directory may not exist yet: resolve its parent.
	if r, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(r, filepath.Base(p))
	}
	return p
}

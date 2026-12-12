// Package safego starts every goroutine of the node packages (connectivity v2, 3.5.1, SR-14):
// internal/node, internal/daemon, internal/hubpool, internal/peerlink and the modules. A goroutine
// started with Go recovers a panic, records it, and reports it to the goroutine's owner, which the
// context carries: the node stops only the identity that owns the goroutine, and the other
// identities continue. A repository test (TestNoBareGoStatement) forbids a bare go statement in
// those packages.
//
// What this does not cover, and what the service manager is for: a Go fatal error (concurrent map
// write, stack exhaustion, out of memory) ends the whole process; recover cannot stop it. The node
// runs under systemd, launchd or a scheduled task that restarts it (internal/node, supervisor).
//
// A goroutine whose context carries no owner keeps Go's own behaviour: the panic is recorded and
// then raised again, which ends the process (a daemon run without a node, a test, the CLI).
//
// Standard library only.
package safego

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"time"
)

// Owner is who a goroutine belongs to: one hosted identity, or the node itself.
type Owner interface {
	// OwnerName is recorded with every panic of the owner's goroutines ("node", or the
	// identity's name).
	OwnerName() string
	// Panicked is called once for each recovered panic, on the goroutine that panicked, after
	// the recovery. It must not block: the owner stops itself asynchronously.
	Panicked(r Record)
}

// Record is one recovered panic.
type Record struct {
	Owner     string    `json:"owner"`
	Goroutine string    `json:"goroutine"` // the name given to Go
	Value     string    `json:"value"`     // the panic value, at most MaxValue bytes
	Stack     string    `json:"stack"`     // at most MaxStack bytes
	At        time.Time `json:"at"`
}

// Bounds of a Record.
const (
	MaxValue = 1 << 10
	MaxStack = 16 << 10
	// keep is how many records Recent returns.
	keep = 32
)

type ownerKey struct{}

// WithOwner returns a context whose goroutines (started with Go) belong to o.
func WithOwner(ctx context.Context, o Owner) context.Context {
	return context.WithValue(ctx, ownerKey{}, o)
}

// OwnerOf is the owner ctx carries, or nil.
func OwnerOf(ctx context.Context) Owner {
	if ctx == nil {
		return nil
	}
	o, _ := ctx.Value(ownerKey{}).(Owner)
	return o
}

// Go runs fn on a new goroutine that belongs to ctx's owner. name says what the goroutine does
// ("daemon.outbox", "a2a.serve"); it is recorded with a panic. ctx is used only to find the
// owner: fn receives nothing from it, and its cancellation does not stop fn.
func Go(ctx context.Context, name string, fn func()) {
	o := OwnerOf(ctx)
	go func() { // the one go statement of the node packages
		defer recoverTo(o, name)
		fn()
	}()
}

// Run runs fn on the calling goroutine with the recovery of Go: a panic in fn is recorded and
// reported to ctx's owner, and Run returns normally. It reports whether fn returned without a
// panic. For code that already runs on a goroutine it did not start (an accept loop's callback).
func Run(ctx context.Context, name string, fn func()) (ok bool) {
	defer recoverTo(OwnerOf(ctx), name) // a recovered panic leaves ok false
	fn()
	return true
}

// recoverTo recovers a panic and reports it to o; without an owner it raises the panic again. It
// must be the deferred function itself: recover stops a panic only when the deferred function
// calls it directly.
func recoverTo(o Owner, name string) {
	v := recover()
	if v == nil {
		return
	}
	r := Record{Goroutine: name, Value: clip(fmt.Sprint(v), MaxValue), Stack: clip(string(debug.Stack()), MaxStack), At: time.Now()}
	if o == nil {
		r.Owner = "none"
		remember(r)
		panic(v)
	}
	r.Owner = o.OwnerName()
	remember(r)
	o.Panicked(r)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

var (
	recentMu sync.Mutex
	recent   []Record
)

func remember(r Record) {
	recentMu.Lock()
	defer recentMu.Unlock()
	recent = append(recent, r)
	if len(recent) > keep {
		recent = append([]Record(nil), recent[len(recent)-keep:]...)
	}
}

// Recent returns the last recovered panics of this process, oldest first.
func Recent() []Record {
	recentMu.Lock()
	defer recentMu.Unlock()
	return append([]Record(nil), recent...)
}

// Package idlog carries the logger of one hosted identity in a context, so that the code an
// identity runs (its daemon and its modules) writes to that identity's own daemon.log and not to
// the process's standard logger, which in a node hosting several identities belongs to the node
// (connectivity v2, 3.5.1 and 6.3; security review F-2).
package idlog

import (
	"context"
	"log"
)

type ctxKey struct{}

// WithLogger returns ctx carrying l.
func WithLogger(ctx context.Context, l *log.Logger) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, l)
}

// From returns the logger ctx carries, or the standard logger (a daemon run on its own, a test).
func From(ctx context.Context) *log.Logger {
	if ctx != nil {
		if l, ok := ctx.Value(ctxKey{}).(*log.Logger); ok && l != nil {
			return l
		}
	}
	return log.Default()
}

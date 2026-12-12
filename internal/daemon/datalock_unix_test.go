//go:build unix

package daemon

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

// holdShared holds a shared lock on path for d, as a client's probe does for a moment, and returns
// once it is held.
func holdShared(t *testing.T, path string, d time.Duration) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(d)
		_ = f.Close()
	}()
}

// R-1: the identity's data lock is retried past a probe, as the node lock is: a single attempt
// fails against the probe's shared lock, the start of a daemon does not.
func TestDataLockAcquireOutlastsAProbe(t *testing.T) {
	l := NewLayout(t.TempDir())
	if err := l.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	holdShared(t, l.LockPath(), 300*time.Millisecond)
	if k, err := AcquireDataLock(l); !errors.Is(err, ErrDataLockHeld) {
		k.Release()
		t.Fatalf("a single attempt against a probe: %v", err)
	}
	k, err := AcquireDataLockWithin(l, time.Second)
	if err != nil {
		t.Fatalf("retried acquire: %v", err)
	}
	k.Release()

	// The daemon's start takes the lock the same way.
	root := t.TempDir()
	writeTestConfig(t, root, map[string]any{"control_addr": "127.0.0.1:0"})
	if _, _, err := EnsureLayoutInit(NewLayout(root)); err != nil {
		t.Fatal(err)
	}
	holdShared(t, NewLayout(root).LockPath(), 300*time.Millisecond)
	d, err := NewWithOptions(NewLayout(root), Options{})
	if err != nil {
		t.Fatalf("a daemon started during a probe: %v", err)
	}
	d.Close()
}

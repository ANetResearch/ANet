package daemon

// datalock.go is the data directory lock (KEL §8.1 KEL-10, FS-9 follow-up): a running daemon holds
// an exclusive flock on <data directory>/daemon.lock for as long as the process lives, and the
// operating system releases it when the process ends, however it ends. A command with an offline
// branch (`anet retention set`, the steps of `anet identity` that work on files) looks at the lock
// before it touches anything: a lock that is held while the control plane does not answer means a
// daemon is there and busy, and writing the files under it would be undone by it.

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrDataLockHeld is a data directory whose lock another process (or another daemon of this
// process) holds.
var ErrDataLockHeld = errors.New("anet: the data directory is in use by a running daemon")

// DataLock is a held data directory lock.
type DataLock struct{ f *os.File }

// LockPath is the lock file of the data directory.
func (l Layout) LockPath() string { return filepath.Join(l.Root, "daemon.lock") }

// AcquireDataLock takes the lock of l, creating the file (0600) when it is not there. It returns
// ErrDataLockHeld when a daemon holds it.
func AcquireDataLock(l Layout) (*DataLock, error) {
	if err := l.EnsureRoot(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(l.LockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockData(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &DataLock{f: f}, nil
}

// AcquireDataLockWithin is AcquireDataLock retried for up to d while the lock is held, so that a
// client's probe (DataLockHeld holds a shared lock for a moment) does not make a starting daemon
// answer that its data directory is busy (re-check R-1).
func AcquireDataLockWithin(l Layout, d time.Duration) (*DataLock, error) {
	if err := l.EnsureRoot(); err != nil {
		return nil, err
	}
	return AcquireLockFileWithin(l.LockPath(), d)
}

// Release gives the lock up. It is safe on nil and on a released lock.
func (k *DataLock) Release() {
	if k == nil || k.f == nil {
		return
	}
	_ = k.f.Close()
	k.f = nil
}

// DataLockHeld reports whether a daemon holds the lock of l. A directory without a lock file, or
// one that cannot be opened, is not held. See LockFileHeld for how it looks.
func DataLockHeld(l Layout) bool { return LockFileHeld(l.LockPath()) }

// AcquireLockFile takes the exclusive lock of the file at path, as AcquireDataLock does for a data
// directory: the node's node.lock (internal/node) is held the same way. The directory must exist.
func AcquireLockFile(path string) (*DataLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockData(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &DataLock{f: f}, nil
}

// LockFileHeld reports whether a process holds the exclusive lock of the file at path. A missing
// file, or one that cannot be opened, is not held. It looks with a shared lock, which fails only
// against an exclusive one: two probes at the same time never see each other as a holder (security
// review F-3), and a probe holds its shared lock for the moment of the look only.
func LockFileHeld(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	held, err := probeLock(f)
	return err == nil && held
}

// AcquireLockFileWithin is AcquireLockFile retried for up to d while the lock is held, so that a
// probe's momentary shared lock (LockFileHeld) does not make a starting holder give up.
func AcquireLockFileWithin(path string, d time.Duration) (*DataLock, error) {
	deadline := time.Now().Add(d)
	for {
		k, err := AcquireLockFile(path)
		if !errors.Is(err, ErrDataLockHeld) || time.Now().After(deadline) {
			return k, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

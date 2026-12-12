//go:build windows

package daemon

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockData takes an exclusive lock on the first byte of f without waiting (LockFileEx with
// LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY). The lock belongs to the handle, as a flock belongs
// to the open file description: a lock held through another handle, in this process or another, is
// ErrDataLockHeld. The system releases it when the handle is closed or the process ends.
func lockData(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
		return ErrDataLockHeld
	}
	return err
}

// probeLock reports whether another handle holds the exclusive lock on the first byte of f: it
// takes a shared lock without waiting (LockFileEx with LOCKFILE_FAIL_IMMEDIATELY only) and gives it
// back at once.
func probeLock(f *os.File) (bool, error) {
	ov := &windows.Overlapped{}
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ov)
	switch {
	case err == nil:
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ov)
		return false, nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
		return true, nil
	}
	return false, err
}

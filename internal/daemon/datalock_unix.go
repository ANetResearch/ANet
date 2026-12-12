//go:build unix

package daemon

import (
	"errors"
	"os"
	"syscall"
)

// lockData takes the exclusive, non-blocking flock on f. A lock held by another open file
// description, in this process or another, is ErrDataLockHeld.
func lockData(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return ErrDataLockHeld
		}
		return err
	}
}

// probeLock reports whether another open file description holds an exclusive flock on f: it takes
// a shared, non-blocking flock and gives it back at once.
func probeLock(f *os.File) (bool, error) {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		switch {
		case err == nil:
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			return false, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return true, nil
		}
		return false, err
	}
}

// filelock.go — the lock files: they keep two opload processes from editing the
// same config file, or from starting an agent, at once.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// fileLockWait bounds how long withFileLock waits for another writer; a
// variable so tests can shorten it.
var fileLockWait = 5 * time.Second

const fileLockPoll = 20 * time.Millisecond

// errLockHeld is wrapped by the error of a lockWithin that ran out of time.
var errLockHeld = errors.New("still held")

// withFileLock runs fn while holding the lock of the sibling ".<base>.lock" of
// target. The lock is on a separate file because the writers replace target by a
// rename.
func withFileLock(target string, fn func() error) error {
	lockPath := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".lock")
	f, err := lockWithin(lockPath, fileLockWait)
	if errors.Is(err, errLockHeld) {
		return fmt.Errorf("another opload process has held %s for %s; try again", lockPath, fileLockWait)
	}
	if err != nil {
		return err
	}
	defer f.Close() // releases the flock
	return fn()
}

// lockWithin takes the exclusive flock on path within wait. Closing the file
// releases it. The file is never removed: a waiter could otherwise lock a
// deleted file while another process locks its successor. Anything but a regular
// file at path is an error.
func lockWithin(path string, wait time.Duration) (*os.File, error) {
	f, _, err := openRegularFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("%s is %w after %s", path, errLockHeld, wait)
		}
		time.Sleep(fileLockPoll)
	}
}

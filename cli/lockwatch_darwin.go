// lockwatch_darwin.go — screen lock and sleep, read through libSystem without
// cgo (the way golang.org/x/sys/unix calls it; see lockwatch_darwin.s).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// lockStateKey is the notify(3) key macOS posts when the screen locks; its
// state is 1 while locked. Undocumented; observed on macOS 27.3. If a release
// drops the key, registering still works and the state reads 0.
var lockStateKey = "com.apple.sessionagent.screenIsLocked"

var errLockWatchClosed = errors.New("the screen lock watch is closed")

// newLockWatchFile wraps the descriptor a watch reads its events from.
var newLockWatchFile = os.NewFile

// readLockState reads the state behind a watch's token.
var readLockState = notifyState

//go:linkname libSyscall syscall.syscall
func libSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname libSyscall6 syscall.syscall6
func libSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname libSyscallX syscall.syscallX
func libSyscallX(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:cgo_import_dynamic libc_notify_register_file_descriptor notify_register_file_descriptor "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_notify_get_state notify_get_state "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_notify_cancel notify_cancel "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_clock_gettime_nsec_np clock_gettime_nsec_np "/usr/lib/libSystem.B.dylib"

// Set in lockwatch_darwin.s.
var (
	notifyRegisterFDAddr uintptr
	notifyGetStateAddr   uintptr
	notifyCancelAddr     uintptr
	clockNsecAddr        uintptr
)

func defaultOpenLockWatch(ctx context.Context, onLock func(), onEnd func(error)) (*lockWatch, error) {
	f, token, err := registerNotify(lockStateKey)
	if err != nil {
		return nil, err
	}

	// mu keeps locked from using the token once it is cancelled.
	var mu sync.Mutex
	closed := false
	// shut reports whether this call was the one that closed the watch.
	shut := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return false
		}
		closed = true
		f.Close()
		notifyCancel(token)
		return true
	}
	stopAfter := context.AfterFunc(ctx, func() { shut() })

	go func() {
		var buf [4]byte // one token per post; there is only one registration
		for {
			if _, err := io.ReadFull(f, buf[:]); err != nil {
				stopAfter()
				if shut() {
					onEnd(fmt.Errorf("the screen lock watch ended: %w", err))
				}
				return
			}
			onLock()
		}
	}()

	return &lockWatch{
		locked: func() (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if closed {
				return false, errLockWatchClosed
			}
			state, err := readLockState(token)
			return state != 0, err
		},
		close: func() {
			stopAfter()
			shut()
		},
	}, nil
}

// registerNotify returns a file that yields four bytes for each post of key.
// The file is a duplicate: notifyCancel closes the descriptor that libnotify
// handed out, and closing that number twice could hit an unrelated file.
func registerNotify(key string) (*os.File, uint32, error) {
	name, err := syscall.BytePtrFromString(key)
	if err != nil {
		return nil, 0, err
	}
	// no child may start between creating a descriptor and marking it
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	var fd int32
	var token uint32 // a C int, never negative
	err = notifyError(libSyscall6(notifyRegisterFDAddr, uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&fd)), 0, uintptr(unsafe.Pointer(&token)), 0, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("notify_register_file_descriptor: %w", err)
	}
	syscall.CloseOnExec(int(fd))

	own, err := syscall.Dup(int(fd))
	if err != nil {
		notifyCancel(token)
		return nil, 0, fmt.Errorf("duplicate the notify descriptor: %w", err)
	}
	syscall.CloseOnExec(own)
	// non-blocking, so that Close wakes the reader
	if err := syscall.SetNonblock(own, true); err != nil {
		syscall.Close(own)
		notifyCancel(token)
		return nil, 0, fmt.Errorf("prepare the notify descriptor: %w", err)
	}
	return newLockWatchFile(uintptr(own), "notify"), token, nil
}

func notifyState(token uint32) (uint64, error) {
	var state uint64
	err := notifyError(libSyscall(notifyGetStateAddr, uintptr(token), uintptr(unsafe.Pointer(&state)), 0))
	if err != nil {
		return 0, fmt.Errorf("notify_get_state: %w", err)
	}
	return state, nil
}

func notifyCancel(token uint32) {
	libSyscall(notifyCancelAddr, uintptr(token), 0, 0) //nolint:errcheck // fails only for a token that is already gone
}

// notifyError turns the result of a notify(3) call into an error. The status
// is a C uint32, so the upper half of the register means nothing.
func notifyError(r1, _ uintptr, errno syscall.Errno) error {
	if errno != 0 {
		return errno
	}
	if status := r1 & math.MaxUint32; status != 0 {
		return fmt.Errorf("status %d", status)
	}
	return nil
}

// defaultSleptTotal is the clock that counts sleep minus the one that stops
// for it.
func defaultSleptTotal() time.Duration {
	const monotonicRaw, uptimeRaw = 4, 8 // clockid_t, <time.h>
	awake := clockNsec(uptimeRaw)        // first, so that the difference is never negative
	return clockNsec(monotonicRaw) - awake
}

// clockNsec reads a clock; 0 means it could not be read.
func clockNsec(id uintptr) time.Duration {
	r1, _, errno := libSyscallX(clockNsecAddr, id, 0, 0)
	ns := uint64(r1)
	if errno != 0 || ns > math.MaxInt64 {
		return 0
	}
	return time.Duration(ns)
}

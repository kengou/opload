package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"testing"
	"time"
)

// lockWatchTestKey points the watch at a key of its own for one test: the real
// one must never be posted, or every listener on this Mac believes it locked.
func lockWatchTestKey(t *testing.T) string {
	t.Helper()
	old := lockStateKey
	lockStateKey = fmt.Sprintf("com.opload.test.lock.%d.%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() { lockStateKey = old })
	return lockStateKey
}

// lockWatchTestFile captures the descriptor behind the next watch.
func lockWatchTestFile(t *testing.T) *lockWatchFileCapture {
	t.Helper()
	c := &lockWatchFileCapture{}
	old := newLockWatchFile
	newLockWatchFile = func(fd uintptr, name string) *os.File {
		c.f = old(fd, name)
		return c.f
	}
	t.Cleanup(func() { newLockWatchFile = old })
	return c
}

type lockWatchFileCapture struct{ f *os.File }

type lockWatchTestEvents struct {
	lock chan struct{}
	end  chan error
}

func openLockWatchForTest(t *testing.T, ctx context.Context) (*lockWatch, lockWatchTestEvents) {
	t.Helper()
	ev := lockWatchTestEvents{lock: make(chan struct{}, 16), end: make(chan error, 16)}
	w, err := openLockWatch(ctx, func() { ev.lock <- struct{}{} }, func(err error) { ev.end <- err })
	if err != nil {
		t.Fatalf("openLockWatch: %v", err)
	}
	t.Cleanup(w.close)
	return w, ev
}

func lockWatchNotifyutil(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("/usr/bin/notifyutil", args...).CombinedOutput(); err != nil {
		t.Fatalf("notifyutil: %v: %s", err, out)
	}
}

func wantLockWatchState(t *testing.T, w *lockWatch, want bool) {
	t.Helper()
	got, err := w.locked()
	if err != nil {
		t.Fatalf("locked: %v", err)
	}
	if got != want {
		t.Errorf("locked = %v, want %v", got, want)
	}
}

func wantNoLockWatchEnd(t *testing.T, ev lockWatchTestEvents) {
	t.Helper()
	select {
	case err := <-ev.end:
		t.Errorf("unexpected onEnd(%v)", err)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestLockWatch_PostRunsOnLockAndStateIsRead(t *testing.T) {
	key := lockWatchTestKey(t)
	w, ev := openLockWatchForTest(t, t.Context())
	wantLockWatchState(t, w, false)

	// two rounds: the reader must survive its first event
	for range 2 {
		lockWatchNotifyutil(t, "-s", key, "1", "-p", key)
		select {
		case <-ev.lock:
		case <-time.After(5 * time.Second):
			t.Fatal("onLock did not run within 5s of the post")
		}
		wantLockWatchState(t, w, true)

		lockWatchNotifyutil(t, "-s", key, "0")
		wantLockWatchState(t, w, false)
	}
}

func TestLockWatch_LostDescriptorEndsOnce(t *testing.T) {
	lockWatchTestKey(t)
	file := lockWatchTestFile(t)
	w, ev := openLockWatchForTest(t, t.Context())

	if err := file.f.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ev.end:
		if err == nil {
			t.Error("onEnd got no reason")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onEnd did not run")
	}
	if _, err := w.locked(); err == nil {
		t.Error("locked reports a state after the watch ended")
	}
	w.close()
	wantNoLockWatchEnd(t, ev)
}

func TestLockWatch_CloseIsNotAnEnd(t *testing.T) {
	lockWatchTestKey(t)
	w, ev := openLockWatchForTest(t, t.Context())
	w.close()
	w.close()
	if _, err := w.locked(); err == nil {
		t.Error("locked reports a state after close")
	}
	wantNoLockWatchEnd(t, ev)
}

func TestLockWatch_ContextIsNotAnEnd(t *testing.T) {
	lockWatchTestKey(t)
	ctx, cancel := context.WithCancel(t.Context())
	w, ev := openLockWatchForTest(t, ctx)
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := w.locked(); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watch still open after its context ended")
		}
		time.Sleep(time.Millisecond)
	}
	wantNoLockWatchEnd(t, ev)
}

func TestLockWatch_FailedStateReadIsAnError(t *testing.T) {
	if state, err := notifyState(math.MaxUint32); err == nil {
		t.Errorf("state %d for a token that was never issued, want an error", state)
	}
}

// An open watch that cannot read its state must say so: the boolean next to the
// error means nothing, least of all "unlocked".
func TestLockWatch_OpenWatchPassesOnFailedStateRead(t *testing.T) {
	lockWatchTestKey(t)
	w, _ := openLockWatchForTest(t, t.Context())
	wantLockWatchState(t, w, false) // open and readable until the read fails

	old := readLockState
	readLockState = func(uint32) (uint64, error) { return old(math.MaxUint32) } // never issued
	t.Cleanup(func() { readLockState = old })
	_, err := w.locked()
	if err == nil {
		t.Fatal("locked hides that the state could not be read")
	}
	if errors.Is(err, errLockWatchClosed) {
		t.Fatalf("the watch is closed, so the failed read was not tested: %v", err)
	}
}

// The watch and libnotify each close their own descriptor. A leak grows the
// count; this does not notice a double close.
func TestLockWatch_CloseReleasesDescriptors(t *testing.T) {
	lockWatchTestKey(t)
	count := func() int {
		entries, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	cycle := func() {
		w, _ := openLockWatchForTest(t, t.Context())
		w.close()
	}
	cycle() // whatever libnotify and the poller open once
	before := count()
	for range 20 {
		cycle()
	}
	deadline := time.Now().Add(5 * time.Second)
	for count() > before {
		if time.Now().After(deadline) {
			t.Fatalf("%d descriptors open, %d before", count(), before)
		}
		time.Sleep(time.Millisecond)
	}
}

// Reads the real key, whatever its state is now; never posts it.
func TestLockWatch_RealKeyRegistersAndReads(t *testing.T) {
	w, err := openLockWatch(t.Context(), func() {}, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if _, err := w.locked(); err != nil {
		t.Errorf("state not readable: %v", err)
	}
}

func TestSleptTotal_StableWhileAwake(t *testing.T) {
	before := sleptTotal()
	if before < 0 {
		t.Errorf("negative sleep total %s", before)
	}
	time.Sleep(50 * time.Millisecond)
	if d := (sleptTotal() - before).Abs(); d >= 10*time.Millisecond {
		t.Errorf("sleep total moved by %s while awake", d)
	}
}

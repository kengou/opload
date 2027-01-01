// lockpolicy.go — what the policy of OPLOAD_CLEAR_ON makes the agent do. With
// `lock`, nothing is served or read while the screen is locked, and any doubt
// about that counts as locked: a watch that ended, a state that cannot be read.
// With `sleep`, the values are forgotten within a minute after waking, and always
// before a request is answered.
package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// The texts of a refusal.
const (
	screenLockedText  = "the screen is locked; unlock it and try again"
	lockWatchDeadText = "the lock watch does not work, so the agent cannot tell whether the screen is locked and serves no values; " +
		"run `opload agent stop` (the next request starts a fresh agent)"
)

// The values of `lock_watch` in the status.
const (
	lockWatchActive   = "active"
	lockWatchInactive = "inactive"
)

// lockCheckedOps are the requests that return or fetch a value or ask 1Password
// or the user.
var lockCheckedOps = []string{
	agentOpGet, agentOpExport, agentOpWarm, agentOpRefresh,
	agentOpVaults, agentOpItems, agentOpFields, agentOpAdd, agentOpDoctor,
	agentOpUseProfile, agentOpInit,
}

// errLocked is what every lockedError matches.
var errLocked = errors.New(screenLockedText)

// lockedError is a refusal under the policy `lock`, with the text refuseLocked
// gave.
type lockedError struct{ msg string }

func (e *lockedError) Error() string        { return e.msg }
func (e *lockedError) Is(target error) bool { return target == errLocked }

// lockRegistration is one watch of the server; ended is guarded by lockState.mu.
type lockRegistration struct {
	watch *lockWatch
	ended bool
}

// lockState is the server's watch of the screen lock. mu is never held while the
// watch is asked or closed: an event may arrive meanwhile.
type lockState struct {
	mu     sync.Mutex
	reg    *lockRegistration // nil while nothing is registered
	status string            // one of the lockWatch* values
}

func (l *lockState) current() *lockRegistration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reg
}

// state is the last known one, so that a status never waits for the system.
func (l *lockState) state() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

func (l *lockState) setStatus(status string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status = status
}

// openReadableWatch is openLockWatch for a watch whose state can be read.
//
// What it cannot notice is a macOS release that no longer posts the undocumented
// key: registering would still work and the state would read "unlocked". The
// policy rests on that key; only a test with a real lock shows that it works.
func openReadableWatch(ctx context.Context, onLock func(), onEnd func(error)) (*lockWatch, error) {
	w, err := openLockWatch(ctx, onLock, onEnd)
	if err != nil {
		return nil, err
	}
	if _, err := w.locked(); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

// startWatching registers the server's watch.
func (s *agentServer) startWatching() error {
	reg := &lockRegistration{}
	w, err := openReadableWatch(s.ctx,
		func() { s.clearSelf(clearScreenLock) },
		func(err error) { s.endWatch(reg, err) })
	if err != nil {
		return err
	}
	s.watch.mu.Lock()
	defer s.watch.mu.Unlock()
	if reg.ended {
		return errors.New("the lock watch ended at once")
	}
	reg.watch = w
	s.watch.reg, s.watch.status = reg, lockWatchActive
	return nil
}

// endWatch gives up a watch that ended or cannot be read, once. From then on
// every request is refused, until checkWatch has registered another one. The
// agent's own shutdown closes the watch too; that is no failure of it.
func (s *agentServer) endWatch(reg *lockRegistration, cause error) {
	if s.ctx.Err() != nil {
		return
	}
	s.watch.mu.Lock()
	reg.ended = true
	installed := s.watch.reg == reg
	if installed {
		s.watch.reg, s.watch.status = nil, lockWatchInactive
	}
	s.watch.mu.Unlock()
	if !installed {
		return
	}
	reg.watch.close()
	fmt.Fprintf(s.logOut, "warn: the lock watch does not work, no values are served until it does: %v\n", cause)
	s.clearSelf(clearScreenLock)
}

// refuseLocked reports whether the policy forbids serving or reading a value
// now, and the text that says why. It forgets nothing when the screen is locked;
// see lockedNow. During the shutdown it leaves the refusal to the ended context
// of the request; see withheld.
func (s *agentServer) refuseLocked() (msg string, refused bool) {
	if !s.clearOn.lock {
		return "", false
	}
	reg := s.watch.current()
	if reg == nil {
		return lockWatchDeadText, true
	}
	locked, err := reg.watch.locked()
	switch {
	case err != nil && s.ctx.Err() != nil:
		return "", false
	case err != nil:
		s.endWatch(reg, err)
		return lockWatchDeadText, true
	case locked:
		return screenLockedText, true
	default:
		return "", false
	}
}

// lockedNow is refuseLocked as an error. It also forgets every value: the event
// of this lock may have been missed.
func (s *agentServer) lockedNow() error {
	msg, refused := s.refuseLocked()
	if !refused {
		return nil
	}
	s.clearSelf(clearScreenLock)
	return &lockedError{msg}
}

// withheld is the reason why nothing read under ctx may leave the agent any
// more: a locked screen, a clear, a cancel, a sleep or the agent's shutdown.
func (s *agentServer) withheld(ctx context.Context) error {
	s.checkSleep(false) // ends ctx
	if err := s.lockedNow(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}

// lastCheck returns the function that reply calls before it sends resp, the
// answer to req with a value: it asks withheld once more. By then the entries are
// audited as served, so one more row says that the reply was not sent.
func (s *agentServer) lastCheck(ctx context.Context, req agentRequest, resp agentResponse) func() (agentResponse, bool) {
	return func() (agentResponse, bool) {
		err := s.withheld(ctx)
		if err == nil {
			return agentResponse{}, false
		}
		s.auditRefused(req, err)
		instead := failure(err)
		instead.Failed, instead.Errors, instead.ErrorCodes = resp.Failed, resp.Errors, resp.ErrorCodes
		return instead, true
	}
}

// refuseRequest answers a request that the policy forbids now.
func (s *agentServer) refuseRequest(req agentRequest) (resp agentResponse, refused bool) {
	if !slices.Contains(lockCheckedOps, req.Op) {
		return agentResponse{}, false
	}
	err := s.lockedNow()
	if err == nil {
		return agentResponse{}, false
	}
	s.auditRefused(req, err)
	return failure(err), true
}

// auditRefused records that err refused a request as a whole: before anything
// was looked up, or when its reply was about to be sent.
func (s *agentServer) auditRefused(req agentRequest, err error) {
	entry := auditEntry{Mode: req.Op, Error: auditErrorText(err)}
	switch {
	case req.Op == agentOpRefresh:
		entry.Mode = auditModeReload
	case req.Op == agentOpGet && envNameRe.MatchString(req.Name):
		entry.Item = req.Name
	}
	s.writeAudit(req, entry)
}

// checkWatch is the backstop that runs once a minute: it registers again after
// the watch ended, and forgets the values when the event of a lock was missed.
func (s *agentServer) checkWatch() {
	if !s.clearOn.lock {
		return
	}
	if s.watch.current() == nil {
		if s.startWatching() != nil {
			return // logged when the watch ended; the next check tries again
		}
		fmt.Fprintln(s.logOut, "the lock watch works again")
	}
	s.lockedNow() //nolint:errcheck // called for the forgetting
}

// sleepTolerance is by how much sleptTotal may move without a sleep: it is the
// difference of two clocks that are not read at the same instant.
const sleepTolerance = time.Second

// checkSleep forgets every value when the machine slept since the last call. A
// concurrent request waits until that is done. A total that fell comes from a
// clock that could not be read and counts as a sleep. So does a negative one at
// the start of a request; later it would end every request.
func (s *agentServer) checkSleep(newRequest bool) {
	if !s.clearOn.sleep {
		return
	}
	s.sleepMu.Lock()
	defer s.sleepMu.Unlock()
	moved := func(total time.Duration) bool { return (total - s.slept).Abs() >= sleepTolerance }
	total := sleptTotal()
	if moved(total) {
		// Look again: a process that was stopped between the reads of the two
		// clocks sees a difference that is gone at the next look.
		total = sleptTotal()
	}
	if !moved(total) && (total >= 0 || !newRequest) {
		return // s.slept stays, so that short sleeps add up
	}
	s.dropForSleep()
	s.slept = total
}

// checkClearPolicy reports a policy that this system cannot honour.
func checkClearPolicy(p clearPolicy) error {
	if p.lock {
		w, err := openReadableWatch(context.Background(), func() {}, func(error) {})
		if err != nil {
			return clearPolicyError(p, fmt.Errorf("watch the screen lock: %w", err))
		}
		w.close()
	}
	return nil
}

// clearPolicyError is the startError for a policy with a part that does not work
// here; cannot reads on from "cannot".
func clearPolicyError(p clearPolicy, cannot error) error {
	return &startError{startCodeLockWatch, fmt.Errorf(
		"%s is %s, but opload cannot %w; to do without, run `opload config set %s off` (and unset %s in the environment)",
		keyClearOn, p, cannot, keyClearOn, keyClearOn)}
}

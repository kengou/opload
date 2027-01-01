// clear.go — the `clear` request: the agent forgets its cached values on
// demand. Forgetting means that they are no longer referenced or served; Go
// cannot overwrite the strings that held them. The `cancel` request is here too:
// it ends the requests under way as a clear does and forgets nothing.
package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// The sources of a clear.
const (
	clearManual     = "manual"
	clearScreenLock = "screen_lock"
	clearSession    = "session"
	clearSleep      = "sleep"
)

// clearPolicy is which automatic sources make the agent forget its values. It
// is read once from OPLOAD_CLEAR_ON when the agent starts; no request changes it.
type clearPolicy struct{ lock, sleep bool }

const clearPolicyOff = "off"

// String is the form parseClearPolicy reads.
func (p clearPolicy) String() string {
	switch {
	case p.lock && p.sleep:
		return "lock,sleep"
	case p.lock:
		return "lock"
	case p.sleep:
		return "sleep"
	default:
		return clearPolicyOff
	}
}

// parseClearPolicy reads a value of OPLOAD_CLEAR_ON. Its error reads on from the
// key and does not contain the value.
func parseClearPolicy(s string) (clearPolicy, error) {
	for _, p := range []clearPolicy{{}, {lock: true}, {sleep: true}, {lock: true, sleep: true}} {
		if s == p.String() {
			return p, nil
		}
	}
	return clearPolicy{}, errors.New("must be off, lock, sleep or lock,sleep")
}

// allows reports whether a clear from source is carried out. A manual one always
// is.
func (p clearPolicy) allows(source string) (allowed, known bool) {
	switch source {
	case clearManual:
		return true, true
	case clearScreenLock, clearSession:
		return p.lock, true
	case clearSleep:
		return p.sleep, true
	default:
		return false, false
	}
}

// errCleared ends every batch that began before a clear. It wraps
// context.Canceled, so abortsBatch stops the batch.
var errCleared = fmt.Errorf("the agent was told to forget its values during this request; try again (%w)", context.Canceled)

// errCancelled ends every batch that began before a cancel.
var errCancelled error = cancelledError{}

// cancelledError unwraps to context.Canceled, as errCleared does.
type cancelledError struct{}

func (cancelledError) Error() string { return "the load was cancelled" }
func (cancelledError) Unwrap() error { return context.Canceled }

// requestBatch is the requests that one clear, lock, sleep, remove or cancel
// ends together.
type requestBatch struct {
	ctx    context.Context // the reads of these requests run under it
	end    context.CancelCauseFunc
	unsent int // requests that can ask 1Password and are not answered yet
}

// currentBatch returns the batch that a request joins now. Its caller holds s.mu.
func (s *agentServer) currentBatch() *requestBatch {
	if s.batch == nil {
		s.batch = &requestBatch{}
		s.batch.ctx, s.batch.end = context.WithCancelCause(s.ctx)
	}
	return s.batch
}

// batchContext is the context of the current batch. What ends the batch is its
// cause: errCleared or errCancelled.
func (s *agentServer) batchContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentBatch().ctx
}

// joinBatch makes req part of the current batch and returns the batchContext.
// accept calls it before the request looks at anything, so that waiting requests
// are ended too. One that can ask 1Password counts for `cancel` until answered is
// called, which its caller must do once.
func (s *agentServer) joinBatch(req agentRequest) (ctx context.Context, answered func()) {
	if !slices.Contains(lockCheckedOps, req.Op) {
		return s.batchContext(), func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.currentBatch()
	b.unsent++
	return b.ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		b.unsent--
	}
}

// clearAll forgets every cached value and every failed read, and ends the
// batches that run or wait. It returns the number of values. It takes only s.mu:
// a batch can have the turn for minutes while 1Password waits for an approval.
// fetch checks its context under s.mu before it stores, so no read that began before
// the clear can put a value back.
func (s *agentServer) clearAll() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.values)
	clear(s.values)
	clear(s.lastErrors)
	s.endBatch(errCleared)
	return n
}

// endBatch ends the current batch for cause: each of its requests that is not
// answered yet fails with it. It reports whether one of them can ask 1Password. Its
// caller holds s.mu.
func (s *agentServer) endBatch(cause error) (ended bool) {
	if s.batch == nil {
		return false
	}
	ended = s.batch.unsent > 0
	s.batch.end(cause)
	s.batch = nil // the next request gets a new one
	return ended
}

// handleCancel ends the current batch and forgets nothing. Like clearAll it takes
// only s.mu. It gives out nothing, so it is answered behind a locked screen too.
func (s *agentServer) handleCancel(req agentRequest) agentResponse {
	s.mu.Lock()
	cancelled := s.endBatch(errCancelled)
	s.mu.Unlock()
	s.writeAudit(req, auditEntry{Mode: agentOpCancel, Cancelled: &cancelled})
	return agentResponse{OK: true, Cancelled: &cancelled}
}

func (s *agentServer) handleClear(req agentRequest) agentResponse {
	allowed, known := s.clearOn.allows(req.Source)
	if !known {
		return failureCode(codeBadRequest, fmt.Sprintf("unknown clear source %q: use %s, %s, %s or %s",
			req.Source, clearManual, clearScreenLock, clearSession, clearSleep))
	}
	if !allowed {
		return agentResponse{OK: true, Ignored: keyClearOn + " is " + s.clearOn.String()}
	}
	n := s.clearAll()
	s.auditClear(req, n)
	return agentResponse{OK: true, Cleared: &n}
}

// clearSelf is a clear the agent decides on itself, whatever the policy says. It
// is audited only when it dropped a value, so that a night of sleep cycles
// leaves no entries.
func (s *agentServer) clearSelf(source string) {
	if n := s.clearAll(); n > 0 {
		s.auditClear(agentRequest{Source: source}, n)
	}
}

func (s *agentServer) auditClear(req agentRequest, n int) {
	fmt.Fprintf(s.logOut, "cleared %d cached values (%s)\n", n, req.Source)
	s.writeAudit(req, auditEntry{Mode: agentOpClear, Source: req.Source, Cleared: &n})
}

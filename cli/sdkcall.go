// sdkcall.go — how the agent calls 1Password: one request at a time has the
// turn, and each call runs in a goroutine of its own. The SDK ignores a
// cancellation while it waits for a prompt, for minutes, so a request waits for
// the call or for the end of its batch, whichever comes first, and then leaves
// the call behind. Until such an abandoned call returns, every request that
// needs 1Password fails at once: nothing waits behind it and nothing retries.
package main

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"
)

// callTimeout is when a call that does not return is abandoned. 1Password gives
// up on a prompt after about three minutes, and a client waits five. A variable
// so that tests can shorten it.
var callTimeout = 4 * time.Minute

// sdkCall is a call that has not returned. It is abandoned once ctx has ended.
type sdkCall struct {
	ctx  context.Context
	done chan struct{} // closed when it has returned
}

// promptOpenLocked reports whether an abandoned call is out. Its caller holds
// s.mu. It follows from the context alone, so it is true as soon as whatever
// ended the batch has ended it.
func (s *agentServer) promptOpenLocked() bool {
	return s.call != nil && s.call.ctx.Err() != nil
}

func (s *agentServer) promptOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.promptOpenLocked()
}

// takeTurn waits until no other request uses 1Password, at most until ctx ends.
// done hands the turn on.
func (s *agentServer) takeTurn(ctx context.Context) (done func(), err error) {
	refused := func() error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if s.promptOpen() {
			return errPromptOpen
		}
		return nil
	}
	if err := refused(); err != nil {
		return nil, err
	}
	select {
	case s.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if err := refused(); err != nil {
		<-s.turn
		return nil, err
	}
	return func() { <-s.turn }, nil
}

// askOnePassword builds the client if there is none and runs fn, and returns
// what fn did, or the end of ctx if that comes first; a late result goes nowhere.
// called is false when nothing was started. The caller has the turn. From the
// moment 1Password lets the agent in, also too late for this call, the agent
// keeps the list of the profile at path; see holdList.
func askOnePassword[T any](s *agentServer, ctx context.Context, path string, fn func(context.Context, onePassword) (T, error)) (res T, called bool, err error) {
	var none T
	s.mu.Lock()
	switch {
	case ctx.Err() != nil:
		s.mu.Unlock()
		return none, false, context.Cause(ctx)
	case s.call != nil: // with the turn taken, only an abandoned one
		s.mu.Unlock()
		return none, false, errPromptOpen
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel() // after the look at callCtx below
	call := &sdkCall{ctx: callCtx, done: make(chan struct{})}
	s.call = call
	op := onePasswordClient
	s.mu.Unlock()

	var got T
	var gotErr error
	go func() {
		defer close(call.done)
		if gotErr = op.connect(callCtx); gotErr == nil {
			s.holdList(path)
			if callCtx.Err() == nil {
				// The check: a late approval after a cancel must start nothing.
				got, gotErr = fn(callCtx, op)
			}
		}
		if gotErr != nil {
			op.drop()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.call = nil
	}()

	select {
	case <-call.done:
	case <-callCtx.Done():
	}
	if callCtx.Err() != nil {
		// got may still be written: it is not looked at.
		if cause := context.Cause(callCtx); !errors.Is(cause, context.DeadlineExceeded) {
			return none, true, cause
		}
		return none, true, errNoAnswer
	}
	return got, true, gotErr
}

// load resolves the references of one batch in a single call, made when the
// first of them is asked for.
type load struct {
	s    *agentServer
	ctx  context.Context
	path string // of the profile
	// held are the values that were fresh when the batch began, by reference.
	held map[string]cachedValue
	// read are those the batch has read. The agent has them only after keep.
	read map[string]cachedValue
	refs []string // the others, each once

	done    bool
	called  bool // 1Password was asked
	secrets map[string]secret
	err     error // why there are no secrets
}

// newLoad plans a batch over entries; with all set, also the fresh ones are read
// again. turnErr is the error of takeTurn: with one, nothing is called.
func (s *agentServer) newLoad(ctx context.Context, path string, entries []profileEntry, all bool, turnErr error) *load {
	l := &load{s: s, ctx: ctx, path: path, held: map[string]cachedValue{}, read: map[string]cachedValue{}, done: turnErr != nil, err: turnErr}
	seen := map[string]bool{}
	for _, e := range entries {
		if cv, ok := s.fresh(e); ok && !all {
			l.held[e.Ref] = cv
		} else if !seen[e.Ref] {
			seen[e.Ref] = true
			l.refs = append(l.refs, e.Ref)
		}
	}
	return l
}

// fresh is agentServer.fresh for an entry of this batch: what was fresh when the
// batch began stays so, as the call does not read it.
func (l *load) fresh(e profileEntry) (cachedValue, bool) {
	if cv, ok := l.held[e.Ref]; ok {
		return cv, true
	}
	if cv, ok := l.read[e.Ref]; ok {
		return cv, true
	}
	return l.s.fresh(e)
}

// keep stores what the batch has read: all of it, or nothing once it may not
// leave the agent any more, and then the error says why. It comes after the audit
// rows, which take time, so that a cancel meanwhile leaves nothing behind, and
// before the turn is given back, so that who waits for it finds the values.
func (l *load) keep() error {
	s := l.s
	if err := s.withheld(l.ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.ctx.Err() != nil {
		return context.Cause(l.ctx)
	}
	maps.Copy(s.values, l.read)
	for ref := range l.read {
		delete(s.lastErrors, ref)
	}
	return nil
}

func (l *load) run() {
	if l.done {
		return
	}
	l.done = true
	l.secrets = make(map[string]secret, len(l.refs))
	var ask []string
	for _, ref := range l.refs {
		if err := validateSecretRef(ref); err != nil {
			l.secrets[ref] = secret{err: err}
		} else {
			ask = append(ask, ref)
		}
	}
	if len(ask) == 0 {
		l.called = true
		return
	}
	got, called, err := askOnePassword(l.s, l.ctx, l.path, func(ctx context.Context, op onePassword) (map[string]secret, error) {
		// The one place where secrets are read: the list may be another one than
		// when this request began.
		listed, others := l.s.splitListed(ask)
		read := make(map[string]secret, len(ask))
		if len(listed) > 0 {
			resolved, err := op.resolve(ctx, listed)
			if err != nil {
				return nil, err
			}
			maps.Copy(read, resolved)
		}
		for _, ref := range others { // last, whatever 1Password answered
			read[ref] = secret{err: errNotListed}
		}
		return read, nil
	})
	l.called, l.err = called, err
	if err != nil {
		l.err = callError{err}
	}
	for _, ref := range ask {
		read, ok := got[ref]
		if !ok { // never an empty value instead
			read = secret{err: errors.New("1Password returned no value for this reference")}
		}
		l.secrets[ref] = read
	}
}

// fetch returns the value of one profile entry of the batch, for keep to store, or
// stores the failure for status; the failure of the whole call is that of every reference it was for. A
// cancelled read says nothing about the entry and leaves its last failure as it
// is, and so does one that was not made. ctx is the request's
// batchContext: once it has ended, 1Password is not called, and what a call
// still answers is neither stored nor returned; the same when the screen is
// found locked before or after the read. The check before it matters to a batch
// that waited for another one: an approval must not be asked for behind a locked
// screen. cached is for audit: false when 1Password was asked, else nil. The
// caller has the turn.
func (l *load) fetch(e profileEntry) (cv cachedValue, cached *bool, err error) {
	s := l.s
	if err := s.withheld(l.ctx); err != nil {
		return cachedValue{}, nil, err
	}
	l.run()
	if !l.called {
		return cachedValue{}, nil, l.err
	}
	cached = new(false)
	read := l.secrets[e.Ref]
	if l.err != nil {
		read = secret{err: l.err}
	}
	if msg, refused := s.refuseLocked(); refused {
		return cachedValue{}, cached, &lockedError{msg}
	}
	now := nowFunc().Round(0)
	s.mu.Lock()
	defer s.mu.Unlock()
	err = read.err
	if l.ctx.Err() != nil {
		err = context.Cause(l.ctx)
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, errNotListed) {
			refs := []string{e.Ref}
			if l.err != nil {
				refs = l.refs
				if s.list == nil {
					// Before approval every request can name a different profile.
					// This failed connection covers the entire current load.
					s.lastErrors = make(map[string]readError, len(refs))
				}
			}
			last := readError{text: lastErrorText(err.Error()), code: errorCodeOf(err), at: now}
			for _, ref := range refs {
				s.lastErrors[strings.Clone(ref)] = last
			}
		}
		return cachedValue{}, cached, err
	}
	cv = cachedValue{value: read.value, fetchedAt: now}
	// A ref is a substring of the profile. A cache key that survives edits
	// should not keep the entire previous file alive.
	l.read[strings.Clone(e.Ref)] = cv
	return cv, cached, nil
}

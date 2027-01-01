package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clearLoadOps are the requests that read secrets.
var clearLoadOps = []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh}

// clearCounts returns how many values and failed reads srv remembers.
func clearCounts(srv *agentServer) (values, failures int) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return len(srv.values), len(srv.lastErrors)
}

// clearRows returns the audit rows of mode "clear".
func clearRows(t *testing.T) []auditEntry {
	t.Helper()
	var out []auditEntry
	for _, r := range auditRows(t) {
		if r.Mode == "clear" {
			out = append(out, r)
		}
	}
	return out
}

// clearServer holds two values and the failure of a third entry.
func clearServer(t *testing.T) *agentServer {
	t.Helper()
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "GONE=op://W/gone/f")
	srv.logOut = io.Discard
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value", "op://W/b/f": "dummy-value"})
	srv.handle(agentRequest{Op: agentOpWarm})
	if values, failures := clearCounts(srv); values != 2 || failures != 1 {
		t.Fatalf("setup: %d values, %d failures", values, failures)
	}
	return srv
}

// clearBlockedOp makes the first read of ref ignore its cancellation: it signals
// started and answers with value and err only after release. Every other read
// answers at once.
func clearBlockedOp(t *testing.T, ref string, err error) (started, release chan struct{}, calls *atomic.Int32) {
	t.Helper()
	started, release, calls = make(chan struct{}), make(chan struct{}), new(atomic.Int32)
	var once sync.Once
	stubOp(t, func(args ...string) ([]byte, error) {
		calls.Add(1)
		blocked := false
		if args[1] == ref {
			once.Do(func() {
				blocked = true
				close(started)
				<-release
			})
		}
		if blocked && err != nil {
			return nil, err
		}
		return []byte("dummy-value\n"), nil
	})
	return started, release, calls
}

// clearWithin sends a manual clear and fails when it takes longer than a second.
func clearWithin(t *testing.T, srv *agentServer) {
	t.Helper()
	done := make(chan agentResponse, 1)
	go func() { done <- srv.handle(agentRequest{Op: agentOpClear, Source: clearManual}) }()
	select {
	case resp := <-done:
		if !resp.OK || resp.Cleared == nil {
			t.Errorf("clear = %+v", resp)
		}
	case <-time.After(time.Second):
		t.Error("clear did not return within 1s")
	}
}

// clearWaitQueued returns once a goroutine waits for the turn inside handler.
func clearWaitQueued(t *testing.T, handler string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 1<<20)
	for time.Now().Before(deadline) {
		for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, handler) && strings.Contains(g, "takeTurn") && strings.Contains(g, "[select") {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("%s never waited for the running batch", handler)
}

func TestClear_PolicyDecidesPerSource(t *testing.T) {
	const manual, lock, session, sleep = "manual", "screen_lock", "session", "sleep"
	for policy, accepted := range map[string]map[string]bool{
		"off":        {manual: true},
		"lock":       {manual: true, lock: true, session: true},
		"sleep":      {manual: true, sleep: true},
		"lock,sleep": {manual: true, lock: true, session: true, sleep: true},
	} {
		for _, source := range []string{manual, lock, session, sleep, "display_sleep", "bogus", ""} {
			t.Run(policy+"/"+source, func(t *testing.T) {
				srv := clearServer(t)
				var err error
				if srv.clearOn, err = parseClearPolicy(policy); err != nil {
					t.Fatal(err)
				}
				reply := wireCall(t, srv, fmt.Sprintf(`{"op":"clear","source":%q,"client_pid":7,"client_ppid":6,"client_pname":"zsh"}`, source))
				values, failures := clearCounts(srv)
				rows := clearRows(t)

				if accepted[source] {
					if reply["ok"] != true || reply["cleared"] != float64(2) {
						t.Errorf("reply = %v", reply)
					}
					statusWantAbsent(t, reply, "ignored", "error")
					if values != 0 || failures != 0 {
						t.Errorf("%d values, %d failures left", values, failures)
					}
					if len(rows) != 1 || rows[0].Source != source || rows[0].Cleared == nil || *rows[0].Cleared != 2 ||
						rows[0].PID != 7 || rows[0].PName != "zsh" {
						t.Errorf("audit rows = %+v", rows)
					}
					return
				}
				statusWantAbsent(t, reply, "cleared")
				if values != 2 || failures != 1 || len(rows) != 0 {
					t.Errorf("%d values, %d failures left, audit rows = %+v", values, failures, rows)
				}
				switch source {
				case lock, session, sleep:
					if reply["ok"] != true || reply["ignored"] != "OPLOAD_CLEAR_ON is "+policy {
						t.Errorf("reply = %v", reply)
					}
				default:
					if reply["ok"] != false || reply["error_code"] != "bad_request" {
						t.Errorf("reply = %v", reply)
					}
				}
			})
		}
	}
}

func TestClear_NothingHeldIsAuditedForAClient(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	if reply := wireCall(t, srv, `{"op":"clear","source":"manual"}`); reply["ok"] != true || reply["cleared"] != float64(0) {
		t.Errorf("reply = %v, want cleared 0", reply)
	}
	if rows := clearRows(t); len(rows) != 1 || rows[0].Cleared == nil || *rows[0].Cleared != 0 {
		t.Errorf("audit rows = %+v, want one with cleared 0", rows)
	}
	out := runAuditToString(t, "--mode", "clear")
	if !strings.Contains(out, "manual") || !strings.Contains(out, "1 entries: 0 cache hits, 0 secrets read from 1Password") {
		t.Errorf("opload audit --mode clear:\n%s", out)
	}
}

func TestClearSelf_AuditedOnlyWhenItDropped(t *testing.T) {
	srv := clearServer(t)
	srv.clearSelf(clearSleep)
	srv.clearSelf(clearSleep)
	rows := clearRows(t)
	if len(rows) != 1 || rows[0].Source != "sleep" || *rows[0].Cleared != 2 || rows[0].PID != os.Getpid() {
		t.Errorf("audit rows = %+v, want one of this process with cleared 2", rows)
	}
}

// A value whose batch began before a clear is neither stored nor returned, no
// matter whether it was read before the clear or arrives after it. The next
// batch works as always.
func TestClear_LateValueIsDropped(t *testing.T) {
	for _, op := range clearLoadOps {
		for wantCalls, ref := range []string{"op://W/a/f", "op://W/b/f"} {
			t.Run(op+" "+ref, func(t *testing.T) {
				srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
				srv.logOut = io.Discard
				started, release, calls := clearBlockedOp(t, ref, nil)
				running := make(chan agentResponse, 1)
				go func() { running <- srv.handle(agentRequest{Op: op, Name: "A"}) }()
				<-started
				clearWithin(t, srv)
				close(release)
				waitForCall(srv)

				resp := <-running
				if resp.OK || resp.ErrorCode != "cleared" || resp.Warmed != 0 {
					t.Errorf("%s: ok = %v, code = %q, warmed = %d, want cleared", op, resp.OK, resp.ErrorCode, resp.Warmed)
				}
				if data, err := json.Marshal(resp); err != nil || strings.Contains(string(data), "dummy-value") {
					t.Errorf("%s: the reply holds a value (marshal error %v)", op, err)
				}
				if values, failures := clearCounts(srv); values != 0 || failures != 0 {
					t.Errorf("%d values, %d failures stored after the clear", values, failures)
				}
				if got := int(calls.Load()); got != wantCalls+1 {
					t.Errorf("op calls = %d, want %d", got, wantCalls+1)
				}

				if next := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); !next.OK || next.Value != "dummy-value" {
					t.Errorf("get after the clear: ok = %v, error = %q", next.OK, next.Error)
				}
				if values, _ := clearCounts(srv); values != 3 {
					t.Errorf("%d values stored by the next batch, want 3", values)
				}
			})
		}
	}
}

// A batch that waits for the running one is ended by the clear too.
func TestClear_QueuedRefreshCallsNoOp(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	srv.logOut = io.Discard
	started, release, calls := clearBlockedOp(t, "op://W/a/f", nil)
	running, queued := make(chan agentResponse, 1), make(chan agentResponse, 1)
	go func() { running <- srv.handle(agentRequest{Op: agentOpGet, Name: "A"}) }()
	<-started
	go func() { queued <- srv.handle(agentRequest{Op: agentOpRefresh}) }()
	clearWaitQueued(t, "handleRefresh")
	clearWithin(t, srv)
	close(release)
	waitForCall(srv)

	if resp := <-running; resp.OK || resp.ErrorCode != "cleared" || resp.Value != "" {
		t.Errorf("running get: ok = %v, code = %q", resp.OK, resp.ErrorCode)
	}
	resp := <-queued
	if resp.OK || resp.ErrorCode != "cleared" || strings.Contains(resp.Error, "kept") {
		t.Errorf("queued refresh: ok = %v, error = %q, code = %q", resp.OK, resp.Error, resp.ErrorCode)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("op calls = %d, want 1", got)
	}
}

// The log of an export that sent nothing says so for every entry, and still
// counts the reads.
func TestClear_WithheldExportIsNotAuditedAsServed(t *testing.T) {
	for _, code := range []string{"cleared", "locked"} {
		t.Run(code, func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			lockPolicyWarm(t, srv)
			srv.mu.Lock()
			delete(srv.values, "op://W/b/f")
			delete(srv.values, "op://W/c/f")
			srv.mu.Unlock()
			var calls *atomic.Int32
			calls = lockPolicyCountOp(t, func() {
				if calls.Load() < 2 {
					return
				}
				if code == "locked" {
					screen.setLocked(true)
				} else {
					srv.clearAll()
				}
			})
			if resp := srv.handle(agentRequest{Op: agentOpExport}); resp.OK || resp.ErrorCode != code || len(resp.Values) != 0 {
				t.Fatalf("export: ok = %v, code = %q, want %s", resp.OK, resp.ErrorCode, code)
			}

			got := map[string]auditEntry{}
			for _, r := range auditRows(t) {
				if r.Mode == agentOpExport {
					got[r.Item] = r
				}
			}
			// B and C went into one call, which the clear or the lock ended: the
			// first of them says so for the call.
			for _, name := range []string{"A", "B"} {
				r := got[name]
				if r.Error != code {
					t.Errorf("%s: error = %q, want %s", name, r.Error, code)
				}
				// A was held, B and C were read
				if wasRead := r.Cached != nil && !*r.Cached; wasRead != (name != "A") || r.Cached != nil && *r.Cached {
					t.Errorf("%s: audit row = %+v", name, r)
				}
			}
			if r, ok := got["C"]; ok {
				t.Errorf("C: audit row = %+v", r)
			}
		})
	}
}

// The agent's own clear ends a batch as well, also when nothing was held.
func TestClearSelf_EndsTheRunningBatch(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	started, release, _ := clearBlockedOp(t, "op://W/a/f", nil)
	running := make(chan agentResponse, 1)
	go func() { running <- srv.handle(agentRequest{Op: agentOpWarm}) }()
	<-started
	srv.clearSelf(clearScreenLock)
	close(release)
	waitForCall(srv)
	if resp := <-running; resp.ErrorCode != "cleared" {
		t.Errorf("warm: code = %q, want cleared", resp.ErrorCode)
	}
	if values, _ := clearCounts(srv); values != 0 || len(clearRows(t)) != 0 {
		t.Errorf("%d values, audit rows = %+v", values, clearRows(t))
	}
}

// Neither the read a clear cancelled nor one that fails after it is reported as
// the entry's last failure.
func TestClear_CancelledReadIsNoLastError(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		srv := newTestServer(t, "A=op://W/a/f")
		srv.logOut = io.Discard
		started := make(chan struct{})
		stubOpCtx(t, func(ctx context.Context, _ ...string) ([]byte, error) {
			close(started)
			<-ctx.Done()
			return nil, fmt.Errorf("op read: %w", ctx.Err())
		})
		running := make(chan agentResponse, 1)
		go func() { running <- srv.handle(agentRequest{Op: agentOpGet, Name: "A"}) }()
		<-started
		clearWithin(t, srv)
		if resp := <-running; resp.ErrorCode != "cleared" {
			t.Errorf("code = %q, want cleared", resp.ErrorCode)
		}
		statusWantAbsent(t, statusEntry(t, srv, "A"), "last_error", "last_error_code", "last_error_at")
	})
	t.Run("failed late", func(t *testing.T) {
		srv := newTestServer(t, "A=op://W/a/f")
		srv.logOut = io.Discard
		started, release, _ := clearBlockedOp(t, "op://W/a/f", errNotSignedIn)
		running := make(chan agentResponse, 1)
		go func() { running <- srv.handle(agentRequest{Op: agentOpWarm}) }()
		<-started
		clearWithin(t, srv)
		close(release)
		waitForCall(srv)
		if resp := <-running; resp.ErrorCode != "cleared" || resp.ErrorCodes["A"] != "cleared" {
			t.Errorf("code = %q, codes = %v, want cleared", resp.ErrorCode, resp.ErrorCodes)
		}
		statusWantAbsent(t, statusEntry(t, srv, "A"), "last_error", "last_error_code", "last_error_at")
	})
}

// A clear forgets the failures of references that left the profile, which no
// status shows any more.
func TestClear_ForgetsFailuresOfRemovedEntries(t *testing.T) {
	srv := clearServer(t)
	if err := os.WriteFile(os.Getenv("OPLOAD_PROFILE"), []byte("A=op://W/a/f\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv.handle(agentRequest{Op: agentOpClear, Source: clearManual})
	if _, failures := clearCounts(srv); failures != 0 {
		t.Errorf("%d failures remembered", failures)
	}
}

func TestClear_ErrorCode(t *testing.T) {
	if !errors.Is(errCleared, context.Canceled) || !abortsBatch(errCleared) {
		t.Error("errCleared does not stop a batch as a cancellation")
	}
	// the code of a clear wins over that of the read it ended
	for _, err := range []error{errCleared, batchStoppedErr("A", errCleared), errors.Join(errNotSignedIn, errCleared)} {
		if got := errorCodeOf(err); got != "cleared" {
			t.Errorf("%v: code = %q, want cleared", err, got)
		}
	}
}

func TestParseClearPolicy(t *testing.T) {
	for s, want := range map[string]clearPolicy{
		"off":        {},
		"lock":       {lock: true},
		"sleep":      {sleep: true},
		"lock,sleep": {lock: true, sleep: true},
	} {
		got, err := parseClearPolicy(s)
		if err != nil || got != want || got.String() != s {
			t.Errorf("parseClearPolicy(%q) = %+v (%s), %v", s, got, got, err)
		}
	}
	for _, s := range []string{"", "sleep,lock", "lock, sleep", "Lock", leakMarker} {
		if _, err := parseClearPolicy(s); err == nil || strings.Contains(err.Error(), leakMarker) {
			t.Errorf("parseClearPolicy(%q): err = %v, want one without the value", s, err)
		}
	}
}

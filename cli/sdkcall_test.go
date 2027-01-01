package main

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// stuckOnePassword is a 1Password whose prompt stays open: the first call of
// connect or of resolve, as asked, signals started and returns only after
// release, whatever its context says.
type stuckOnePassword struct {
	fakeOnePassword
	started, release          chan struct{}
	connects, resolves, drops atomic.Int32
	mu                        sync.Mutex
	asked                     [][]string
}

func newStuck(t *testing.T, atConnect bool) *stuckOnePassword {
	t.Helper()
	s := &stuckOnePassword{started: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	block := func() {
		once.Do(func() {
			close(s.started)
			<-s.release
		})
	}
	s.connectFn = func(context.Context) error {
		s.connects.Add(1)
		if atConnect {
			block()
		}
		return nil
	}
	s.resolveFn = func(_ context.Context, refs []string) (map[string]secret, error) {
		s.resolves.Add(1)
		s.mu.Lock()
		s.asked = append(s.asked, slices.Clone(refs))
		s.mu.Unlock()
		if !atConnect {
			block()
		}
		got := map[string]secret{}
		for _, ref := range refs {
			got[ref] = secret{value: "dummy-value"}
		}
		return got, nil
	}
	s.dropFn = func() { s.drops.Add(1) }
	stubOnePassword(t, s)
	return s
}

// promptly fails the test when fn takes more than a second.
func promptly[T any](t *testing.T, what string, fn func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- fn() }()
	select {
	case got := <-done:
		return got
	case <-time.After(time.Second):
		t.Fatalf("%s did not return within 1s", what)
		panic("unreachable")
	}
}

// stuckServer holds the value of HELD and has a warm of A and B stuck in
// 1Password.
func stuckServer(t *testing.T) (srv *agentServer, op *stuckOnePassword, warm <-chan agentResponse) {
	t.Helper()
	srv = newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "HELD=op://W/held/f")
	srv.logOut = io.Discard
	srv.clearOn = clearPolicy{sleep: true}
	srv.values["op://W/held/f"] = cachedValue{value: "held-value", fetchedAt: time.Now()}
	op = newStuck(t, false)
	done := make(chan agentResponse, 1)
	go func() { done <- srv.handle(agentRequest{Op: agentOpWarm}) }()
	<-op.started
	return srv, op, done
}

// Whatever ends a batch answers at once, and so does every request of it, while
// the call stays stuck. Until it returns, nothing asks 1Password again.
func TestAbandonedCall(t *testing.T) {
	clock := &sleepClock{}
	old := sleptTotal
	sleptTotal = func() time.Duration { return time.Duration(clock.total.Load()) }
	t.Cleanup(func() { sleptTotal = old })

	for _, tc := range []struct {
		name, code string
		end        func(srv *agentServer)
	}{
		{"cancel", codeCancelled, func(srv *agentServer) { srv.handle(agentRequest{Op: agentOpCancel}) }},
		{"clear", codeCleared, func(srv *agentServer) { srv.handle(agentRequest{Op: agentOpClear, Source: clearManual}) }},
		{"lock", codeCleared, func(srv *agentServer) { srv.clearSelf(clearScreenLock) }},
		{"sleep", codeCleared, func(srv *agentServer) { clock.sleep(time.Minute); srv.checkSleep(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, op, warm := stuckServer(t)
			// one more request waits for its turn
			queued := make(chan agentResponse, 1)
			go func() { queued <- srv.handle(agentRequest{Op: agentOpRefresh}) }()
			clearWaitQueued(t, "handleRefresh")
			if st := srv.handleStatus(agentRequest{}).Status; st.PromptOpen || st.Fetching == nil {
				t.Errorf("status before = %+v", st)
			}

			promptly(t, tc.name, func() bool { tc.end(srv); return true })
			for what, done := range map[string]<-chan agentResponse{"warm": warm, "queued": queued} {
				resp := promptly(t, what, func() agentResponse { return <-done })
				if resp.OK || resp.ErrorCode != tc.code {
					t.Errorf("%s: ok = %v, code = %q, want %s", what, resp.OK, resp.ErrorCode, tc.code)
				}
			}
			st := srv.handleStatus(agentRequest{}).Status
			if !st.PromptOpen || st.Fetching != nil {
				t.Errorf("status = prompt_open %v, fetching %+v", st.PromptOpen, st.Fetching)
			}

			// held values are served, the others fail at once
			held := tc.name == "cancel"
			if !held {
				srv.mu.Lock()
				srv.values["op://W/held/f"] = cachedValue{value: "held-value", fetchedAt: time.Now()}
				srv.mu.Unlock()
			}
			get := promptly(t, "get HELD", func() agentResponse { return srv.handle(agentRequest{Op: agentOpGet, Name: "HELD"}) })
			if get.Value != "held-value" {
				t.Errorf("get HELD: %+v", get.ErrorCode)
			}
			get = promptly(t, "get A", func() agentResponse { return srv.handle(agentRequest{Op: agentOpGet, Name: "A"}) })
			if get.ErrorCode != codePromptOpen {
				t.Errorf("get A: code = %q, want prompt_open", get.ErrorCode)
			}
			for _, req := range []agentRequest{
				{Op: agentOpWarm}, {Op: agentOpExport},
			} {
				resp := promptly(t, req.Op, func() agentResponse { return srv.handle(req) })
				if !resp.OK || resp.ErrorCodes["A"] != codePromptOpen || resp.ErrorCodes["B"] != codePromptOpen || resp.ErrorCodes["HELD"] != "" {
					t.Errorf("%s: ok = %v, codes = %v", req.Op, resp.OK, resp.ErrorCodes)
				}
			}
			for _, req := range []agentRequest{{Op: agentOpRefresh}, {Op: agentOpVaults}, {Op: agentOpDoctor}} {
				resp := promptly(t, req.Op, func() agentResponse { return srv.handle(req) })
				if resp.OK || resp.ErrorCode != codePromptOpen {
					t.Errorf("%s: ok = %v, code = %q, want prompt_open", req.Op, resp.OK, resp.ErrorCode)
				}
			}
			if op.connects.Load() != 1 || op.resolves.Load() != 1 {
				t.Errorf("%d connects, %d resolves while the call is stuck, want 1 and 1", op.connects.Load(), op.resolves.Load())
			}

			// the late answer goes nowhere
			auditBefore := pickerAuditLog(t)
			close(op.release)
			waitForCall(srv)
			srv.mu.Lock()
			values := slices.Collect(maps.Keys(srv.values))
			failures := len(srv.lastErrors)
			srv.mu.Unlock()
			if !slices.Equal(values, []string{"op://W/held/f"}) || failures != 0 || pickerAuditLog(t) != auditBefore {
				t.Errorf("after the release: values of %v, %d failures", values, failures)
			}
			if st := srv.handleStatus(agentRequest{}).Status; st.PromptOpen {
				t.Error("prompt_open after the call has returned")
			}
			if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK || resp.Warmed != 2 {
				t.Errorf("the next load: ok = %v, warmed = %d, error = %q", resp.OK, resp.Warmed, resp.Error)
			}
		})
	}
}

// An approval that arrives after a cancel starts no resolve.
func TestAbandonedCall_LateApprovalResolvesNothing(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	op := newStuck(t, true)
	done := make(chan agentResponse, 1)
	go func() { done <- srv.handle(agentRequest{Op: agentOpWarm}) }()
	<-op.started
	srv.handle(agentRequest{Op: agentOpCancel})
	if resp := promptly(t, "warm", func() agentResponse { return <-done }); resp.ErrorCode != codeCancelled {
		t.Errorf("warm: code = %q", resp.ErrorCode)
	}
	close(op.release)
	waitForCall(srv)
	if n := op.resolves.Load(); n != 0 {
		t.Errorf("%d resolves after the cancel", n)
	}
	if n := op.drops.Load(); n != 0 {
		t.Errorf("the client was dropped %d times although nothing failed", n)
	}
}

// A call that does not return at all is abandoned too.
func TestAbandonedCall_Timeout(t *testing.T) {
	old := callTimeout
	callTimeout = 20 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	srv, op, warm := stuckServer(t)
	resp := promptly(t, "warm", func() agentResponse { return <-warm })
	if resp.ErrorCodes["A"] != codeTimeout || !srv.promptOpen() {
		t.Errorf("codes = %v, prompt open %v", resp.ErrorCodes, srv.promptOpen())
	}
	close(op.release)
	waitForCall(srv)
}

// One load is one call, with every reference once; one that fails does not fail
// the others.
func TestLoad_OneCall(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "A2=op://W/a/f", "GONE=op://W/gone/f")
	srv.logOut = io.Discard
	var asked [][]string
	stubOnePassword(t, &fakeOnePassword{resolveFn: func(_ context.Context, refs []string) (map[string]secret, error) {
		asked = append(asked, slices.Clone(refs))
		return map[string]secret{
			"op://W/a/f": {value: "a"}, "op://W/b/f": {value: "b"},
			"op://W/gone/f": {err: errors.New("the vault has no such item")},
		}, nil
	}})
	want := []string{"op://W/a/f", "op://W/b/f", "op://W/gone/f"}
	for _, op := range []string{agentOpWarm, agentOpRefresh, agentOpExport} {
		asked = nil
		resp := srv.handle(agentRequest{Op: op})
		if !resp.OK || resp.Failed != 1 || resp.ErrorCodes["GONE"] != codeOpFailed {
			t.Errorf("%s: ok = %v, failed = %d, codes = %v", op, resp.OK, resp.Failed, resp.ErrorCodes)
		}
		expect := want
		if op == agentOpExport {
			expect = []string{"op://W/gone/f"} // the others are held
		}
		if len(asked) != 1 || !slices.Equal(asked[0], expect) {
			t.Errorf("%s: asked %v, want one call with %v", op, asked, expect)
		}
	}
}

// After a failed call the client is dropped, after a good one it is kept.
func TestLoad_DropsTheClientAfterAFailure(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	fail := errNoAnswer
	drops := 0
	stubOnePassword(t, &fakeOnePassword{
		resolveFn: func(context.Context, []string) (map[string]secret, error) {
			return map[string]secret{"op://W/a/f": {value: "a"}}, fail
		},
		dropFn: func() { drops++ },
	})
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); resp.ErrorCodes["A"] != codeTimeout || drops != 1 {
		t.Errorf("codes = %v, %d drops", resp.ErrorCodes, drops)
	}
	fail = nil
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK || drops != 1 {
		t.Errorf("error = %q, %d drops", resp.Error, drops)
	}
}

// Nothing asks 1Password unless a request needs it.
func TestNoCallWithoutARequest(t *testing.T) {
	screen := lockPolicyStub(t)
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	srv.logOut = io.Discard
	srv.clearOn = clearPolicy{lock: true, sleep: true}
	if err := srv.startWatching(); err != nil {
		t.Fatal(err)
	}
	stubOnePassword(t, &fakeOnePassword{connectFn: func(context.Context) error {
		t.Error("1Password was asked")
		return errNoFake
	}})
	srv.values["op://W/a/f"] = cachedValue{value: "a", fetchedAt: time.Now()}
	for _, req := range []agentRequest{
		{Op: agentOpStatus}, {Op: agentOpGet, Name: "A"}, {Op: agentOpCancel}, {Op: agentOpRename, Name: "B", NewName: "C"},
		{Op: agentOpRemove, Name: "C"}, {Op: agentOpClear, Source: clearManual}, {Op: agentOpStop}, {Op: "frobnicate"},
	} {
		srv.handle(req)
		waitForCall(srv)
	}
	srv.evictExpired()
	srv.checkWatch()
	srv.checkSleep(false)
	screen.onEnd(errors.New("ended"))
	srv.checkWatch()
	waitForCall(srv)
}

const stuckHelperMode = "stuck-agent"

func init() {
	// Stands in for an agent whose 1Password never answers. It says in the
	// runtime directory when the call is out.
	testHelperModes[stuckHelperMode] = func() int {
		onePasswordClient = &fakeOnePassword{resolveFn: func(context.Context, []string) (map[string]secret, error) {
			if err := os.WriteFile(filepath.Join(os.Getenv("OPLOAD_RUNTIME_DIR"), "stuck"), nil, 0600); err != nil {
				return nil, err
			}
			select {}
		}}
		return exitCodeOf(run([]string{"agent", "run"}, os.Stdout, os.Stderr))
	}
}

// `stop` and SIGTERM end the process although a call never returns, whether its
// request was cancelled before or still waits. Socket and lock are free then.
func TestStuckAgent_Ends(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cancel, sigterm bool
	}{{"stop", false, false}, {"cancel, stop", true, false}, {"sigterm", false, true}, {"cancel, sigterm", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := agentStartRuntimeDir(t)
			writeTestProfile(t, "A=op://W/a/f")
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(self)
			cmd.Env = append(os.Environ(), "OPLOAD_TEST_HELPER="+stuckHelperMode)
			var log strings.Builder
			cmd.Stderr = &log
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			t.Cleanup(func() { cmd.Process.Kill() }) //nolint:errcheck // it has ended
			waitFor := func(name string) {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				for _, err := os.Stat(filepath.Join(dir, name)); err != nil; _, err = os.Stat(filepath.Join(dir, name)) {
					if time.Now().After(deadline) {
						t.Fatalf("no %s", name)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			waitFor(agentSockName)
			sock := filepath.Join(dir, agentSockName)
			var conn net.Conn
			promptly(t, "dial", func() bool {
				for conn, err = net.Dial("unix", sock); err != nil; conn, err = net.Dial("unix", sock) {
					time.Sleep(time.Millisecond)
				}
				return true
			})
			defer conn.Close()
			if _, err := io.WriteString(conn, `{"op":"warm"}`+"\n"); err != nil {
				t.Fatal(err)
			}
			waitFor("stuck")
			if tc.cancel {
				rawCall(t, sock, map[string]any{"op": "cancel"})
			}
			if tc.sigterm {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			} else {
				rawCall(t, sock, map[string]any{"op": "stop"})
			}
			select {
			case err := <-exited:
				if err != nil {
					t.Errorf("exit: %v, log %s", err, log.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("the agent still runs; log %s", log.String())
			}
			if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the socket is left: %v", err)
			}
			lock, err := lockWithin(filepath.Join(dir, agentLockName), 0)
			if err != nil {
				t.Fatalf("lock: %v", err)
			}
			lock.Close()
		})
	}
}

// A call that failed as a whole, for a reason opload does not know, is one
// failure in the audit log, and the other entries of the reply say where the
// batch stopped. In the status it is the last error of them all.
func TestLoad_AWholeCallFailsOnce(t *testing.T) {
	for _, op := range []string{agentOpWarm, agentOpRefresh, agentOpExport} {
		t.Run(op, func(t *testing.T) {
			srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
			stubOnePassword(t, &fakeOnePassword{connectFn: func(context.Context) error {
				return errors.New("1Password: no such account")
			}})
			resp := srv.handle(agentRequest{Op: op})
			if resp.OK || resp.Failed != 3 || resp.ErrorCode != codeOpFailed || !strings.Contains(resp.Error, "no such account") {
				t.Errorf("resp = %+v", resp)
			}
			if !strings.HasPrefix(resp.Errors["B"], "not fetched") {
				t.Errorf("errors = %v", resp.Errors)
			}
			if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["item"] != "A" {
				t.Errorf("audit rows = %v", rows)
			}
			if len(srv.lastErrors) != 3 {
				t.Errorf("last errors = %v", srv.lastErrors)
			}
		})
	}
}

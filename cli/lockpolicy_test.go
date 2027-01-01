package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const lockPolicyScreenText = "the screen is locked; unlock it and try again"

// lockPolicyRequests are the requests that return or fetch a value or run `op`.
var lockPolicyRequests = []string{"get", "export", "warm", "refresh", "vaults", "items", "fields", "add", "doctor"}

// lockPolicyScreen stands in for the screen and its watch.
type lockPolicyScreen struct {
	mu       sync.Mutex
	isLocked bool
	stateErr error  // what reading the state fails with
	openErr  error  // what registering fails with
	onQuery  func() // runs once, inside the next state query
	onLock   func()
	onEnd    func(error)
	opened   int
	closed   int
}

// lockPolicyStub replaces openLockWatch for the test.
func lockPolicyStub(t *testing.T) *lockPolicyScreen {
	t.Helper()
	f := &lockPolicyScreen{}
	old := openLockWatch
	openLockWatch = f.open
	t.Cleanup(func() { openLockWatch = old })
	return f
}

func (f *lockPolicyScreen) open(_ context.Context, onLock func(), onEnd func(error)) (*lockWatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened++
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.onLock, f.onEnd = onLock, onEnd
	return &lockWatch{locked: f.query, close: func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.closed++
	}}, nil
}

func (f *lockPolicyScreen) query() (bool, error) {
	f.mu.Lock()
	hook := f.onQuery
	f.onQuery = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isLocked, f.stateErr
}

func (f *lockPolicyScreen) set(change func(f *lockPolicyScreen)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *lockPolicyScreen) setLocked(locked bool) {
	f.set(func(f *lockPolicyScreen) { f.isLocked = locked })
}

// lockPolicyLog is a log that goroutines may share.
type lockPolicyLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockPolicyLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockPolicyLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// lockPolicyServer is a server that watches a stubbed screen, with a profile of
// three references. Every read answers "dummy-value" and is counted.
func lockPolicyServer(t *testing.T) (*agentServer, *lockPolicyScreen, *atomic.Int32) {
	t.Helper()
	screen := lockPolicyStub(t)
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
	srv.logOut = &lockPolicyLog{}
	srv.clearOn = clearPolicy{lock: true}
	if err := srv.startWatching(); err != nil {
		t.Fatal(err)
	}
	return srv, screen, lockPolicyCountOp(t, nil)
}

// lockPolicyCountOp makes every read run during, if set, and then succeed.
func lockPolicyCountOp(t *testing.T, during func()) *atomic.Int32 {
	t.Helper()
	calls := new(atomic.Int32)
	stubOp(t, func(...string) ([]byte, error) {
		calls.Add(1)
		if during != nil {
			during()
		}
		return []byte("dummy-value\n"), nil
	})
	return calls
}

// lockPolicyWarm fills the cache with the three values.
func lockPolicyWarm(t *testing.T, srv *agentServer) {
	t.Helper()
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK || resp.Warmed != 3 {
		t.Fatalf("setup: warm: ok = %v, error = %q", resp.OK, resp.Error)
	}
}

// lockPolicyWantRefused checks a refusal: the code, a text and no value.
func lockPolicyWantRefused(t *testing.T, what string, resp agentResponse, texts ...string) {
	t.Helper()
	if resp.OK || resp.ErrorCode != "locked" {
		t.Errorf("%s: ok = %v, code = %q, want locked", what, resp.OK, resp.ErrorCode)
	}
	for _, text := range texts {
		if !strings.Contains(resp.Error, text) {
			t.Errorf("%s: error = %q, want %q in it", what, resp.Error, text)
		}
	}
	data, err := json.Marshal(resp)
	if err != nil || strings.Contains(string(data), "dummy-value") {
		t.Errorf("%s: the reply holds a value (marshal error %v)", what, err)
	}
}

func lockPolicyWantHeld(t *testing.T, srv *agentServer, want int) {
	t.Helper()
	if values, _ := clearCounts(srv); values != want {
		t.Errorf("%d values held, want %d", values, want)
	}
}

func lockPolicyWantState(t *testing.T, srv *agentServer, want string) {
	t.Helper()
	if got := statusOf(t, srv)["lock_watch"]; got != want {
		t.Errorf("lock_watch = %v, want %s", got, want)
	}
}

func TestLockPolicy_LockedRefusesEveryRequest(t *testing.T) {
	srv, screen, calls := lockPolicyServer(t)
	lockPolicyWarm(t, srv)
	before := calls.Load()
	screen.setLocked(true)

	for _, op := range lockPolicyRequests {
		seen := len(auditRows(t))
		resp := srv.handle(agentRequest{Op: op, Name: "A", ClientPID: 7, ClientPPID: 6, ClientPName: "zsh"})
		lockPolicyWantRefused(t, op, resp)
		if resp.Error != lockPolicyScreenText {
			t.Errorf("%s: error = %q", op, resp.Error)
		}

		var refused []auditEntry
		for _, r := range auditRows(t)[seen:] {
			if r.Mode != "clear" { // the first refusal finds the missed lock
				refused = append(refused, r)
			}
		}
		mode, item := op, ""
		if op == "refresh" {
			mode = "reload"
		}
		if op == "get" {
			item = "A"
		}
		if len(refused) != 1 || refused[0].Mode != mode || refused[0].Error != "locked" || refused[0].Item != item ||
			refused[0].PID != 7 || refused[0].PPID != 6 || refused[0].PName != "zsh" || refused[0].Cached != nil {
			t.Errorf("%s: audit rows = %+v", op, refused)
		}
	}
	if got := calls.Load() - before; got != 0 {
		t.Errorf("%d op calls while locked", got)
	}
	lockPolicyWantHeld(t, srv, 0)

	profile := os.Getenv("OPLOAD_PROFILE")
	for _, req := range []agentRequest{
		{Op: agentOpStatus},
		{Op: agentOpClear, Source: clearManual},
		{Op: agentOpRename, Name: "A", NewName: "A2", Profile: profile},
		{Op: agentOpRemove, Name: "B", Profile: profile},
		{Op: agentOpStop},
	} {
		if resp := srv.handle(req); !resp.OK {
			t.Errorf("%s while locked: %q", req.Op, resp.Error)
		}
	}
	lockPolicyWantState(t, srv, "active") // the watch works; the screen is locked
}

func TestLockPolicy_RefusedNameIsAuditedOnlyWhenValid(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	screen.setLocked(true)
	srv.handle(agentRequest{Op: agentOpGet, Name: "LEAK-MARKER\n"})
	if rows := auditRows(t); len(rows) != 1 || rows[0].Item != "" || rows[0].Error != "locked" {
		t.Errorf("audit rows = %+v, want one without a name", rows)
	}
}

func TestLockPolicy_NotInPolicyIgnoresTheScreen(t *testing.T) {
	for _, policy := range []clearPolicy{{}, {sleep: true}} {
		t.Run(policy.String(), func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			srv.clearOn = policy
			screen.set(func(f *lockPolicyScreen) { f.isLocked, f.stateErr = true, errors.New("not to be asked") })
			if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); resp.Value != "dummy-value" {
				t.Errorf("get: error = %q", resp.Error)
			}
			srv.checkWatch()
			lockPolicyWantHeld(t, srv, 3)
			if screen.opened != 1 { // by the setup
				t.Errorf("registered %d times", screen.opened)
			}
		})
	}
}

func TestLockPolicy_LockEventForgets(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	lockPolicyWarm(t, srv)
	screen.setLocked(true)
	screen.onLock()
	lockPolicyWantHeld(t, srv, 0)
	if rows := clearRows(t); len(rows) != 1 || rows[0].Source != "screen_lock" || *rows[0].Cleared != 3 {
		t.Errorf("audit rows = %+v", rows)
	}
	if log := fmt.Sprint(srv.logOut); !strings.Contains(log, "cleared 3 cached values (screen_lock)\n") {
		t.Errorf("log = %q", log)
	}
}

// A watch that ended and one whose state cannot be read are the same doubt.
func TestLockPolicy_DeadWatchRefuses(t *testing.T) {
	broken := errors.New("notify gone")
	for name, breakIt := range map[string]func(srv *agentServer, f *lockPolicyScreen){
		"ended": func(_ *agentServer, f *lockPolicyScreen) { f.onEnd(broken) },
		"unreadable, seen by a request": func(srv *agentServer, f *lockPolicyScreen) {
			f.set(func(f *lockPolicyScreen) { f.stateErr = broken })
			srv.handle(agentRequest{Op: agentOpGet, Name: "A"})
		},
		"unreadable, seen by the minute check": func(srv *agentServer, f *lockPolicyScreen) {
			f.set(func(f *lockPolicyScreen) { f.stateErr = broken })
			srv.checkWatch()
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, screen, calls := lockPolicyServer(t)
			lockPolicyWarm(t, srv)
			before := calls.Load()
			breakIt(srv, screen)
			lockPolicyWantHeld(t, srv, 0)
			for range 2 {
				lockPolicyWantRefused(t, "get", srv.handle(agentRequest{Op: agentOpGet, Name: "A"}),
					"lock watch", "`opload agent stop`")
			}
			lockPolicyWantState(t, srv, "inactive")
			if got := calls.Load() - before; got != 0 {
				t.Errorf("%d op calls without a watch", got)
			}
			if log := fmt.Sprint(srv.logOut); strings.Count(log, "notify gone") != 1 {
				t.Errorf("log = %q, want the reason once", log)
			}
		})
	}
}

// The minute check of the real loop registers again after the watch died.
func TestLockPolicy_Recovery(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	screen.set(func(f *lockPolicyScreen) { f.openErr = errors.New("no registration") })
	screen.onEnd(errors.New("gone"))

	srv.checkWatch()
	srv.checkWatch()
	if screen.opened != 3 {
		t.Errorf("registered %d times, want a try at each check", screen.opened)
	}
	lockPolicyWantState(t, srv, "inactive")
	lockPolicyWantRefused(t, "still dead", srv.handle(agentRequest{Op: agentOpGet, Name: "A"}), "lock watch")

	// registers, but the state cannot be read: no recovery
	closed := screen.closed
	screen.set(func(f *lockPolicyScreen) { f.openErr, f.stateErr = nil, errors.New("unreadable") })
	srv.checkWatch()
	lockPolicyWantState(t, srv, "inactive")
	if screen.closed != closed+1 {
		t.Error("the unreadable watch stays open")
	}

	screen.set(func(f *lockPolicyScreen) { f.stateErr, f.isLocked = nil, true })
	srv.checkWatch()
	lockPolicyWantState(t, srv, "active")
	lockPolicyWantRefused(t, "locked", srv.handle(agentRequest{Op: agentOpGet, Name: "A"}), lockPolicyScreenText)

	screen.setLocked(false)
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); resp.Value != "dummy-value" {
		t.Errorf("get after the recovery: %q", resp.Error)
	}
	lockPolicyWantState(t, srv, "active")
}

func TestLockPolicy_RecoveryInTheRealDaemon(t *testing.T) {
	screen := lockPolicyStub(t)
	old := evictInterval
	evictInterval = 10 * time.Millisecond
	t.Cleanup(func() { evictInterval = old })
	lockPolicyCountOp(t, nil)
	t.Setenv("OPLOAD_CLEAR_ON", "lock")
	_, daemonErr := startTestDaemon(t)
	startConfigStopDaemon(t, daemonErr)

	screen.set(func(f *lockPolicyScreen) { f.openErr = errors.New("not yet") })
	screen.onEnd(errors.New("gone"))
	if resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "TOKEN"}, false); err == nil || resp.ErrorCode != "locked" {
		t.Errorf("get with a dead watch: err = %v", err)
	}
	screen.set(func(f *lockPolicyScreen) { f.openErr = nil })
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := agentCall(agentRequest{Op: agentOpStatus}, false)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Status.LockWatch == "active" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the watch never came back")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "TOKEN"}, false); err != nil || resp.Value != "dummy-value" {
		t.Errorf("get after the recovery: %v", err)
	}
}

func TestLockPolicy_MinuteCheckFindsMissedLock(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	lockPolicyWarm(t, srv)
	srv.checkWatch()
	lockPolicyWantHeld(t, srv, 3)
	screen.setLocked(true)
	srv.checkWatch()
	lockPolicyWantHeld(t, srv, 0)
}

// A lock while export waits for `op`, although the first value was cached.
func TestLockPolicy_LockDuringExport(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	lockPolicyWarm(t, srv)
	srv.mu.Lock()
	delete(srv.values, "op://W/b/f")
	srv.mu.Unlock()
	lockPolicyCountOp(t, func() {
		screen.setLocked(true)
		screen.onLock()
	})
	resp := srv.handle(agentRequest{Op: agentOpExport})
	lockPolicyWantRefused(t, "export", resp, lockPolicyScreenText)
	lockPolicyWantHeld(t, srv, 0)
}

// The lock and the unlock both happen inside the request's own check.
func TestLockPolicy_LockBetweenCheckAndFetch(t *testing.T) {
	srv, screen, calls := lockPolicyServer(t)
	screen.set(func(f *lockPolicyScreen) { f.onQuery = f.onLock })
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); resp.OK || resp.ErrorCode != "cleared" {
		t.Errorf("warm: ok = %v, code = %q, want cleared", resp.OK, resp.ErrorCode)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("%d op calls", got)
	}
	lockPolicyWantHeld(t, srv, 0)
}

// The lock came without an event: the state read after the first value stops
// the batch.
func TestLockPolicy_MissedLockStopsTheBatch(t *testing.T) {
	for _, op := range []string{agentOpWarm, agentOpRefresh, agentOpExport} {
		t.Run(op, func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			lockPolicyCountOp(t, func() { screen.setLocked(true) })
			calls := countResolves(t)
			resp := srv.handle(agentRequest{Op: op})
			lockPolicyWantRefused(t, op, resp, lockPolicyScreenText)
			if got := calls.Load(); got != 1 {
				t.Errorf("op calls = %d, want 1", got)
			}
			lockPolicyWantHeld(t, srv, 0)
			for _, name := range []string{"A", "B", "C"} {
				if resp.ErrorCodes[name] != "locked" {
					t.Errorf("code of %s = %q, want locked", name, resp.ErrorCodes[name])
				}
			}
			statusWantAbsent(t, statusEntry(t, srv, "A"), "last_error")
		})
	}
}

// A get that found its value just before the screen locked does not send it.
func TestLockPolicy_LockAfterTheCacheHit(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	lockPolicyWarm(t, srv)
	// the first query passes and locks the screen for the second one
	first := true
	query := srv.watch.reg.watch.locked
	srv.watch.reg.watch.locked = func() (bool, error) {
		locked, err := query()
		if first {
			first = false
			screen.setLocked(true)
		}
		return locked, err
	}
	lockPolicyWantRefused(t, "get", srv.handle(agentRequest{Op: agentOpGet, Name: "A"}), lockPolicyScreenText)
	lockPolicyWantHeld(t, srv, 0)
	if rows := getRows(auditRows(t), "A"); len(rows) != 1 || rows[0].Error != "locked" || rows[0].Cached != nil {
		t.Errorf("audit rows = %+v, want one refusal", rows)
	}
}

// A get whose own read ended behind a locked screen is audited like one that was
// refused up front, but its `op` call counts.
func TestLockPolicy_GetWithheldAfterTheReadIsAuditedAsLocked(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	lockPolicyCountOp(t, func() { screen.setLocked(true) })
	lockPolicyWantRefused(t, "get", srv.handle(agentRequest{Op: agentOpGet, Name: "A"}), lockPolicyScreenText)
	rows := getRows(auditRows(t), "A")
	if len(rows) != 1 || rows[0].Error != "locked" || rows[0].Cached == nil || *rows[0].Cached {
		t.Errorf("audit rows = %+v, want one op call with the error locked", rows)
	}
}

// A request passed its lock check and waits for its turn when the screen locks
// without an event. It must not call `op`, although nothing told it to stop.
func TestLockPolicy_QueuedBatchFindsTheMissedLock(t *testing.T) {
	for op, handler := range map[string]string{
		agentOpGet: "handleGet", agentOpWarm: "handleWarm", agentOpExport: "handleExport", agentOpRefresh: "handleRefresh",
	} {
		t.Run(op, func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			calls := countResolves(t)
			done, err := srv.takeTurn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var resp agentResponse
			var wg sync.WaitGroup
			wg.Go(func() { resp = srv.handle(agentRequest{Op: op, Name: "A"}) })
			clearWaitQueued(t, handler)
			screen.setLocked(true) // no onLock: the event is missed
			done()
			wg.Wait()

			lockPolicyWantRefused(t, op, resp, lockPolicyScreenText)
			if got := calls.Load(); got != 0 {
				t.Errorf("op calls = %d, want none", got)
			}
			if got := countUncached(auditRows(t)); got != 0 {
				t.Errorf("audited op calls = %d, want none", got)
			}
			lockPolicyWantHeld(t, srv, 0)
		})
	}
}

// The shutdown closes the watch. That is no reason to call the watch dead.
func TestLockPolicy_ShutdownIsNotADeadWatch(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh} {
		t.Run(op, func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			ctx, cancel := context.WithCancel(context.Background())
			srv.ctx = ctx
			closed := errors.New("the watch is closed")
			lockPolicyCountOp(t, func() {
				cancel()
				screen.set(func(f *lockPolicyScreen) { f.stateErr = closed })
			})
			for _, when := range []string{"in flight", "after the shutdown"} {
				resp := srv.handle(agentRequest{Op: op, Name: "A"})
				if resp.OK || resp.ErrorCode != "op_failed" || resp.Value != "" || len(resp.Values) != 0 {
					t.Errorf("%s: ok = %v, code = %q, want op_failed and no value", when, resp.OK, resp.ErrorCode)
				}
				if strings.Contains(resp.Error, "lock watch") {
					t.Errorf("%s: error = %q", when, resp.Error)
				}
			}
			screen.onEnd(closed)
			if log := fmt.Sprint(srv.logOut); strings.Contains(log, "lock watch") {
				t.Errorf("log = %q", log)
			}
		})
	}
}

// The same for a clear: the context is taken before the cache is looked at.
func TestLockPolicy_ClearAfterTheCacheHit(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value"})
	srv.handle(agentRequest{Op: agentOpWarm})
	// handleGet's lookup reads the clock: clear right after it found the value
	ctx := srv.batchContext()
	old := nowFunc
	t.Cleanup(func() { nowFunc = old })
	var once sync.Once
	nowFunc = func() time.Time {
		once.Do(func() { srv.clearAll() })
		return old()
	}
	resp := srv.handleGet(ctx, agentRequest{Op: agentOpGet, Name: "A"})
	if resp.OK || resp.ErrorCode != "cleared" || resp.Value != "" {
		t.Errorf("get: ok = %v, code = %q, want cleared", resp.OK, resp.ErrorCode)
	}
}

// A clear after the shutdown leaves the shutdown as the cause; no value leaves
// the agent either way.
func TestLockPolicy_ShutdownThenClearSendsNoValue(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpExport} {
		t.Run(op, func(t *testing.T) {
			srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
			srv.logOut = io.Discard
			ctx, cancel := context.WithCancel(context.Background())
			srv.ctx = ctx
			calls := 0
			stubOp(t, func(...string) ([]byte, error) {
				calls++
				if calls == 2 {
					cancel()
					srv.clearAll()
				}
				return []byte("dummy-value\n"), nil
			})
			resp := srv.handle(agentRequest{Op: op, Name: "A"})
			if resp.OK || resp.Value != "" || len(resp.Values) != 0 || resp.ErrorCode != "op_failed" {
				t.Errorf("ok = %v, code = %q, want op_failed and no value", resp.OK, resp.ErrorCode)
			}
		})
	}
}

// status shows the last known state; it does not wait for a state query.
func TestLockPolicy_StatusDoesNotWaitForTheWatch(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	screen.set(func(f *lockPolicyScreen) {
		f.onQuery = func() { close(entered); <-release }
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handle(agentRequest{Op: agentOpWarm})
	}()
	<-entered
	begin := time.Now()
	lockPolicyWantState(t, srv, "active")
	if took := time.Since(begin); took > time.Second {
		t.Errorf("status took %s", took)
	}
	close(release)
	<-done
}

// lockPolicyUnavailable are the policies this system cannot honour.
var lockPolicyUnavailable = []struct {
	policy, want string
	setup        func(t *testing.T, f *lockPolicyScreen)
}{
	{"lock", "screen lock", func(_ *testing.T, f *lockPolicyScreen) { f.openErr = errors.New("no registration") }},
	{"lock,sleep", "screen lock", func(_ *testing.T, f *lockPolicyScreen) { f.stateErr = errors.New("unreadable") }},
}

func TestLockPolicy_StartRefusedWhenItCannotBeHonoured(t *testing.T) {
	for _, tc := range lockPolicyUnavailable {
		t.Run(tc.policy, func(t *testing.T) {
			keepEnv(t)
			tc.setup(t, lockPolicyStub(t))
			runDir := t.TempDir()
			t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
			t.Setenv("OPLOAD_CLEAR_ON", tc.policy)

			_, err := validateAgentStart()
			startConfigCheckError(t, err, "lock_watch_unavailable", "OPLOAD_CLEAR_ON")
			for _, text := range []string{tc.want, "`opload config set OPLOAD_CLEAR_ON off`"} {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("err = %v, want %q in it", err, text)
				}
			}
			startConfigCheckError(t, runAgentDaemon(io.Discard), "lock_watch_unavailable", tc.want)
			if entries, err := os.ReadDir(runDir); err != nil || len(entries) != 0 {
				t.Errorf("runtime dir holds %v (%v), want nothing", entries, err)
			}
		})
	}
}

// The check passes and the daemon's own registration fails: still no socket.
func TestLockPolicy_DaemonWatchFailsBeforeTheSocket(t *testing.T) {
	keepEnv(t)
	runDir := filepath.Join(t.TempDir(), "rt") // created private by the daemon
	t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
	t.Setenv("OPLOAD_CLEAR_ON", "lock")
	screen := lockPolicyStub(t)
	openLockWatch = func(ctx context.Context, onLock func(), onEnd func(error)) (*lockWatch, error) {
		if screen.opened == 1 {
			if screen.closed != 1 {
				t.Error("the check left its watch open")
			}
			if _, err := os.Lstat(filepath.Join(runDir, agentSockName)); err == nil {
				t.Error("the socket exists before the watch")
			}
			return nil, errors.New("no registration")
		}
		return screen.open(ctx, onLock, onEnd)
	}
	startConfigCheckError(t, runAgentDaemon(io.Discard), "lock_watch_unavailable", "screen lock")
	if _, err := os.Lstat(filepath.Join(runDir, agentSockName)); err == nil {
		t.Error("the socket exists")
	}
}

func TestLockPolicy_ErrorCode(t *testing.T) {
	if !abortsBatch(batchStoppedErr("A", &lockedError{lockWatchDeadText})) {
		t.Error("a refusal does not stop a batch")
	}
	for _, err := range []error{errLocked, &lockedError{lockWatchDeadText}, errors.Join(errCleared, errLocked)} {
		if got := errorCodeOf(err); got != "locked" {
			t.Errorf("%v: code = %q", err, got)
		}
	}
}

// sleepClock is a settable sleptTotal.
type sleepClock struct{ total atomic.Int64 }

func (c *sleepClock) sleep(d time.Duration) { c.total.Add(int64(d)) }

// sleepServer has the policy sleep, one entry and op answering with the number
// of the read.
func sleepServer(t *testing.T) (*agentServer, *sleepClock) {
	t.Helper()
	clock := &sleepClock{}
	clock.sleep(time.Hour)
	old := sleptTotal
	sleptTotal = func() time.Duration { return time.Duration(clock.total.Load()) }
	t.Cleanup(func() { sleptTotal = old })
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	srv.clearOn = clearPolicy{sleep: true}
	var reads atomic.Int32
	stubOp(t, func(...string) ([]byte, error) { return fmt.Appendf(nil, "read-%d\n", reads.Add(1)), nil })
	return srv, clock
}

func sleepWantGet(t *testing.T, srv *agentServer, want string) {
	t.Helper()
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); resp.Value != want {
		t.Errorf("get: ok = %v, error = %q, want the value of %s", resp.OK, resp.Error, want)
	}
}

func TestSleep_DropsBeforeTheNextRequest(t *testing.T) {
	srv, clock := sleepServer(t)
	sleepWantGet(t, srv, "read-1")
	clock.sleep(time.Millisecond) // the two clocks are not read at the same instant
	sleepWantGet(t, srv, "read-1")
	if rows := clearRows(t); len(rows) != 0 {
		t.Errorf("cleared without a sleep: %+v", rows)
	}
	clock.sleep(time.Minute)
	statusWantAbsent(t, statusEntry(t, srv, "A"), "cached_at")
	sleepWantGet(t, srv, "read-2")
	sleepWantGet(t, srv, "read-2")
	if rows := clearRows(t); len(rows) != 1 || rows[0].Source != "sleep" || *rows[0].Cleared != 1 {
		t.Errorf("audit rows = %+v", rows)
	}
}

// Many short sleeps add up.
func TestSleep_ShortSleepsAddUp(t *testing.T) {
	srv, clock := sleepServer(t)
	sleepWantGet(t, srv, "read-1")
	for range 4 {
		clock.sleep(400 * time.Millisecond)
		srv.handle(agentRequest{Op: agentOpStatus})
	}
	lockPolicyWantHeld(t, srv, 0)
}

// A clock that could not be read makes the total fall, below zero even.
func TestSleep_FallingTotalForgets(t *testing.T) {
	srv, clock := sleepServer(t)
	sleepWantGet(t, srv, "read-1")
	clock.sleep(-time.Minute)
	sleepWantGet(t, srv, "read-2")
	clock.sleep(-2 * time.Hour)
	sleepWantGet(t, srv, "read-3")
	sleepWantGet(t, srv, "read-4") // below zero says nothing about a sleep
}

func TestSleep_NotInPolicyKeepsValues(t *testing.T) {
	srv, clock := sleepServer(t)
	srv.clearOn = clearPolicy{}
	sleepWantGet(t, srv, "read-1")
	clock.sleep(time.Minute)
	sleepWantGet(t, srv, "read-1")
}

// The computer sleeps while `op` waits for an approval. What was read before or
// during that must not be served after waking.
func TestSleep_DuringARequest(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh, agentOpVaults} {
		for _, policy := range []clearPolicy{{sleep: true}, {}} {
			t.Run(op+" "+policy.String(), func(t *testing.T) {
				srv, clock := sleepServer(t)
				srv.clearOn = policy
				held := 0
				if op == agentOpRefresh {
					sleepWantGet(t, srv, "read-1")
					held = 1
				}
				stubOp(t, func(args ...string) ([]byte, error) {
					clock.sleep(time.Minute)
					if args[0] == "vault" {
						return []byte(pickerVaultsJSON), nil
					}
					return []byte("dummy-value\n"), nil
				})
				resp := srv.handle(agentRequest{Op: op, Name: "A"})
				if !policy.sleep {
					if !resp.OK || len(clearRows(t)) != 0 {
						t.Errorf("ok = %v, error = %q", resp.OK, resp.Error)
					}
					return
				}
				if resp.OK || resp.ErrorCode != "cleared" || resp.Value != "" || len(resp.Values) != 0 || resp.Vaults != nil {
					t.Errorf("ok = %v, code = %q, want cleared and no value", resp.OK, resp.ErrorCode)
				}
				lockPolicyWantHeld(t, srv, 0)
				rows := clearRows(t)
				// What the request itself had read was never held.
				if len(rows) != held || (held > 0 && (rows[0].Source != "sleep" || *rows[0].Cleared != held)) {
					t.Errorf("audit rows = %+v, want one for what was held before", rows)
				}
			})
		}
	}
}

// The values are forgotten after waking although nobody asks for anything.
func TestSleep_IdleValuesAreForgotten(t *testing.T) {
	srv, clock := sleepServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	srv.ctx = ctx
	sleepWantGet(t, srv, "read-1")
	old := evictInterval
	evictInterval = time.Millisecond
	done := make(chan struct{})
	go func() { defer close(done); srv.evictLoop() }()
	defer func() { cancel(); <-done; evictInterval = old }()

	time.Sleep(20 * time.Millisecond)
	lockPolicyWantHeld(t, srv, 1) // no sleep yet
	clock.sleep(time.Minute)
	addSecretWaitFor(t, func() bool { values, _ := clearCounts(srv); return values == 0 })
	addSecretWaitFor(t, func() bool { return len(clearRows(t)) == 1 })
	time.Sleep(20 * time.Millisecond)
	if rows := clearRows(t); len(rows) != 1 || rows[0].Source != "sleep" {
		t.Errorf("audit rows = %+v, want one", rows)
	}
}

// A process that is stopped between the two clock reads sees a difference that
// is gone at the next look. That is no sleep.
func TestSleep_PauseBetweenTheClocksIsNoSleep(t *testing.T) {
	srv, _ := sleepServer(t)
	sleepWantGet(t, srv, "read-1")
	steady, looks := sleptTotal, 0
	sleptTotal = func() time.Duration {
		looks++
		if looks == 1 {
			return steady() + time.Minute
		}
		return steady()
	}
	sleepWantGet(t, srv, "read-1")
}

func TestSleep_ConcurrentRequestsWaitForTheClear(t *testing.T) {
	srv, clock := sleepServer(t)
	sleepWantGet(t, srv, "read-1")
	started, release := make(chan struct{}), make(chan struct{})
	drop := srv.dropForSleep
	srv.dropForSleep = func() {
		close(started) // a second clear would panic
		<-release
		drop()
	}
	clock.sleep(time.Minute)

	replies := make(chan agentResponse, 2)
	get := func() { replies <- srv.handle(agentRequest{Op: agentOpGet, Name: "A"}) }
	go get()
	<-started
	go get()
	select {
	case resp := <-replies:
		t.Errorf("answered while the clear was held: ok = %v, value of %q", resp.OK, resp.Value)
		replies <- resp
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for range 2 {
		if resp := <-replies; !resp.OK || resp.Value != "read-2" {
			t.Errorf("ok = %v, error = %q, value of %q, want read-2", resp.OK, resp.Error, resp.Value)
		}
	}
}

// Between the answer to stop and the end of the accept loop a stopping agent
// must not look like a running one.
func TestStopping_LaterRequestGetsNoReply(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	exchange := func(line string) string {
		t.Helper()
		client, server := net.Pipe()
		defer client.Close()
		go srv.handleConn(server)
		if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(client, line+"\n"); err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(client)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := exchange(`{"op":"stop"}`); !strings.HasPrefix(got, `{"ok":true`) {
		t.Fatalf("stop: %q", got)
	}
	for _, line := range []string{`{"op":"status"}`, `{"op":`, `{"op":"stop"}`} {
		if got := exchange(line); got != "" {
			t.Errorf("%s after stop: %q, want no bytes", line, got)
		}
	}
}

// withheldLateServer is lockPolicyServer with the values loaded, or not, and
// strike as a lock or a clear.
func withheldLateServer(t *testing.T, code string, loaded bool) (srv *agentServer, strike func()) {
	t.Helper()
	srv, screen, _ := lockPolicyServer(t)
	if loaded {
		lockPolicyWarm(t, srv)
	}
	return srv, func() {
		if code == "locked" {
			screen.setLocked(true)
			screen.onLock()
		} else {
			srv.handle(agentRequest{Op: agentOpClear, Source: clearManual})
		}
	}
}

// withheldLateCheck sends op and wants the failure code instead of values, and a
// last audit row of the request that takes back the ones before it.
func withheldLateCheck(t *testing.T, srv *agentServer, op, code string) {
	t.Helper()
	reply := wireCall(t, srv, fmt.Sprintf(`{"op":%q,"name":"A","client_pid":7}`, op))
	if reply["ok"] != false || reply["error_code"] != code {
		t.Errorf("ok = %v, code = %v, want %s", reply["ok"], reply["error_code"], code)
	}
	statusWantAbsent(t, reply, "value", "values")
	lockPolicyWantHeld(t, srv, 0)

	var rows []auditEntry
	for _, r := range auditRows(t) {
		if r.Mode == op {
			rows = append(rows, r)
		}
	}
	served := map[string]int{agentOpGet: 1, agentOpExport: 3}[op]
	if len(rows) != served+1 {
		t.Fatalf("audit rows = %+v, want %d and one more", rows, served)
	}
	item := ""
	if op == agentOpGet {
		item = "A"
	}
	if last := rows[served]; last.Error != code || last.Cached != nil || last.Item != item || last.PID != 7 {
		t.Errorf("last audit row = %+v, want the error %s", last, code)
	}
}

// A lock or a clear while the audit rows of a reply are written.
func TestWithheldLate_DuringTheAudit(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpExport} {
		for _, code := range []string{"locked", "cleared"} {
			for _, loaded := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s loaded=%v", op, code, loaded), func(t *testing.T) {
					srv, strike := withheldLateServer(t, code, loaded)
					struck := false
					doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
						if e, ok := v.(auditEntry); ok && e.Mode == op && !struck {
							struck = true
							strike()
						}
						return json.Marshal(v)
					})
					withheldLateCheck(t, srv, op, code)
				})
			}
		}
	}
}

// The same while the reply is encoded. The encoded values are overwritten too.
func TestWithheldLate_DuringTheEncoding(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpExport} {
		for _, code := range []string{"locked", "cleared"} {
			t.Run(op+" "+code, func(t *testing.T) {
				srv, strike := withheldLateServer(t, code, true)
				var first []byte
				old := marshalReply
				t.Cleanup(func() { marshalReply = old })
				marshalReply = func(v any) ([]byte, error) {
					data, err := json.Marshal(v)
					if first == nil {
						first = data
						strike()
					}
					return data, err
				}
				withheldLateCheck(t, srv, op, code)
				if left := len(first) - bytes.Count(first, []byte{0}); left != 0 {
					t.Errorf("%d bytes of the withheld reply are left", left)
				}
			})
		}
	}
}

// What an export could not resolve is reported with a late failure as well.
func TestWithheldLate_ExportKeepsTheOtherFailures(t *testing.T) {
	srv, strike := withheldLateServer(t, "cleared", false)
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value", "op://W/b/f": "dummy-value"})
	struck := false
	doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
		if e, ok := v.(auditEntry); ok && e.Mode == agentOpExport && e.Error == "" && !struck {
			struck = true
			strike()
		}
		return json.Marshal(v)
	})
	reply := wireCall(t, srv, `{"op":"export"}`)
	codes, _ := reply["error_codes"].(map[string]any)
	if reply["error_code"] != "cleared" || reply["failed"] != float64(1) || codes["C"] != "op_failed" {
		t.Errorf("code = %v, failed = %v, codes = %v", reply["error_code"], reply["failed"], codes)
	}
	statusWantAbsent(t, reply, "values")
}

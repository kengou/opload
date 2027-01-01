package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const doctorAgentRequest = `{"op":"doctor"}`

var doctorAgentIDs = []string{
	"app_library", "account", "op_session", "entitlement", "settings", "profile",
	"runtime_dir", "audit_dir", "audit_write", "lock_watch", "code_signing",
}

// doctorAgentOp stubs everything outside the test that a check could reach:
// 1Password, whose session check lists the vaults, the files of its app, an
// account to sign in with, and what only the terminal command may touch.
func doctorAgentOp(t *testing.T, vaults func(ctx context.Context) ([]byte, error)) *pickerCalls {
	t.Helper()
	calls := &pickerCalls{}
	stubOpCtx(t, func(ctx context.Context, args ...string) ([]byte, error) {
		calls.mu.Lock()
		calls.args = append(calls.args, slices.Clone(args))
		calls.mu.Unlock()
		if vaults == nil {
			return []byte(pickerVaultsJSON), nil
		}
		return vaults(ctx)
	})
	t.Setenv("HOME", t.TempDir())
	t.Setenv(keyAccount, "work")
	lib := filepath.Join(t.TempDir(), "lib.dylib")
	if err := os.WriteFile(lib, nil, 0600); err != nil {
		t.Fatal(err)
	}
	old := libraryPaths
	libraryPaths = func() []string { return []string{lib} }
	t.Cleanup(func() { libraryPaths = old })
	stubPathsUserTempDir(t, func() (string, error) {
		t.Error("the agent runs getconf")
		return "", errors.New("must not run")
	})
	doctorAgentFailedWrites(t, 0)
	return calls
}

// doctorAgentFailedWrites sets the count of failed audit writes for the test.
func doctorAgentFailedWrites(t *testing.T, n int64) {
	t.Helper()
	old := auditWriteFailures.Load()
	auditWriteFailures.Store(n)
	t.Cleanup(func() { auditWriteFailures.Store(old) })
}

// doctorAgentChecks returns the checks of a reply by id, after comparing the ids
// and their order.
func doctorAgentChecks(t *testing.T, reply map[string]any) map[string]doctorCheck {
	t.Helper()
	var ids []string
	checks := map[string]doctorCheck{}
	for _, c := range pickerList(t, reply, "checks") {
		id, _ := c["id"].(string)
		status, _ := c["status"].(string)
		detail, _ := c["detail"].(string)
		if len(c) != 3 || detail == "" || !slices.Contains([]string{"ok", "warn", "fail"}, status) {
			t.Errorf("check = %v", c)
		}
		ids = append(ids, id)
		checks[id] = doctorCheck{id, status, detail}
	}
	if !slices.Equal(ids, doctorAgentIDs) {
		t.Errorf("ids = %v, want %v", ids, doctorAgentIDs)
	}
	return checks
}

func doctorAgentWant(t *testing.T, c doctorCheck, status string, texts ...string) {
	t.Helper()
	if c.Status != status {
		t.Errorf("[%s] %s: %s, want %s", c.Status, c.ID, c.Detail, status)
	}
	for _, text := range texts {
		if !strings.Contains(c.Detail, text) {
			t.Errorf("%s: %q, want %q in it", c.ID, c.Detail, text)
		}
	}
}

func TestDoctorAgent_AllGood(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f")
	checkAgentSettings(t, "")
	calls := doctorAgentOp(t, nil)
	reply := wireCall(t, srv, doctorAgentRequest)
	checks := doctorAgentChecks(t, reply)
	for id, texts := range map[string][]string{
		"app_library": {"lib.dylib"},
		"account":     {"set"},
		"op_session":  {"signed in"},
		"settings":    {settingsFileName},
		"profile":     {os.Getenv("OPLOAD_PROFILE"), "2 entries"},
		"runtime_dir": {os.Getenv("OPLOAD_RUNTIME_DIR")},
		"audit_dir":   {os.Getenv("OPLOAD_AUDIT_LOG"), "writable"},
		"audit_write": nil,
		"lock_watch":  nil,
	} {
		doctorAgentWant(t, checks[id], "ok", texts...)
	}
	want := [][]string{{"vault", "list"}}
	if got := calls.all(); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("op calls = %q, want %q", got, want)
	}
	statusWantAbsent(t, reply, "vaults", "items", "fields", "status", "error")
}

func TestDoctorAgent_Profile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct{ name, path, status, text string }{
		{"good", write("good.env", "X=op://W/x/f\nY=op://W/y/f\nZ=op://W/z/f\n"), "ok", "3 entries"},
		{"missing", filepath.Join(dir, "none.env"), "warn", "missing"},
		{"empty", write("empty.env", "# nothing\n"), "fail", "no entries"},
		{"malformed", write("bad.env", "X=op://W/x/f\nLEAK-MARKER\n"), "fail", "line 2"},
		{"no reference", write("value.env", "X=LEAK-MARKER\n"), "fail", "line 1"},
		{"short reference", write("short.env", `X="op://a\"b/LEAK-MARKER"`), "fail", "line 1: secret ref must have"},
		{"one-time password", write("otp.env", "X=op://W/LEAK-MARKER/f?attribute=otp\n"), "fail", "one-time-password reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := pickerServer(t, "OWN=op://W/own/f")
			doctorAgentOp(t, nil)
			reply := wireCall(t, srv, pickerRequest(t, map[string]string{"op": "doctor", "profile": tc.path}))
			c := doctorAgentChecks(t, reply)["profile"]
			doctorAgentWant(t, c, tc.status, tc.path, tc.text)
			if strings.Contains(c.Detail, os.Getenv("OPLOAD_PROFILE")) {
				t.Errorf("the detail names the agent's own profile: %s", c.Detail)
			}
			pickerWantNoLeak(t, tc.name, reply, log)
		})
	}
}

// The reference of a parse error is cut also when the path looks like one.
func TestDoctorAgent_ProfilePathWithQuote(t *testing.T) {
	path := filepath.Join(t.TempDir(), `secret ref "x`)
	if err := os.WriteFile(path, []byte("X=op://W/LEAK-MARKER\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv, log := pickerServer(t)
	doctorAgentOp(t, nil)
	reply := wireCall(t, srv, pickerRequest(t, map[string]string{"op": "doctor", "profile": path}))
	doctorAgentWant(t, doctorAgentChecks(t, reply)["profile"], "fail", path+": line 1: secret ref must have")
	pickerWantNoLeak(t, "path", reply, log)
}

// A profile that would block the reader holds up neither the reply nor a stop.
func TestDoctorAgent_FIFOProfile(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	doctorAgentOp(t, nil)
	sock, daemonErr := startTestDaemon(t)
	replies := make(chan map[string]any, 1)
	go func() { replies <- rawCall(t, sock, map[string]any{"op": "doctor", "profile": fifo}) }()
	select {
	case reply := <-replies:
		doctorAgentWant(t, doctorAgentChecks(t, reply)["profile"], "fail", fifo, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Error("no reply within 5s")
	}
	if reply := rawCall(t, sock, map[string]any{"op": "stop"}); reply["ok"] != true {
		t.Errorf("stop: %v", reply["error"])
	}
	select {
	case err := <-daemonErr:
		if err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("the agent still runs 3s after stop")
		// let the blocked reader go, so that the test leaves nothing behind
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		<-daemonErr //nolint:errcheck // the test has failed already
	}
}

// `doctor` has no vault, so one that was sent is neither checked nor logged.
func TestDoctorAgent_SentVaultIsNotLogged(t *testing.T) {
	srv, _ := pickerServer(t)
	doctorAgentOp(t, nil)
	doctorAgentChecks(t, wireCall(t, srv, `{"op":"doctor","vault":"SENT-BYTES"}`))
	if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["vault"] != nil {
		t.Errorf("audit rows = %v", rows)
	}
}

func TestCheckCodeSigning_ObeysItsContext(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if status, detail := checkCodeSigning(ctx); status != statusWarn || detail != "codesign check failed: timed out" {
		t.Errorf("[%s] %s", status, detail)
	}
}

func TestDoctorAgent_RelativeProfileIsRefused(t *testing.T) {
	srv, _ := pickerServer(t)
	calls := doctorAgentOp(t, nil)
	reply := wireCall(t, srv, `{"op":"doctor","profile":"SENT-BYTES/p.env","vault":"SENT-BYTES"}`)
	pickerWantCode(t, "reply", reply, "bad_request")
	statusWantAbsent(t, reply, "checks")
	if n := len(calls.all()); n != 0 {
		t.Errorf("%d op calls", n)
	}
	rows := pickerAuditRows(t)
	if len(rows) != 1 || rows[0]["mode"] != "doctor" || rows[0]["error"] != "bad_request" ||
		strings.Contains(pickerAuditLog(t), "SENT-BYTES") {
		t.Errorf("audit rows = %v", rows)
	}
}

func TestDoctorAgent_AuditWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	srv, _ := pickerServer(t)
	doctorAgentOp(t, nil)
	dir := os.Getenv("OPLOAD_AUDIT_LOG")
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Error(err)
		}
	})
	for range 2 {
		wireCall(t, srv, pickerVaults)
	}
	checks := doctorAgentChecks(t, wireCall(t, srv, doctorAgentRequest))
	doctorAgentWant(t, checks["audit_write"], "fail", "2 ")
	doctorAgentWant(t, checks["audit_dir"], "fail", dir)
}

func TestDoctorAgent_EveryFailedAuditWriteCounts(t *testing.T) {
	doctorAgentFailedWrites(t, 0)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	blocked := t.TempDir()
	stubNow(t, goldenTime)
	if err := os.Mkdir(filepath.Join(blocked, "access-2026-01-02.log"), 0700); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct{ name, dir, home, log string }{
		{"no directory", "", "", "warn: audit log dir: "},
		{"mkdir", filepath.Join(file, "sub"), "/h", "warn: audit log mkdir: "},
		{"open", blocked, "/h", "warn: audit log open: "},
	} {
		t.Setenv("OPLOAD_AUDIT_LOG", tc.dir)
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("HOME", tc.home)
		var log strings.Builder
		writeAuditEntry(auditEntry{Mode: "get", Trace: traceTraced}, &log)
		if got := auditWriteFailures.Load(); got != int64(i+1) || !strings.HasPrefix(log.String(), tc.log) {
			t.Errorf("%s: %d failures, log = %q", tc.name, got, log.String())
		}
	}
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeAuditEntry(auditEntry{Mode: "get", Trace: traceTraced}, io.Discard)
	if got := auditWriteFailures.Load(); got != 3 {
		t.Errorf("a good write changed the count to %d", got)
	}
}

func doctorAgentMarshalAudit(t *testing.T, fn func(any) ([]byte, error)) {
	t.Helper()
	old := marshalAudit
	marshalAudit = fn
	t.Cleanup(func() { marshalAudit = old })
}

func TestDoctorAgent_FailedAuditMarshalCounts(t *testing.T) {
	doctorAgentFailedWrites(t, 0)
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	doctorAgentMarshalAudit(t, func(any) ([]byte, error) { return nil, errors.New("no JSON") })
	var log strings.Builder
	writeAuditEntry(auditEntry{Mode: "get", Trace: traceTraced}, &log)
	if got := auditWriteFailures.Load(); got != 1 || !strings.HasPrefix(log.String(), "warn: audit log marshal: ") {
		t.Errorf("%d failures, log = %q", got, log.String())
	}
}

// The log cannot grow any more once it is open.
func TestDoctorAgent_FailedAuditWriteCounts(t *testing.T) {
	doctorAgentFailedWrites(t, 0)
	stubNow(t, goldenTime)
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ) // the write then fails with EFBIG
	defer signal.Reset(syscall.SIGXFSZ)
	setLimit := func(limit syscall.Rlimit) {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Error(err)
		}
	}
	defer setLimit(limit)
	doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
		setLimit(syscall.Rlimit{Cur: 0, Max: limit.Max})
		return json.Marshal(v)
	})
	var log strings.Builder
	writeAuditEntry(auditEntry{Mode: "get", Trace: traceTraced}, &log)
	setLimit(limit)
	if got := auditWriteFailures.Load(); got != 1 || !strings.HasPrefix(log.String(), "warn: audit log write: ") {
		t.Errorf("%d failures, log = %q", got, log.String())
	}
}

func TestDoctorAgent_LockWatch(t *testing.T) {
	doctor := func(srv *agentServer) doctorCheck {
		return doctorAgentChecks(t, wireCall(t, srv, doctorAgentRequest))["lock_watch"]
	}
	srv, _, _ := lockPolicyServer(t)
	doctorAgentOp(t, nil)
	doctorAgentWant(t, doctor(srv), "ok",
		"registered for the screen-lock signal; repeat the lock test in docs/development.md after a macOS update")

	for _, policy := range []clearPolicy{{}, {sleep: true}} {
		srv, _ := pickerServer(t)
		srv.watch.setStatus(lockWatchInactive)
		srv.clearOn = policy
		doctorAgentWant(t, doctor(srv), "ok", "not in use")
	}
}

func TestDoctorAgent_Settings(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		mode          os.FileMode // 0: no file
		status        string
		texts         []string
	}{
		{"missing", "", 0, "ok", []string{"not created"}},
		{"good", "OPLOAD_CACHE_TTL=1h\n", 0600, "ok", nil},
		{"unknown keys", "OPLOAD_NEW=LEAK-MARKER\nOTHER=LEAK-MARKER\n", 0600, "warn", []string{"OPLOAD_NEW, OTHER"}},
		{"bad value", "# c\nOPLOAD_CACHE_TTL=LEAK-MARKER\n", 0600, "fail", []string{"line 2", "OPLOAD_CACHE_TTL"}},
		{"bad line", "LEAK-MARKER\n", 0600, "fail", []string{"line 1"}},
		{"loose", "OPLOAD_CACHE_TTL=1h\n", 0666, "fail", []string{"chmod 600"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := pickerServer(t)
			checkAgentSettings(t, tc.content)
			path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opload", settingsFileName)
			var err error
			if tc.mode == 0 {
				err = os.Remove(path)
			} else {
				err = os.Chmod(path, tc.mode)
			}
			if err != nil {
				t.Fatal(err)
			}
			doctorAgentOp(t, nil)
			reply := wireCall(t, srv, doctorAgentRequest)
			doctorAgentWant(t, doctorAgentChecks(t, reply)["settings"], tc.status, append(tc.texts, path)...)
			pickerWantNoLeak(t, tc.name, reply, log)
		})
	}
}

// The reply says why the session check failed in the agent's own words and
// nothing of what 1Password said: that can name an account or a vault. The agent
// log has its first line.
func TestDoctorAgent_SessionFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"not approved", errNotSignedIn, errNotSignedIn.Error()},
		{"timeout", errNoAnswer, errNoAnswer.Error()},
		{"no app", errAppMissing, errAppMissing.Error()},
		{"no connection", errAppUnreachable, errAppUnreachable.Error()},
		{"no account", errNoAccount, errNoAccount.Error()},
		{"rate limit", errRateLimited, errRateLimited.Error()},
		{"other", errors.New("1Password: no vault LEAK-MARKER"), "1Password failed (see the agent log)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := pickerServer(t)
			doctorAgentOp(t, func(context.Context) ([]byte, error) { return nil, tc.err })
			reply := wireCall(t, srv, doctorAgentRequest)
			if c := doctorAgentChecks(t, reply)["op_session"]; c.Status != "fail" || c.Detail != tc.want {
				t.Errorf("[%s] %s, want [fail] %s", c.Status, c.Detail, tc.want)
			}
			if strings.Contains(fmt.Sprint(reply), leakMarker) || strings.Contains(pickerAuditLog(t), leakMarker) {
				t.Error("the reply or the audit log holds what 1Password said")
			}
			if want := "warn: doctor: " + pickerErrorText(tc.err) + "\n"; log.String() != want {
				t.Errorf("agent log = %q, want %q", log.String(), want)
			}
			// a failed check is no failed request
			if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["mode"] != "doctor" || rows[0]["error"] != nil {
				t.Errorf("audit rows = %v", rows)
			}
		})
	}
}

func TestDoctorAgent_NoValueInAnyDetail(t *testing.T) {
	srv, log := pickerServer(t, "A=op://W/a/f")
	checkAgentSettings(t, "OPLOAD_NEW=LEAK-MARKER\n")
	doctorAgentOp(t, func(context.Context) ([]byte, error) {
		return []byte(`[{"id":"LEAK-MARKER","name":"LEAK-MARKER"}]`), nil
	})
	for _, name := range []string{envServiceToken, envAccount, keyAccount} {
		t.Setenv(name, leakMarker)
	}
	reply := wireCall(t, srv, doctorAgentRequest)
	doctorAgentWant(t, doctorAgentChecks(t, reply)["op_session"], "ok")
	pickerWantNoLeak(t, "doctor", reply, log)
}

// doctorAgentBlock makes the session check wait until its context ends or release
// is closed.
func doctorAgentBlock(t *testing.T) (started, release chan struct{}) {
	t.Helper()
	started, release = make(chan struct{}, 1), make(chan struct{})
	doctorAgentOp(t, func(ctx context.Context) ([]byte, error) {
		started <- struct{}{}
		select {
		case <-release:
			return []byte("[]"), nil
		case <-ctx.Done():
			return nil, fmt.Errorf("op: %w", ctx.Err())
		}
	})
	return started, release
}

func TestDoctorAgent_FetchingNamesTheRequest(t *testing.T) {
	srv, _ := pickerServer(t)
	callerAgentStub(t, srv, callerAgentClaude)
	started, release := doctorAgentBlock(t)
	done := make(chan struct{})
	go func() { defer close(done); wireCall(t, srv, doctorAgentRequest) }()
	pickerStarted(t, started)
	fetching, _ := statusOf(t, srv)["fetching"].(map[string]any)
	if fetching["kind"] != "doctor" || fetching["actor"] != callerAgentClaude.Actor {
		t.Errorf("fetching = %v", fetching)
	}
	if len(srv.turn) != 1 {
		t.Error("1Password is asked without the turn")
	}
	close(release)
	<-done
	statusWantAbsent(t, statusOf(t, srv), "fetching")
	rows := auditRows(t)
	if len(rows) != 1 || rows[0].Mode != "doctor" || rows[0].Error != "" || rows[0].Cached != nil {
		t.Fatalf("audit rows = %+v", rows)
	}
	callerAgentWant(t, "doctor", rows[0], callerAgentClaude)
}

// No part of the checks is sent once a clear or a lock came between.
func TestDoctorAgent_WithheldReply(t *testing.T) {
	withheld := func(srv *agentServer, code string, opCalls int, calls *pickerCalls) {
		t.Helper()
		reply := wireCall(t, srv, doctorAgentRequest)
		pickerWantCode(t, code, reply, code)
		statusWantAbsent(t, reply, "checks")
		rows := pickerAuditRows(t)
		if last := rows[len(rows)-1]; last["mode"] != "doctor" || last["error"] != code {
			t.Errorf("audit row = %v, want %s", last, code)
		}
		if n := len(calls.all()); n != opCalls {
			t.Errorf("%s: %d op calls, want %d", code, n, opCalls)
		}
	}
	srv, screen, _ := lockPolicyServer(t)
	calls := doctorAgentOp(t, func(context.Context) ([]byte, error) { srv.clearAll(); return []byte("[]"), nil })
	withheld(srv, "cleared", 1, calls)
	waitForCall(srv)

	calls = doctorAgentOp(t, func(context.Context) ([]byte, error) { screen.setLocked(true); return []byte("[]"), nil })
	withheld(srv, "locked", 1, calls)
	calls = doctorAgentOp(t, nil)
	withheld(srv, "locked", 0, calls)
}

func TestDoctorAgent_StopEndsTheSessionCheck(t *testing.T) {
	started, _ := doctorAgentBlock(t)
	sock, daemonErr := startTestDaemon(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if reply := rawCall(t, sock, map[string]any{"op": "doctor"}); reply["ok"] != false || reply["checks"] != nil {
			t.Errorf("reply = %v", reply)
		}
	}()
	pickerStarted(t, started)
	if reply := rawCall(t, sock, map[string]any{"op": "stop"}); reply["ok"] != true {
		t.Errorf("stop: %v", reply["error"])
	}
	select {
	case err := <-daemonErr:
		if err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the agent still runs 3s after stop")
	}
	<-done
}

// doctorAgentGolden writes the reply of srv. What depends on the system and on
// the signature of the test binary is pinned.
func doctorAgentGolden(t *testing.T, name string, srv *agentServer) {
	t.Helper()
	stubUsername(t, "example")
	resp := srv.handle(agentRequest{Op: agentOpDoctor, ClientPName: "Opload", caller: goldenCaller})
	if resp.Checks == nil {
		t.Fatalf("no checks: %s", resp.Error)
	}
	for i := range *resp.Checks {
		switch c := &(*resp.Checks)[i]; c.ID {
		case "app_library":
			c.Detail = "installed (/Applications/1Password.app/Contents/Frameworks/libop_sdk_ipc_client.dylib)"
		case "entitlement":
			c.Status, c.Detail = "ok", "the binary may load 1Password's library"
		case "code_signing":
			c.Status, c.Detail = "ok", "stable identity (team EXAMPLE123)"
		}
	}
	goldenReply(t, name, resp)
}

func TestWire_DoctorGoldens(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		srv := goldenServer(t, nil, "DEPLOY_TOKEN=op://Work/deploy/token", "JIRA_TOKEN=op://Work/jira/token")
		checkAgentSettings(t, "OPLOAD_ACCOUNT=work\n")
		doctorAgentOp(t, nil)
		doctorAgentGolden(t, "doctor_ok", srv)
		goldenJSON(t, "audit_doctor", json.RawMessage(pickerAuditLog(t)))
	})
	t.Run("failing", func(t *testing.T) {
		srv := goldenServer(t, nil)
		if err := os.Remove(os.Getenv("OPLOAD_PROFILE")); err != nil {
			t.Fatal(err)
		}
		checkAgentSettings(t, "OPLOAD_CACHE_TTL=soon\n")
		doctorAgentOp(t, func(context.Context) ([]byte, error) {
			return nil, errNotSignedIn
		})
		doctorAgentFailedWrites(t, 2)
		doctorAgentGolden(t, "doctor_failing", srv)
	})
}

// The terminal command shows the agent's checks of 1Password beside its own.
func TestRunDoctor_Lines(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	checkAgentSettings(t, "OPLOAD_OP_BIN=/x/op\n")
	calls := doctorAgentOp(t, nil)
	stubAgent(t, srv)
	stubPathsUserTempDir(t, func() (string, error) { return "/tmp", nil })
	var out strings.Builder
	if err := runDoctor(nil, &out, io.Discard); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	want := []string{
		"1Password app", "account", "1Password session", "entitlement", "settings", "profile", "runtime dir",
		"app paths", "agent", "audit log", "code signing",
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) != len(want)+3 || lines[len(want)+1] != "all checks passed" {
		t.Fatalf("output:\n%s", out.String())
	}
	for i, name := range want {
		if _, rest, _ := strings.Cut(lines[i], "]"); !strings.HasPrefix(strings.TrimSpace(rest), name+" ") {
			t.Errorf("line %s = %q, want %s", strconv.Itoa(i+1), lines[i], name)
		}
	}
	if !strings.HasPrefix(lines[4], "[warn]") || !strings.Contains(lines[4], "does not use and ignores: OPLOAD_OP_BIN") {
		t.Errorf("settings line = %q", lines[4])
	}
	if got := calls.all(); len(got) != 1 {
		t.Errorf("calls = %q, want the agent's one", got)
	}
}

func TestDoctorAgent_AuditModeInHelp(t *testing.T) {
	var help strings.Builder
	if err := runAudit([]string{"-h"}, io.Discard, &help); err == nil || !strings.Contains(help.String(), " add, doctor, reload, clear)") {
		t.Errorf("err = %v, help:\n%s", err, help.String())
	}
}

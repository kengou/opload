package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// callerAgentStub makes every connection come from caller. The tracer fails the
// test when it runs while srv.mu is held, which would stop every other request.
func callerAgentStub(t *testing.T, srv *agentServer, caller callerInfo) {
	t.Helper()
	old := tracePeerFn
	tracePeerFn = func(net.Conn) callerInfo {
		if !srv.mu.TryLock() {
			t.Error("the caller is traced while a lock is held")
			return caller
		}
		srv.mu.Unlock()
		return caller
	}
	t.Cleanup(func() { tracePeerFn = old })
}

var callerAgentClaude = callerInfo{
	PID: 4343, PPID: 4300, Actor: "claude", Via: "release.sh", Context: "in iTerm2", Trace: traceTraced,
}

// Neither the menu bar's status polls nor a stop request has a caller to log.
func TestCallerAgent_NoLookupForStatusOrStop(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	stubAgent(t, srv)
	parent, trace := cachedParentProcessName, tracePeerFn
	t.Cleanup(func() { cachedParentProcessName, tracePeerFn = parent, trace })
	cachedParentProcessName = func() string {
		t.Error("asked for the client's parent")
		return ""
	}
	tracePeerFn = func(net.Conn) callerInfo {
		t.Error("traced a peer that is never logged")
		return callerInfo{}
	}
	for _, op := range []string{agentOpStatus, agentOpStop} {
		if _, err := agentCall(agentRequest{Op: op}, false); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
}

// callerAgentLiar is what a client can claim, in every spelling it could try.
const callerAgentLiar = `"client_pid":999999,"client_ppid":999998,"client_pname":"liar",` +
	`"caller":{"PID":999997,"Actor":"liar"},"actor":"liar","via":"liar","context":"liar","trace":"liar"`

// callerAgentWant checks the process fields of one audit entry.
func callerAgentWant(t *testing.T, what string, e auditEntry, want callerInfo) {
	t.Helper()
	got := callerInfo{PID: e.PID, PPID: e.PPID, Actor: e.Actor, Via: e.Via, Context: e.Context, Trace: e.Trace}
	if got != want {
		t.Errorf("%s: caller = %+v, want %+v", what, got, want)
	}
}

func TestCallerAgent_LyingClientIsAuditedByTheKernel(t *testing.T) {
	lockPolicyCountOp(t, nil)
	sock, daemonErr := startTestDaemon(t)
	startConfigStopDaemon(t, daemonErr)

	for _, req := range []map[string]any{{"op": "get", "name": "TOKEN"}, {"op": "clear", "source": "manual"}} {
		req["client_pid"], req["client_ppid"], req["client_pname"] = 999999, 999998, "liar"
		if resp := rawCall(t, sock, req); resp["ok"] != true {
			t.Fatalf("%v: error = %v", req["op"], resp["error"])
		}
	}
	rows := auditRows(t)
	if len(rows) != 2 {
		t.Fatalf("audit rows = %+v, want 2", rows)
	}
	for _, r := range rows {
		if r.PName != "liar" { // recorded as claimed; it is no actor
			t.Errorf("%s: pname = %q", r.Mode, r.PName)
		}
		if r.PID != os.Getpid() || r.PPID != os.Getppid() {
			t.Errorf("%s: pid = %d, ppid = %d, want this process", r.Mode, r.PID, r.PPID)
		}
		if r.Actor == "" || r.Trace != "traced" && r.Trace != "partly" {
			t.Errorf("%s: actor = %q, trace = %q", r.Mode, r.Actor, r.Trace)
		}
		if strings.Contains(r.Actor+r.Via+r.Context, "liar") {
			t.Errorf("%s: the claimed name became the caller: %+v", r.Mode, r)
		}
	}
	if out := runAuditToString(t); strings.Contains(out, "liar") {
		t.Errorf("opload audit shows the claimed name:\n%s", out)
	}
}

// Every request that is audited names its caller, refused ones included.
func TestCallerAgent_EveryAuditCall(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	callerAgentStub(t, srv, callerAgentClaude)
	send := func(op string) []auditEntry {
		seen := len(auditRows(t))
		wireCall(t, srv, fmt.Sprintf(`{"op":%q,"name":"A","source":"manual",%s}`, op, callerAgentLiar))
		return auditRows(t)[seen:]
	}
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh, agentOpClear} {
		if op == agentOpWarm {
			srv.clearAll()
		}
		rows := send(op)
		if len(rows) == 0 {
			t.Errorf("%s: no audit row", op)
		}
		for _, r := range rows {
			callerAgentWant(t, op, r, callerAgentClaude)
		}
	}
	screen.setLocked(true)
	for _, op := range lockPolicyRequests {
		rows := send(op)
		if len(rows) != 1 || rows[0].Error != "locked" {
			t.Fatalf("%s while locked: audit rows = %+v", op, rows)
		}
		callerAgentWant(t, op+" while locked", rows[0], callerAgentClaude)
	}
}

// Without a kernel answer the client's own account is all there is.
func TestCallerAgent_UntraceableUsesTheClientsNumbers(t *testing.T) {
	for _, tc := range []struct {
		name              string
		pid, ppid         int
		pname, wantPName  string
		tableHas, jsonHas string
	}{
		{"plain", 7, 6, "zsh", "zsh", "zsh(6)", `"pid":7`},
		{"hostile name", 7, 6, `\u001b\u202e` + strings.Repeat("é", 100), "??" + strings.Repeat("é", 62), "é(6)", `"pid":7`},
		{"negative", -7, math.MinInt64, "you", "you", "you(-9223372036854775808)", `"pid":-7`},
		{"huge", math.MaxInt64, math.MaxInt64, "claude", "claude", "claude(9223372036854775807)", `"pid":9223372036854775807`},
		{"no pid", 0, 0, "x", "x", "x(0)", `"pid":0`}, // not the agent's own
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, "A=op://W/a/f")
			srv.logOut = io.Discard
			stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value"})
			reply := wireCall(t, srv, fmt.Sprintf(`{"op":"get","name":"A","client_pid":%d,"client_ppid":%d,"client_pname":"%s"}`,
				tc.pid, tc.ppid, tc.pname))
			if reply["value"] != "dummy-value" {
				t.Fatalf("get: error = %v", reply["error"])
			}
			rows := auditRows(t)
			if len(rows) != 1 {
				t.Fatalf("audit rows = %+v, want 1", rows)
			}
			callerAgentWant(t, "get", rows[0], callerInfo{PID: tc.pid, PPID: tc.ppid, Trace: "untraceable"})
			if rows[0].PName != tc.wantPName {
				t.Errorf("pname = %q, want %q", rows[0].PName, tc.wantPName)
			}
			if out := runAuditToString(t); !strings.Contains(out, tc.tableHas) {
				t.Errorf("table has no %q:\n%s", tc.tableHas, out)
			}
			if out := runAuditToString(t, "--json"); !strings.Contains(out, tc.jsonHas) || strings.Contains(out, `"actor"`) {
				t.Errorf("--json: want %s and no actor:\n%s", tc.jsonHas, out)
			}
		})
	}
}

// status names the caller whose request made `op` run.
func TestCallerAgent_FetchingNamesTheCaller(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh} {
		t.Run(op, func(t *testing.T) {
			srv := newTestServer(t, "A=op://W/a/f")
			srv.logOut = io.Discard
			callerAgentStub(t, srv, callerAgentClaude)
			var during any
			stubOp(t, func(...string) ([]byte, error) {
				during = statusOf(t, srv)["fetching"]
				return nil, errors.New("no such item")
			})
			wireCall(t, srv, fmt.Sprintf(`{"op":%q,"name":"A",%s}`, op, callerAgentLiar))
			fetching, _ := during.(map[string]any)
			if fetching["actor"] != "claude" || fetching["via"] != "release.sh" || fetching["kind"] != "load" {
				t.Errorf("fetching = %v", fetching)
			}
			statusWantAbsent(t, statusOf(t, srv), "fetching")
		})
	}
}

func TestCallerAgent_OwnClearHasNoCaller(t *testing.T) {
	srv := clearServer(t)
	seen := len(auditRows(t))
	srv.clearSelf(clearSleep)
	rows := auditRows(t)[seen:]
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want 1", rows)
	}
	callerAgentWant(t, "clear", rows[0], callerInfo{PID: os.Getpid(), PPID: os.Getppid()})
	logs, err := filepath.Glob(filepath.Join(os.Getenv("OPLOAD_AUDIT_LOG"), "access-*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %v, %v", logs, err)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"actor"`, `"via"`, `"context"`, `"trace"`} {
		if strings.Contains(string(data), key) {
			t.Errorf("the log has %s", key)
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	cancelLine = `{"op":"cancel"}`
	cancelText = "the load was cancelled"
)

// cancelWant sends a cancel and checks its whole answer. It returns although
// what the cancel ends is still running, else wireCall fails.
func cancelWant(t *testing.T, srv *agentServer, cancelled bool) {
	t.Helper()
	want := map[string]any{"ok": true, "proto": float64(2), "warmed": float64(0), "failed": float64(0), "cancelled": cancelled}
	if reply := wireCall(t, srv, cancelLine); !reflect.DeepEqual(reply, want) {
		t.Errorf("cancel = %v, want %v", reply, want)
	}
}

// cancelWantEnded checks the answer of a request that failed as a whole.
func cancelWantEnded(t *testing.T, what string, reply map[string]any, code string) {
	t.Helper()
	if reply["ok"] != false || reply["error_code"] != code || reply["warmed"] != float64(0) {
		t.Errorf("%s: ok = %v, code = %v, warmed = %v, want %s", what, reply["ok"], reply["error_code"], reply["warmed"], code)
	}
	if code == "cancelled" && reply["error"] != cancelText {
		t.Errorf("%s: error = %v", what, reply["error"])
	}
	if data, err := json.Marshal(reply); err != nil || strings.Contains(string(data), "dummy-value") {
		t.Errorf("%s: the reply holds a value (marshal error %v)", what, err)
	}
	statusWantAbsent(t, reply, "value", "values", "vaults", "items", "fields", "checks", "added", "cancelled")
}

// cancelRows returns the audit rows of one mode.
func cancelRows(t *testing.T, mode string) []map[string]any {
	t.Helper()
	return slices.DeleteFunc(pickerAuditRows(t), func(row map[string]any) bool { return row["mode"] != mode })
}

// cancelSend sends line from a goroutine of its own.
func cancelSend(t *testing.T, srv *agentServer, line string) <-chan map[string]any {
	t.Helper()
	done := make(chan map[string]any, 1)
	go func() { done <- wireCall(t, srv, line) }()
	return done
}

// cancelForget drops the values of all references but keep.
func cancelForget(srv *agentServer, keep ...string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for ref := range srv.values {
		if !slices.Contains(keep, ref) {
			delete(srv.values, ref)
		}
	}
}

// cancelDuringTrace sends line and runs during while its caller is traced. Later
// requests are traced at once.
func cancelDuringTrace(t *testing.T, srv *agentServer, line string, during func()) map[string]any {
	t.Helper()
	traced, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	old := tracePeerFn
	tracePeerFn = func(net.Conn) callerInfo {
		if first.CompareAndSwap(false, true) {
			close(traced)
			<-release
		}
		return callerInfo{Trace: traceUntraceable}
	}
	defer func() { tracePeerFn = old }()
	done := cancelSend(t, srv, line)
	<-traced
	during()
	close(release)
	waitForCall(srv)
	return <-done
}

// Every request that has joined the batch fails as a whole, the running one and
// those that wait, although A is held. A stays; B, which `op` still answers, is
// not stored.
func TestCancel_EndsTheLoadAndEveryWaitingRequest(t *testing.T) {
	handlers := map[string]string{"get": "handleGet", "warm": "handleWarm", "export": "handleExport", "refresh": "handleRefresh"}
	for _, running := range clearLoadOps {
		for _, thenClear := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s thenClear=%v", running, thenClear), func(t *testing.T) {
				srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
				srv.logOut = io.Discard
				lockPolicyCountOp(t, nil)
				lockPolicyWarm(t, srv)
				cancelForget(srv, "op://W/a/f")
				started, release, calls := clearBlockedOp(t, "op://W/b/f", nil)

				replies := map[string]<-chan map[string]any{}
				send := func(op string) { replies[op] = cancelSend(t, srv, fmt.Sprintf(`{"op":%q,"name":"B"}`, op)) }
				send(running)
				<-started
				for _, op := range clearLoadOps {
					if op != running {
						send(op)
						clearWaitQueued(t, handlers[op])
					}
				}
				before := calls.Load()
				cancelWant(t, srv, true)
				if thenClear {
					clearWithin(t, srv)
				}
				close(release)
				waitForCall(srv)
				for op, reply := range replies {
					cancelWantEnded(t, op, <-reply, "cancelled")
				}
				if got := calls.Load(); got != before {
					t.Errorf("%d op calls after the cancel", got-before)
				}
				if thenClear {
					lockPolicyWantHeld(t, srv, 0)
					return
				}
				lockPolicyWantHeld(t, srv, 1)
				if reply := wireCall(t, srv, `{"op":"get","name":"A"}`); reply["value"] != "dummy-value" || calls.Load() != before {
					t.Errorf("get after the cancel: ok = %v, error = %v, %d op calls", reply["ok"], reply["error"], calls.Load()-before)
				}
				// the next batch works as always
				if reply := wireCall(t, srv, `{"op":"warm"}`); reply["ok"] != true || reply["warmed"] != float64(2) {
					t.Errorf("warm after the cancel: %v", reply)
				}
			})
		}
	}
}

// A load that a cancel ended says so for every entry of its call, and nothing
// of it stays.
func TestCancel_BatchCodesPerEntry(t *testing.T) {
	for _, op := range []string{agentOpWarm, agentOpRefresh} {
		t.Run(op, func(t *testing.T) {
			srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
			srv.logOut = io.Discard
			started, release, _ := clearBlockedOp(t, "op://W/b/f", nil)
			done := cancelSend(t, srv, fmt.Sprintf(`{"op":%q}`, op))
			<-started
			cancelWant(t, srv, true)
			reply := <-done
			close(release)
			waitForCall(srv)
			cancelWantEnded(t, op, reply, "cancelled")
			want := map[string]any{"A": "cancelled", "B": "cancelled", "C": "cancelled"}
			if !reflect.DeepEqual(reply["error_codes"], want) || reply["failed"] != float64(3) {
				t.Errorf("failed = %v, codes = %v, want %v", reply["failed"], reply["error_codes"], want)
			}
			lockPolicyWantHeld(t, srv, 0)
			mode := op
			if op == agentOpRefresh {
				mode = auditModeReload
			}
			rows := cancelRows(t, mode)
			if len(rows) != 1 || rows[0]["item"] != "A" || rows[0]["error"] != "cancelled" || rows[0]["cached"] != false {
				t.Errorf("audit rows = %v, want the read of A with the error cancelled", rows)
			}
		})
	}
}

func TestCancel_NothingInFlightChangesNothing(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
	srv.logOut = io.Discard
	callerAgentStub(t, srv, callerAgentClaude)
	calls := lockPolicyCountOp(t, nil)
	cancelWant(t, srv, false) // before the first batch
	lockPolicyWarm(t, srv)
	before := statusOf(t, srv)["entries"]
	cancelWant(t, srv, false)
	if after := statusOf(t, srv)["entries"]; !reflect.DeepEqual(after, before) {
		t.Errorf("entries = %v, want %v", after, before)
	}
	if reply := wireCall(t, srv, `{"op":"get","name":"A"}`); reply["value"] != "dummy-value" || calls.Load() != 3 {
		t.Errorf("get: error = %v, %d op calls", reply["error"], calls.Load())
	}
	rows := cancelRows(t, "cancel")
	if len(rows) != 2 {
		t.Fatalf("audit rows = %v, want 2", rows)
	}
	for _, row := range rows {
		if row["cancelled"] != false || row["actor"] != callerAgentClaude.Actor {
			t.Errorf("audit row = %v", row)
		}
	}
}

// What a first cancel ended is not ended again, also while its `op` call still
// runs.
func TestCancel_SecondOneFindsNothing(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	callerAgentStub(t, srv, callerAgentClaude)
	started, release, _ := clearBlockedOp(t, "op://W/a/f", nil)
	done := cancelSend(t, srv, `{"op":"warm"}`)
	<-started
	cancelWant(t, srv, true)
	cancelWant(t, srv, false)
	close(release)
	waitForCall(srv)
	cancelWantEnded(t, "warm", <-done, "cancelled")
	cancelWant(t, srv, false) // the ended request has left no trace in the count
	var got []any
	for _, row := range cancelRows(t, "cancel") {
		if row["actor"] != callerAgentClaude.Actor {
			t.Errorf("audit row = %v, want the caller", row)
		}
		got = append(got, row["cancelled"])
	}
	if want := []any{true, false, false}; !reflect.DeepEqual(got, want) {
		t.Errorf("audited cancelled = %v, want %v", got, want)
	}
}

// Requests that cannot run `op` do not count, and are not stopped.
func TestCancel_OtherRequestsDoNotCount(t *testing.T) {
	// Status and stop skip caller tracing. Pause them after accept, at the
	// same point where the audited requests below pause to trace their caller.
	for _, op := range []string{agentOpStatus, agentOpStop} {
		srv := newTestServer(t, "A=op://W/a/f")
		req := agentRequest{Op: op}
		ctx, answered := srv.accept(req)
		cancelWant(t, srv, false)
		resp := srv.answer(ctx, req)
		answered()
		if !resp.OK {
			t.Errorf("%s: %v", op, resp.Error)
		}
	}
	for _, line := range []string{
		`{"op":"clear","source":"manual"}`, `{"op":"remove","name":"A","profile":"%s"}`,
		`{"op":"rename","name":"A","new_name":"A2","profile":"%s"}`,
	} {
		srv := newTestServer(t, "A=op://W/a/f")
		srv.logOut = io.Discard
		line = strings.Replace(line, "%s", os.Getenv("OPLOAD_PROFILE"), 1)
		if reply := cancelDuringTrace(t, srv, line, func() { cancelWant(t, srv, false) }); reply["ok"] != true {
			t.Errorf("%s: %v", line, reply)
		}
	}
}

func TestCancel_WhileTheCallerIsTraced(t *testing.T) {
	for _, held := range []bool{false, true} {
		for _, line := range []string{
			`{"op":"get","name":"A"}`, `{"op":"warm"}`, `{"op":"export"}`, `{"op":"refresh"}`,
			pickerVaults, pickerItems, pickerFields, doctorAgentRequest, pickerRequest(t, addSecretRequest(nil)),
		} {
			t.Run(fmt.Sprintf("%s held=%v", line, held), func(t *testing.T) {
				srv, _, _ := lockPolicyServer(t)
				if held {
					lockPolicyWarm(t, srv)
				}
				doctorAgentOp(t, nil)
				// the doctor's version check runs before anything else asks for the batch
				calls := lockPolicyCountOp(t, nil)
				cancelWantEnded(t, line, cancelDuringTrace(t, srv, line, func() { cancelWant(t, srv, true) }), "cancelled")
				if n := calls.Load(); n != 0 {
					t.Errorf("%d op calls", n)
				}
				if held {
					lockPolicyWantHeld(t, srv, 3)
				}
			})
		}
	}
}

// What makes the agent forget its values while a caller is traced ends the
// request too, although it held no context before the values were gone.
func TestTrace_ForgettingMeanwhileEndsTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		server     func(t *testing.T) (srv *agentServer, strike func())
	}{
		{"clear", "cleared", func(t *testing.T) (*agentServer, func()) {
			srv, _, _ := lockPolicyServer(t)
			return srv, func() { clearWithin(t, srv) }
		}},
		{"sleep", "cleared", func(t *testing.T) (*agentServer, func()) {
			srv, clock := sleepServer(t)
			return srv, func() { clock.sleep(time.Minute) }
		}},
		{"lock", "locked", func(t *testing.T) (*agentServer, func()) {
			srv, screen, _ := lockPolicyServer(t)
			return srv, func() { screen.setLocked(true); screen.onLock() }
		}},
		{"lock without its event", "locked", func(t *testing.T) (*agentServer, func()) {
			srv, screen, _ := lockPolicyServer(t)
			return srv, func() { screen.setLocked(true) }
		}},
		{"lock and unlock", "cleared", func(t *testing.T) (*agentServer, func()) {
			srv, screen, _ := lockPolicyServer(t)
			return srv, func() { screen.setLocked(true); screen.onLock(); screen.setLocked(false) }
		}},
	} {
		for _, op := range clearLoadOps {
			t.Run(tc.name+" "+op, func(t *testing.T) {
				srv, strike := tc.server(t)
				calls := lockPolicyCountOp(t, nil)
				srv.handle(agentRequest{Op: agentOpWarm})
				before := calls.Load()
				reply := cancelDuringTrace(t, srv, fmt.Sprintf(`{"op":%q,"name":"A"}`, op), strike)
				cancelWantEnded(t, op, reply, tc.code)
				if n := calls.Load() - before; n != 0 {
					t.Errorf("%d op calls", n)
				}
				lockPolicyWantHeld(t, srv, 0)
			})
		}
	}
}

// A cancel while the audit rows of a reply are written, or while it is encoded,
// still withholds its values.
func TestCancel_WithholdsALateReply(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpExport} {
		for _, when := range []string{"audit", "encoding"} {
			t.Run(op+" "+when, func(t *testing.T) {
				srv, _, _ := lockPolicyServer(t)
				lockPolicyWarm(t, srv)
				var once sync.Once
				strike := func() { once.Do(func() { cancelWant(t, srv, true) }) }
				if when == "audit" {
					doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
						if e, ok := v.(auditEntry); ok && e.Mode == op {
							strike()
						}
						return json.Marshal(v)
					})
				} else {
					old := marshalReply
					t.Cleanup(func() { marshalReply = old })
					marshalReply = func(v any) ([]byte, error) {
						if resp, ok := v.(agentResponse); ok && (resp.Value != "" || len(resp.Values) > 0) {
							strike()
						}
						return json.Marshal(v)
					}
				}
				cancelWantEnded(t, op, wireCall(t, srv, fmt.Sprintf(`{"op":%q,"name":"A"}`, op)), "cancelled")
				lockPolicyWantHeld(t, srv, 3)
				rows := cancelRows(t, op)
				if last := rows[len(rows)-1]; last["error"] != "cancelled" || last["cached"] != nil {
					t.Errorf("last audit row = %v, want the error cancelled", last)
				}
				cancelWant(t, srv, false) // the withheld reply counts as an answer
			})
		}
	}
}

// The requests of the picker, whether `op` obeys the cancel or answers late.
func TestCancel_PickerAndDoctor(t *testing.T) {
	add := pickerRequest(t, addSecretRequest(nil))
	for mode, line := range map[string]string{
		"vaults": pickerVaults, "items": pickerItems, "fields": pickerFields, "add": add, "doctor": doctorAgentRequest,
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s late=%v", mode, late), func(t *testing.T) {
				srv, _ := pickerServer(t, "OWN=op://Work/x/y")
				before := addSecretProfile(t)
				started, release := make(chan struct{}, 8), make(chan struct{})
				wait := func(ctx context.Context) error {
					started <- struct{}{}
					if late {
						<-release
						return nil
					}
					<-ctx.Done()
					return fmt.Errorf("op: %w", ctx.Err())
				}
				if mode == "doctor" {
					doctorAgentOp(t, func(ctx context.Context) ([]byte, error) { return []byte("[]"), wait(ctx) })
				} else {
					pickerOp(t, wait)
				}
				done := cancelSend(t, srv, line)
				pickerStarted(t, started)
				cancelWant(t, srv, true)
				close(release)
				waitForCall(srv)
				reply := <-done
				cancelWantEnded(t, mode, reply, "cancelled")
				if got := addSecretProfile(t); got != before {
					t.Errorf("the profile changed: %q", got)
				}
				if rows := cancelRows(t, mode); len(rows) != 1 || rows[0]["error"] != "cancelled" {
					t.Errorf("audit rows = %v", rows)
				}
			})
		}
	}
}

// The last moment at which a cancel prevents the write.
func TestCancel_AddRightBeforeTheWrite(t *testing.T) {
	srv, _ := pickerServer(t, "OWN=op://Work/x/y")
	before := addSecretProfile(t)
	reply := addSecretWhileFileLocked(t, srv, func() { cancelWant(t, srv, true) })
	addSecretWantRefused(t, reply, "cancelled", before)
}

// What was decided under the profile's lock stays true.
func TestCancel_AddThatWroteOrFoundItsEntry(t *testing.T) {
	t.Run("written", func(t *testing.T) {
		srv, _ := pickerServer(t, "OWN=op://Work/x/y")
		before := addSecretProfile(t)
		pickerOp(t, nil)
		var once sync.Once
		doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
			if e, ok := v.(auditEntry); ok && e.Mode == agentOpAdd {
				once.Do(func() { cancelWant(t, srv, true) }) // the entry is in the file
			}
			return json.Marshal(v)
		})
		addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", true)
		if got := addSecretProfile(t); got != before+"\n"+addSecretEntry {
			t.Errorf("profile = %q", got)
		}
	})
	t.Run("found", func(t *testing.T) {
		srv, _ := pickerServer(t, "MINE=op://Work/itm1/token")
		before := addSecretProfile(t)
		pickerOp(t, nil)
		var once sync.Once
		doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
			if e, ok := v.(auditEntry); ok && e.Mode == agentOpAdd {
				once.Do(func() { cancelWant(t, srv, true) }) // the entry was found
			}
			return json.Marshal(v)
		})
		addSecretWantOK(t, addSecretCall(t, srv, nil), "MINE", false)
		if got := addSecretProfile(t); got != before {
			t.Errorf("the profile changed: %q", got)
		}
		if rows := cancelRows(t, "add"); len(rows) != 1 || rows[0]["error"] != nil || rows[0]["existing"] != true {
			t.Errorf("audit rows = %v", rows)
		}
	})
}

func TestCancel_AnsweredWhileLocked(t *testing.T) {
	srv, screen, calls := lockPolicyServer(t)
	lockPolicyWarm(t, srv)
	before := calls.Load()
	screen.setLocked(true)
	cancelWant(t, srv, false)
	if n := calls.Load() - before; n != 0 {
		t.Errorf("%d op calls", n)
	}
	if rows := cancelRows(t, "cancel"); len(rows) != 1 || rows[0]["cancelled"] != false || rows[0]["error"] != nil {
		t.Errorf("audit rows = %v", rows)
	}
	// it opens nothing: the next request finds the lock
	lockPolicyWantRefused(t, "get", srv.handle(agentRequest{Op: agentOpGet, Name: "A"}))
}

// Neither the read a cancel ended nor one that fails after it is reported as the
// entry's last failure, and the failure there was stays.
func TestCancel_IsNoLastError(t *testing.T) {
	for _, op := range []string{agentOpWarm, agentOpRefresh, agentOpGet, agentOpExport} {
		for _, late := range []error{nil, errNotSignedIn} {
			for _, failedBefore := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s late=%v failedBefore=%v", op, late, failedBefore), func(t *testing.T) {
					srv := newTestServer(t, "A=op://W/a/f")
					srv.logOut = io.Discard
					if failedBefore {
						stubOpReads(t, nil)
						srv.handle(agentRequest{Op: agentOpWarm})
					}
					before := statusEntry(t, srv, "A")
					if (before["last_error"] != nil) != failedBefore {
						t.Fatalf("setup: entry = %v", before)
					}
					started := make(chan struct{})
					stubOpCtx(t, func(ctx context.Context, _ ...string) ([]byte, error) {
						close(started)
						<-ctx.Done()
						if late != nil {
							return nil, late
						}
						return nil, fmt.Errorf("op read: %w", ctx.Err())
					})
					done := cancelSend(t, srv, fmt.Sprintf(`{"op":%q,"name":"A"}`, op))
					<-started
					cancelWant(t, srv, true)
					cancelWantEnded(t, op, <-done, "cancelled")
					if after := statusEntry(t, srv, "A"); !reflect.DeepEqual(after, before) {
						t.Errorf("entry = %v, want %v", after, before)
					}
				})
			}
		}
	}
}

func TestCancel_AuditMode(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	started, release, _ := clearBlockedOp(t, "op://W/a/f", nil)
	done := cancelSend(t, srv, `{"op":"warm"}`)
	<-started
	cancelWant(t, srv, true)
	close(release)
	waitForCall(srv)
	<-done
	cancelWant(t, srv, false)
	out := runAuditToString(t, "--mode", "cancel")
	if !strings.Contains(out, "2 entries: 0 cache hits, 0 secrets read from 1Password, 0 errors") ||
		strings.Count(out, "cancel (no load)") != 1 || strings.Contains(out, "warm") {
		t.Errorf("opload audit --mode cancel:\n%s", out)
	}
	var help strings.Builder
	if err := runAudit([]string{"-h"}, io.Discard, &help); err == nil || !strings.Contains(help.String(), " export, cancel, remove,") {
		t.Errorf("err = %v, help:\n%s", err, help.String())
	}
}

// A cancel at any moment of a load, also after 1Password has answered: nothing
// of the load is kept, and a reload leaves the old values and their age alone.
func TestCancel_KeepsNothingOfTheLoad(t *testing.T) {
	for op, modes := range map[string][]string{
		agentOpWarm: {agentOpWarm}, agentOpRefresh: {auditModeReload}, agentOpExport: {agentOpExport}, agentOpGet: {agentOpWarm, agentOpGet},
	} {
		for row := 1; row <= 3; row++ {
			t.Run(fmt.Sprintf("%s at audit row %d", op, row), func(t *testing.T) {
				srv, _, _ := lockPolicyServer(t)
				start := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
				stubNow(t, start)
				if op == agentOpRefresh {
					lockPolicyWarm(t, srv)
				}
				before := maps.Clone(srv.values)
				stubNow(t, start.Add(time.Hour))
				seen := 0
				doctorAgentMarshalAudit(t, func(v any) ([]byte, error) {
					if e, ok := v.(auditEntry); ok && slices.Contains(modes, e.Mode) {
						seen++
						if seen == row {
							srv.handle(agentRequest{Op: agentOpCancel})
						}
					}
					return json.Marshal(v)
				})
				reply := wireCall(t, srv, fmt.Sprintf(`{"op":%q,"name":"A"}`, op))
				if reply["ok"] != false || reply["error_code"] != codeCancelled {
					t.Errorf("ok = %v, code = %v", reply["ok"], reply["error_code"])
				}
				statusWantAbsent(t, reply, "value", "values")
				srv.mu.Lock()
				defer srv.mu.Unlock()
				if !maps.Equal(srv.values, before) {
					t.Errorf("%d values held, want the %d from before, unchanged", len(srv.values), len(before))
				}
			})
		}
	}
}

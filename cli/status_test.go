package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// Menu bar status requests after the first approval, with an unchanged file.
func BenchmarkStatusHeldProfile(b *testing.B) {
	entries := make([]string, 50)
	for i := range entries {
		entries[i] = fmt.Sprintf("# Token %d  [login]\nTOKEN_%d=op://W/item%d/f", i, i, i)
	}
	srv := newTestServer(b, entries...)
	srv.holdList(os.Getenv("OPLOAD_PROFILE"))
	b.ReportAllocs()
	for b.Loop() {
		resp := srv.handle(agentRequest{Op: agentOpStatus})
		if !resp.OK || len(resp.Status.Entries) != len(entries) {
			b.Fatal("bad status")
		}
	}
}

// statusOf returns the status srv sends, decoded without the Go client types.
func statusOf(t *testing.T, srv *agentServer) map[string]any {
	t.Helper()
	reply := wireCall(t, srv, `{"op":"status"}`)
	st, ok := reply["status"].(map[string]any)
	if reply["ok"] != true || !ok {
		t.Fatalf("status reply = %v", reply)
	}
	return st
}

// statusEntry returns the entry called name of the status srv sends.
func statusEntry(t *testing.T, srv *agentServer, name string) map[string]any {
	t.Helper()
	entries, _ := statusOf(t, srv)["entries"].([]any)
	for _, e := range entries {
		if entry, _ := e.(map[string]any); entry["name"] == name {
			return entry
		}
	}
	t.Fatalf("status has no entry %s", name)
	return nil
}

// statusWantAbsent reports each field that obj has.
func statusWantAbsent(t *testing.T, obj map[string]any, fields ...string) {
	t.Helper()
	for _, field := range fields {
		if v, ok := obj[field]; ok {
			t.Errorf("%s = %v, want it absent", field, v)
		}
	}
}

func TestStatus_ProfileError(t *testing.T) {
	for _, tc := range []struct{ name, content, wantCode, wantText string }{
		{"missing", "", "no_profile", "no profile found"},
		{"empty", "# nothing", "empty_profile", "no entries"},
		{"malformed", "A=LEAK-MARKER", "bad_profile", "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, tc.content)
			if tc.content == "" {
				if err := os.Remove(os.Getenv("OPLOAD_PROFILE")); err != nil {
					t.Fatal(err)
				}
			}
			st := statusOf(t, srv)
			if entries, ok := st["entries"].([]any); !ok || len(entries) != 0 {
				t.Errorf("entries = %#v, want []", st["entries"])
			}
			text, _ := st["profile_error"].(string)
			if st["profile_error_code"] != tc.wantCode || !strings.Contains(text, tc.wantText) {
				t.Errorf("code = %v, error = %q, want %q, %q", st["profile_error_code"], text, tc.wantCode, tc.wantText)
			}
			if strings.Contains(text, leakMarker) {
				t.Error("profile_error repeats a value of the profile")
			}
			if st["profile"] != os.Getenv("OPLOAD_PROFILE") {
				t.Errorf("profile = %v", st["profile"])
			}
		})
	}
	t.Run("loads", func(t *testing.T) {
		statusWantAbsent(t, statusOf(t, newTestServer(t, "A=op://W/a/f")), "profile_error", "profile_error_code")
	})
}

func TestStatus_VaultAndExpiry(t *testing.T) {
	stubNow(t, goldenTime)
	stubOpReads(t, map[string]string{"op://My Vault/a/f": "dummy-value"})
	srv := newTestServer(t, "A=op://My Vault/a/f")
	srv.ttl = 90 * time.Minute

	e := statusEntry(t, srv, "A")
	if e["vault"] != "My Vault" {
		t.Errorf("vault = %v", e["vault"])
	}
	statusWantAbsent(t, e, "cached_at", "expires_at")

	srv.handle(agentRequest{Op: agentOpWarm})
	e = statusEntry(t, srv, "A")
	if e["cached_at"] != "2026-01-02T03:04:05Z" || e["expires_at"] != "2026-01-02T04:34:05Z" || e["fresh"] != true {
		t.Errorf("entry = %v", e)
	}

	// expired, but still held
	stubNow(t, goldenTime.Add(2*time.Hour))
	e = statusEntry(t, srv, "A")
	if e["expires_at"] != "2026-01-02T04:34:05Z" || e["fresh"] != false {
		t.Errorf("expired entry = %v", e)
	}
	srv.evictExpired()
	statusWantAbsent(t, statusEntry(t, srv, "A"), "cached_at", "expires_at")
}

func TestStatus_Title(t *testing.T) {
	srv := newTestServer(t, "# GitLab deploy token  [api_credential]", "A=op://W/a/f")
	if got := statusEntry(t, srv, "A")["title"]; got != "GitLab deploy token" {
		t.Errorf("title = %v", got)
	}
}

// Only comments in the form `init` writes may leave the agent: any other one
// can hold a pasted secret.
func TestStatus_OtherCommentsStayInTheAgent(t *testing.T) {
	for name, above := range map[string]string{ //nolint:gosec // G101: a marker, no credential
		"pasted secret":          "# token=LEAK-MARKER",
		"one space":              "# LEAK-MARKER [login]",
		"blank line between":     "# LEAK-MARKER  [login]\n",
		"other comment between":  "# LEAK-MARKER  [login]\n# note",
		"other entry between":    "# LEAK-MARKER  [login\nB=op://W/b/f",
		"no brackets":            "# LEAK-MARKER  login",
		"text after the bracket": "# title  [login] LEAK-MARKER",
		"control character":      "# LEAK-MARKER\x1b[31m  [login]",
		"too long":               "# LEAK-MARKER" + strings.Repeat("x", 80) + "  [login]",
		"secret as category":     "# title  [LEAK-MARKER]",
	} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, above, "A=op://W/a/f", "# LEAK-MARKER  [login]")
			statusWantAbsent(t, statusEntry(t, srv, "A"), "title")
			data, err := json.Marshal(srv.handle(agentRequest{Op: agentOpStatus}))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), leakMarker) {
				t.Errorf("the comment is in the reply: %s", data)
			}
		})
	}
}

func TestStatus_LastError(t *testing.T) {
	stubNow(t, goldenTime)
	srv := newTestServer(t, "A=op://W/a/f", "STOP=op://W/stop/f", "SKIPPED=op://W/skipped/f")
	srv.logOut = io.Discard
	stubOp(t, func(...string) ([]byte, error) { return nil, errNotSignedIn })
	lastError := []string{"last_error", "last_error_code", "last_error_at"}
	statusWantAbsent(t, statusEntry(t, srv, "A"), lastError...)
	want := func(at string, errs map[string][2]string) {
		t.Helper()
		for _, name := range []string{"A", "STOP", "SKIPPED"} {
			e := statusEntry(t, srv, name)
			if w, ok := errs[name]; !ok {
				statusWantAbsent(t, e, lastError...)
			} else if e["last_error"] != w[0] || e["last_error_code"] != w[1] || e["last_error_at"] != at {
				t.Errorf("%s = %v, want %q", name, e, w)
			}
		}
	}

	// the call failed as a whole: every entry it was for says so
	srv.handle(agentRequest{Op: agentOpWarm})
	stubNow(t, goldenTime.Add(time.Hour))
	refused := [2]string{errNotSignedIn.Error(), "not_signed_in"}
	want("2026-01-02T03:04:05Z", map[string][2]string{"A": refused, "STOP": refused, "SKIPPED": refused})

	// one reference fails on its own
	stubNow(t, goldenTime)
	stubOp(t, func(args ...string) ([]byte, error) {
		if args[1] == "op://W/a/f" {
			return nil, errors.New("no such item")
		}
		return []byte("dummy-value\n"), nil
	})
	srv.handle(agentRequest{Op: agentOpWarm})
	stubNow(t, goldenTime.Add(time.Hour))
	for range 2 { // a status changes nothing
		want("2026-01-02T03:04:05Z", map[string][2]string{"A": {"no such item", "op_failed"}})
	}

	stubOp(t, func(...string) ([]byte, error) { return []byte("dummy-value\n"), nil })
	srv.handle(agentRequest{Op: agentOpWarm})
	for _, name := range []string{"A", "STOP", "SKIPPED"} {
		statusWantAbsent(t, statusEntry(t, srv, name), lastError...)
	}
}

// A failed reload keeps the value, and the status shows both.
func TestStatus_LastErrorBesideHeldValue(t *testing.T) {
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value"})
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	srv.handle(agentRequest{Op: agentOpWarm})
	stubOp(t, func(...string) ([]byte, error) { return nil, errors.New("no such item") })
	srv.handle(agentRequest{Op: agentOpRefresh})
	if e := statusEntry(t, srv, "A"); e["fresh"] != true || e["last_error"] != "no such item" {
		t.Errorf("entry = %v", e)
	}
}

func TestStatus_CancelledReadIsNoLastError(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	ctx, cancel := context.WithCancel(context.Background())
	srv.ctx = ctx
	stubOpCtx(t, func(ctx context.Context, _ ...string) ([]byte, error) {
		cancel() // the shutdown arrives while op runs
		<-ctx.Done()
		return nil, fmt.Errorf("op read: %w", ctx.Err())
	})
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); resp.OK {
		t.Fatal("warm succeeded")
	}
	srv.ctx = context.Background() // a cancelled server closes the connection
	statusWantAbsent(t, statusEntry(t, srv, "A"), "last_error", "last_error_code", "last_error_at")
}

// The text of a failure can be anything 1Password says: the status shows one
// clean, short line of it. The replies of the other requests keep all of it.
func TestStatus_LastErrorIsOneCleanLine(t *testing.T) {
	stubOp(t, func(...string) ([]byte, error) {
		return nil, errors.New("[ERROR] \x1b[31mbad\x1b[0m item\nsecond line")
	})
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard

	resp := srv.handle(agentRequest{Op: agentOpWarm})
	if !strings.Contains(resp.Errors["A"], "\x1b[31mbad") || !strings.Contains(resp.Errors["A"], "second line") {
		t.Errorf("warm: error = %q, want the text as it is", resp.Errors["A"])
	}
	const want = "[ERROR] ?[31mbad?[0m item"
	if got := statusEntry(t, srv, "A")["last_error"]; got != want {
		t.Errorf("last_error = %q, want %q", got, want)
	}

	stubOp(t, func(...string) ([]byte, error) { return nil, errors.New(strings.Repeat("é", 300)) })
	srv.handle(agentRequest{Op: agentOpWarm})
	if got := statusEntry(t, srv, "A")["last_error"]; got != strings.Repeat("é", 200) {
		t.Errorf("last_error = %q, want 200 characters", got)
	}
}

// status answers while op waits, and says what the agent is waiting for.
func TestStatus_AnswersWhileOpBlocks(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh} {
		t.Run(op, func(t *testing.T) {
			stubNow(t, goldenTime)
			started, release := make(chan struct{}), make(chan struct{})
			stubOp(t, func(...string) ([]byte, error) {
				close(started)
				<-release
				return []byte("dummy-value\n"), nil
			})
			srv := newTestServer(t, "A=op://W/a/f")
			statusWantAbsent(t, statusOf(t, srv), "fetching")

			done := make(chan agentResponse, 1)
			go func() { done <- srv.handle(agentRequest{Op: op, Name: "A"}) }()
			<-started
			begin := time.Now()
			st := statusOf(t, srv)
			took := time.Since(begin)
			close(release)
			resp := <-done

			if took > time.Second {
				t.Errorf("status took %s", took)
			}
			fetching, _ := st["fetching"].(map[string]any)
			if fetching["kind"] != "load" || fetching["since"] != "2026-01-02T03:04:05Z" {
				t.Errorf("fetching = %v", st["fetching"])
			}
			statusWantAbsent(t, fetching, "actor", "via") // not known yet
			if !resp.OK {
				t.Errorf("%s: %s", op, resp.Error)
			}
			statusWantAbsent(t, statusOf(t, srv), "fetching")
		})
	}
}

func TestStatus_AccountAndAuditDir(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	t.Setenv("OP_ACCOUNT", "team.1password.com")
	st := statusOf(t, srv)
	if st["op_account"] != "team.1password.com" || st["audit_dir"] != os.Getenv("OPLOAD_AUDIT_LOG") {
		t.Errorf("op_account = %v, audit_dir = %v", st["op_account"], st["audit_dir"])
	}

	// nothing to say: empty, never absent
	setOrUnsetEnv(t, "OP_ACCOUNT", "")
	for _, name := range []string{"OPLOAD_AUDIT_LOG", "XDG_STATE_HOME", "HOME"} {
		setOrUnsetEnv(t, name, "")
	}
	st = statusOf(t, srv)
	if st["op_account"] != "" || st["audit_dir"] != "" {
		t.Errorf("op_account = %#v, audit_dir = %#v, want both empty", st["op_account"], st["audit_dir"])
	}
}

// cached_values counts what a clear would drop, whatever profile it is from and
// also when it has expired.
func TestStatus_CachedValues(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	stubNow(t, now)
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	srv.logOut = io.Discard
	stubOp(t, func(...string) ([]byte, error) { return []byte("dummy-value\n"), nil })
	want := func(when string, n int) {
		t.Helper()
		if got := statusOf(t, srv)["cached_values"]; got != float64(n) {
			t.Errorf("%s: cached_values = %v, want %d", when, got, n)
		}
	}
	want("empty", 0)

	srv.handle(agentRequest{Op: agentOpGet, Name: "A"}) // loads both
	want("loaded", 2)
	stubNow(t, now.Add(srv.ttl+time.Second))
	want("expired", 2)
	if resp := srv.handle(agentRequest{Op: agentOpClear, Source: clearManual}); resp.Cleared == nil || *resp.Cleared != 2 {
		t.Errorf("cleared = %v, want 2", resp.Cleared)
	}
	want("cleared", 0)
}

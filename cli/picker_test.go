package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	pickerVaultsJSON = `[{"id":"vlt1","name":"Work"},{"id":"vlt2","name":"Private"}]`
	pickerItemsJSON  = `[
		{"id":"itm1","title":"GitLab deploy token","category":"API_CREDENTIAL","vault":{"id":"vlt1","name":"Work"}},
		{"id":"itm2","title":"Jira","category":"LOGIN","vault":{"id":"vlt1","name":"Work"}}]`
	// every value is the marker, also those of fields that are no secret
	pickerItemJSON = `{"id":"itm1","title":"GitLab deploy token","category":"API_CREDENTIAL",
		"vault":{"id":"vlt1","name":"Work"},"fields":[
		{"id":"username","label":"username","type":"STRING","value":"LEAK-MARKER"},
		{"id":"credential","label":"token","type":"CONCEALED","value":"LEAK-MARKER"},
		{"id":"f2","label":"backup","type":"CONCEALED","value":"LEAK-MARKER","section":{"id":"s1","label":"Old"}},
		{"id":"otp1","label":"one-time password","type":"OTP","value":"LEAK-MARKER"},
		{"id":"f3","label":"seed","type":"CONCEALED","value":"otpauth://totp/x?secret=LEAK-MARKER"}]}`

	pickerVaults = `{"op":"vaults"}`
	pickerItems  = `{"op":"items","vault":"vlt1"}`
	pickerFields = `{"op":"fields","vault":"vlt1","item":"itm1"}`
)

// pickerCalls records the `op` calls of a test.
type pickerCalls struct {
	mu   sync.Mutex
	args [][]string
}

func (c *pickerCalls) all() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.args)
}

// pickerOp makes `op` run during, if set, and then answer the three commands of
// the picker.
func pickerOp(t *testing.T, during func(ctx context.Context) error) *pickerCalls {
	t.Helper()
	calls := &pickerCalls{}
	stubOpCtx(t, func(ctx context.Context, args ...string) ([]byte, error) {
		calls.mu.Lock()
		calls.args = append(calls.args, slices.Clone(args))
		calls.mu.Unlock()
		if during != nil {
			if err := during(ctx); err != nil {
				return nil, err
			}
		}
		switch args[0] + " " + args[1] {
		case "vault list":
			return []byte(pickerVaultsJSON), nil
		case "item list":
			return []byte(pickerItemsJSON), nil
		case "item get":
			return []byte(pickerItemJSON), nil
		default:
			return nil, errors.New("unexpected op command")
		}
	})
	return calls
}

// pickerAnswer makes every call answer with out. One that is an item is no
// vault list: that one is then pickerVaultsJSON.
func pickerAnswer(t *testing.T, out string) {
	t.Helper()
	stubOp(t, func(args ...string) ([]byte, error) {
		if args[0] == "vault" && strings.HasPrefix(out, "{") {
			return []byte(pickerVaultsJSON), nil
		}
		return []byte(out), nil
	})
}

// pickerServer has a log the test can read.
func pickerServer(t *testing.T, entries ...string) (*agentServer, *lockPolicyLog) {
	t.Helper()
	srv := newTestServer(t, entries...)
	log := &lockPolicyLog{}
	srv.logOut = log
	return srv, log
}

// pickerList returns the objects of the reply's list, which must be there.
func pickerList(t *testing.T, reply map[string]any, key string) []map[string]any {
	t.Helper()
	list, ok := reply[key].([]any)
	if reply["ok"] != true || !ok {
		t.Fatalf("no list %q in the reply: ok = %v, error = %v", key, reply["ok"], reply["error"])
	}
	out := make([]map[string]any, len(list))
	for i := range list {
		if out[i], ok = list[i].(map[string]any); !ok {
			t.Fatalf("%s[%d] is no object", key, i)
		}
	}
	return out
}

func pickerWantCode(t *testing.T, what string, reply map[string]any, code string) {
	t.Helper()
	if reply["ok"] != false || reply["error_code"] != code {
		t.Errorf("%s: ok = %v, code = %v, error = %v, want %s", what, reply["ok"], reply["error_code"], reply["error"], code)
	}
	statusWantAbsent(t, reply, "vaults", "items", "fields", "suggested_name")
}

// pickerAuditLog is the raw content of the audit log.
func pickerAuditLog(t *testing.T) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(os.Getenv("OPLOAD_AUDIT_LOG"), "access-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(data)
	}
	return all.String()
}

// pickerAuditRows decodes the audit log into plain JSON objects.
func pickerAuditRows(t *testing.T) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for line := range strings.Lines(pickerAuditLog(t)) {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return rows
}

func pickerRequest(t *testing.T, fields map[string]string) string {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A bad request is refused before the profile is read, before the wait for
// another batch and before any `op` call, and none of it is logged.
func TestPicker_RejectsBadRequests(t *testing.T) {
	const absent = "\x00absent"
	bad := []string{
		absent, "", strings.Repeat("a", 65), "--help", "-x", "a/b", "a b", "a\n", "vlté",
		"\x1b[31mSENT-BYTES", "SENT-BYTES\u202e",
	}
	var requests []map[string]string
	for _, value := range bad {
		requests = append(requests,
			map[string]string{"op": "items", "vault": value},
			map[string]string{"op": "fields", "vault": value, "item": "itm1"},
			map[string]string{"op": "fields", "vault": "vlt1", "item": value})
	}
	for _, path := range []string{"SENT-BYTES/profile.env", "./SENT-BYTES\x1b[31m", "~/SENT-BYTES"} {
		requests = append(requests,
			map[string]string{"op": "items", "vault": "vlt1", "profile": path},
			map[string]string{"op": "fields", "vault": "vlt1", "item": "itm1", "profile": path})
	}
	for _, req := range requests {
		t.Run(fmt.Sprintf("%.60q", fmt.Sprint(req)), func(t *testing.T) {
			for key, value := range req {
				if value == absent {
					delete(req, key)
				}
			}
			srv, log := pickerServer(t, "this is no profile")
			calls := pickerOp(t, nil)
			srv.turn <- struct{}{} // a batch is running
			defer func() { <-srv.turn }()

			reply := wireCall(t, srv, pickerRequest(t, req))
			pickerWantCode(t, "reply", reply, "bad_request")
			if n := len(calls.all()); n != 0 {
				t.Errorf("%d op calls", n)
			}
			rows := pickerAuditRows(t)
			if len(rows) != 1 || rows[0]["mode"] != req["op"] || rows[0]["error"] != "bad_request" {
				t.Fatalf("audit rows = %v", rows)
			}
			statusWantAbsent(t, rows[0], "vault", "item", "item_id", "cached")
			for what, text := range map[string]string{"audit log": pickerAuditLog(t), "agent log": log.String(), "reply": fmt.Sprint(reply)} {
				for _, sent := range []string{"SENT-BYTES", "\x1b", "u001b", "[31m", "--help", "aaaa"} {
					if strings.Contains(text, sent) {
						t.Errorf("the %s holds %q", what, sent)
					}
				}
			}
		})
	}
}

func TestPicker_AcceptsIDsOf64Characters(t *testing.T) {
	srv, _ := pickerServer(t)
	calls := pickerOp(t, nil)
	id := strings.Repeat("aZ09", 16)
	reply := wireCall(t, srv, pickerRequest(t, map[string]string{"op": "fields", "vault": id, "item": id}))
	if reply["ok"] != true || len(calls.all()) != 2 {
		t.Errorf("ok = %v, error = %v, op calls = %d", reply["ok"], reply["error"], len(calls.all()))
	}
}

func TestPicker_OpArguments(t *testing.T) {
	for _, tc := range []struct {
		line, entry string
		want        []string
	}{
		{pickerVaults, "", []string{"vault list"}},
		// the vault's name is needed only to match entries of the profile
		{pickerItems, "", []string{"item list --vault vlt1"}},
		{pickerItems, "A=op://Work/itm1/token", []string{"vault list", "item list --vault vlt1"}},
		{pickerFields, "", []string{"vault list", "item get itm1 --vault vlt1"}},
	} {
		srv, _ := pickerServer(t, tc.entry)
		calls := pickerOp(t, nil)
		if reply := wireCall(t, srv, tc.line); reply["ok"] != true {
			t.Errorf("%s: error = %v", tc.line, reply["error"])
		}
		var got []string
		for _, args := range calls.all() {
			got = append(got, strings.Join(args, " "))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: calls = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestPicker_Vaults(t *testing.T) {
	srv, _ := pickerServer(t)
	pickerOp(t, nil)
	reply := wireCall(t, srv, pickerVaults)
	want := `[{"id":"vlt1","name":"Work"},{"id":"vlt2","name":"Private"}]`
	if got, err := json.Marshal(pickerList(t, reply, "vaults")); err != nil || string(got) != want {
		t.Errorf("vaults = %s, want %s", got, want)
	}
	statusWantAbsent(t, reply, "items", "fields", "suggested_name", "name", "added", "checks")
}

// An empty list is [], whatever `op` calls it, and no other reply has one.
func TestPicker_EmptyLists(t *testing.T) {
	for _, out := range []string{"[]", "null"} {
		for line, key := range map[string]string{pickerVaults: "vaults", pickerItems: "items"} {
			srv, _ := pickerServer(t)
			pickerAnswer(t, out)
			if got := pickerList(t, wireCall(t, srv, line), key); len(got) != 0 {
				t.Errorf("%s: %v", line, got)
			}
		}
	}
	srv, _ := pickerServer(t)
	pickerAnswer(t, `{"id":"itm1","title":"Note"}`)
	if got := pickerList(t, wireCall(t, srv, pickerFields), "fields"); len(got) != 0 {
		t.Errorf("fields = %v", got)
	}
	statusWantAbsent(t, wireCall(t, srv, `{"op":"status"}`),
		"vaults", "items", "fields", "suggested_name", "name", "added", "checks")
}

func TestPicker_ItemsInProfile(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       bool
	}{
		{"vault by name", "A=op://Work/itm1/token", true},
		{"vault by id", "A=op://vlt1/itm1/token", true},
		{"another case", "A=op://wORK/ITM1/token", true},
		{"with a section", "A=op://Work/itm1/Old/backup", true},
		{"item by title", `A="op://Work/gitlab deploy token/token"`, true},
		{"another item", "A=op://Work/itm9/token", false},
		{"another vault", "A=op://Private/itm1/token", false},
		{"id in the field part", "A=op://Work/x/itm1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t, tc.line)
			pickerOp(t, nil)
			items := pickerList(t, wireCall(t, srv, pickerItems), "items")
			if len(items) != 2 || items[0]["id"] != "itm1" || items[0]["title"] != "GitLab deploy token" ||
				items[0]["category"] != "API_CREDENTIAL" {
				t.Fatalf("items = %v", items)
			}
			if items[0]["in_profile"] != tc.want || items[1]["in_profile"] != false {
				t.Errorf("in_profile = %v, %v, want %v, false", items[0]["in_profile"], items[1]["in_profile"], tc.want)
			}
		})
	}
}

// `op` that leaves the vault out of the list still answered for the one asked for.
func TestPicker_ItemsWithoutVault(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://vlt1/itm1/token")
	pickerAnswer(t, `[{"id":"itm1","title":"T","category":"LOGIN"}]`)
	if items := pickerList(t, wireCall(t, srv, pickerItems), "items"); items[0]["in_profile"] != true {
		t.Errorf("items = %v", items)
	}
}

func TestPicker_Profile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	named := write("named.env", "GITLAB_DEPLOY_TOKEN=op://Work/itm1/token\n")
	for _, tc := range []struct {
		name, path string
		inProfile  bool
		suggested  string // empty: bad_profile
	}{
		{"named in the request", named, true, "GITLAB_DEPLOY_TOKEN_2"},
		{"missing", filepath.Join(dir, "none.env"), false, "GITLAB_DEPLOY_TOKEN"},
		{"empty", write("empty.env", "# nothing yet\n"), false, "GITLAB_DEPLOY_TOKEN"},
		{"malformed", write("bad.env", "A=op://Work/itm1/token\nLEAK-MARKER\n"), false, ""},
		{"a directory", dir, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t, "OWN=op://Private/x/y")
			calls := pickerOp(t, nil)
			items := wireCall(t, srv, pickerRequest(t, map[string]string{"op": "items", "vault": "vlt1", "profile": tc.path}))
			fields := wireCall(t, srv, pickerRequest(t,
				map[string]string{"op": "fields", "vault": "vlt1", "item": "itm1", "profile": tc.path}))
			if tc.suggested == "" {
				pickerWantCode(t, "items", items, "bad_profile")
				pickerWantCode(t, "fields", fields, "bad_profile")
				if n := len(calls.all()); n != 0 {
					t.Errorf("%d op calls", n)
				}
				for _, row := range pickerAuditRows(t) {
					if row["error"] != "bad_profile" { // neither the path nor its content
						t.Errorf("audit row = %v", row)
					}
				}
				return
			}
			if got := pickerList(t, items, "items")[0]["in_profile"]; got != tc.inProfile {
				t.Errorf("in_profile = %v, want %v", got, tc.inProfile)
			}
			if fields["suggested_name"] != tc.suggested {
				t.Errorf("suggested_name = %v, want %s", fields["suggested_name"], tc.suggested)
			}
		})
	}
}

// Without `profile` the agent's own one counts.
func TestPicker_OwnProfile(t *testing.T) {
	srv, _ := pickerServer(t, "GITLAB_DEPLOY_TOKEN=op://Work/itm1/token")
	pickerOp(t, nil)
	if got := pickerList(t, wireCall(t, srv, pickerItems), "items")[0]["in_profile"]; got != true {
		t.Errorf("in_profile = %v", got)
	}
	if got := wireCall(t, srv, pickerFields)["suggested_name"]; got != "GITLAB_DEPLOY_TOKEN_2" {
		t.Errorf("suggested_name = %v", got)
	}
}

func TestPicker_SuggestedNameIsNeverDenied(t *testing.T) {
	srv, log := pickerServer(t)
	pickerAnswer(t, `{"id":"itm1","title":"path","fields":[]}`)
	if got := wireCall(t, srv, pickerFields)["suggested_name"]; got != "OP_PATH" {
		t.Errorf("suggested_name = %v, want OP_PATH", got)
	}
	if log.String() != "" {
		t.Errorf("log = %q", log.String())
	}
}

func TestPicker_Fields(t *testing.T) {
	srv, _ := pickerServer(t)
	pickerOp(t, nil)
	reply := wireCall(t, srv, pickerFields)
	want := `[{"cacheable":true,"id":"username","label":"username","section":"","suggested":false,"type":"STRING"},` +
		`{"cacheable":true,"id":"credential","label":"token","section":"","suggested":true,"type":"CONCEALED"},` +
		`{"cacheable":true,"id":"f2","label":"backup","section":"Old","section_id":"s1","suggested":false,"type":"CONCEALED"},` +
		`{"cacheable":false,"id":"otp1","label":"one-time password","section":"","suggested":false,"type":"OTP"},` +
		`{"cacheable":false,"id":"f3","label":"seed","section":"","suggested":false,"type":"CONCEALED"}]`
	if got, err := json.Marshal(pickerList(t, reply, "fields")); err != nil || string(got) != want {
		t.Errorf("fields = %s\nwant %s", got, want)
	}
	statusWantAbsent(t, reply, "vaults", "items", "name", "added", "checks", "value", "values")
}

// pickSecretField chooses the first field in each of these. It is suggested only
// when `add` could write a reference for it.
func TestPicker_SuggestedCanBeAdded(t *testing.T) {
	const custom = `{"id":"abc","label":"password","type":"CONCEALED","value":"v"}`
	for _, tc := range []struct {
		name, fields string
		suggested    bool
	}{
		{"plain", `{"id":"password","label":"password","type":"CONCEALED","value":"v"}`, true},
		{"shared label, own id", `{"id":"xyz","label":"password","type":"CONCEALED","value":"v"},` + custom, true},
		{"its id is the label of another field", `{"id":"password","label":"password","type":"CONCEALED","value":"v"},` + custom, false},
		{"a one-time password", `{"id":"p","label":"password","type":"CONCEALED","value":" OTPAUTH://totp/x"}`, false},
		{"no usable name or id", `{"id":"é","label":"a/b","type":"CONCEALED","value":"v"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t)
			pickerAnswer(t, `{"id":"itm1","title":"T","vault":{"id":"vlt1","name":"Work"},"fields":[`+tc.fields+`]}`)
			for i, f := range pickerList(t, wireCall(t, srv, pickerFields), "fields") {
				if want := i == 0 && tc.suggested; f["suggested"] != want {
					t.Errorf("field %d: suggested = %v, want %v", i, f["suggested"], want)
				}
			}
		})
	}
}

// pickerWantNoLeak checks everything the agent writes after a request.
func pickerWantNoLeak(t *testing.T, what string, reply map[string]any, log *lockPolicyLog) {
	t.Helper()
	data, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"reply": string(data), "audit log": pickerAuditLog(t), "agent log": log.String()} {
		if strings.Contains(text, leakMarker) || strings.Contains(text, "otpauth") {
			t.Errorf("%s: the %s holds a value", what, where)
		}
		if strings.Contains(text, `\u001b`) || strings.Contains(text, "\x1b") {
			t.Errorf("%s: the %s holds an escape sequence", what, where)
		}
	}
}

func TestPicker_NoValueLeavesTheAgent(t *testing.T) {
	for name, out := range map[string]string{
		"valid":      pickerItemJSON,
		"cut off":    pickerItemJSON[:len(pickerItemJSON)-2],
		"wrong type": `{"id":"itm1","fields":[{"id":7,"value":"LEAK-MARKER"}]}`,
		"no JSON":    "LEAK-MARKER",
	} {
		srv, log := pickerServer(t)
		pickerAnswer(t, out)
		reply := wireCall(t, srv, pickerFields)
		if (reply["ok"] == true) != (name == "valid") {
			t.Errorf("%s: ok = %v", name, reply["ok"])
		}
		pickerWantNoLeak(t, name, reply, log)
		if len(srv.values) != 0 || len(srv.lastErrors) != 0 {
			t.Errorf("%s: the server keeps something", name)
		}
	}
}

func TestPicker_FailureCodes(t *testing.T) {
	for code, err := range map[string]error{
		"not_signed_in":   fmt.Errorf("%w\n  op said: x", errNotSignedIn),
		"timeout":         fmt.Errorf("op: no answer: %w", context.DeadlineExceeded),
		"app_missing":     errAppMissing,
		"app_unreachable": errAppUnreachable,
		"no_account":      errNoAccount,
		"op_failed":       errors.New("exit status 1"),
	} {
		for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
			srv, _ := pickerServer(t)
			pickerOp(t, func(context.Context) error { return err })
			pickerWantCode(t, line, wireCall(t, srv, line), code)
		}
	}
}

func TestPicker_Audit(t *testing.T) {
	for line, want := range map[string]map[string]any{
		pickerVaults: {"mode": "vaults"},
		pickerItems:  {"mode": "items", "vault": "vlt1"},
		pickerFields: {"mode": "fields", "vault": "vlt1", "item_id": "itm1"},
	} {
		for _, failure := range []error{nil, errors.New("exit status 1")} {
			srv, _ := pickerServer(t)
			callerAgentStub(t, srv, callerAgentClaude)
			pickerOp(t, func(context.Context) error { return failure })
			wireCall(t, srv, line)
			rows := pickerAuditRows(t)
			if len(rows) != 1 {
				t.Fatalf("%s: audit rows = %v", line, rows)
			}
			for _, key := range []string{"mode", "vault", "item_id", "item", "cached"} {
				if rows[0][key] != want[key] {
					t.Errorf("%s: %s = %v, want %v", line, key, rows[0][key], want[key])
				}
			}
			if _, failed := rows[0]["error"]; failed != (failure != nil) {
				t.Errorf("%s: error = %v", line, rows[0]["error"])
			}
			callerAgentWant(t, line, auditRows(t)[0], callerAgentClaude)
		}
	}
	srv, _ := pickerServer(t)
	pickerOp(t, nil)
	wireCall(t, srv, pickerVaults)
	wireCall(t, srv, pickerFields)
	if out := runAuditToString(t, "--mode", "fields"); !strings.Contains(out, "\n1 entries: 0 cache hits, 0 secrets read from 1Password, 0 errors") {
		t.Errorf("opload audit --mode fields:\n%s", out)
	}
	var help strings.Builder
	if err := runAudit([]string{"-h"}, io.Discard, &help); err == nil || !strings.Contains(help.String(), " vaults, items, fields, add,") {
		t.Errorf("err = %v, help:\n%s", err, help.String())
	}
}

// pickerBlock makes `op` wait until its context ends or release is closed.
func pickerBlock(t *testing.T) (started, release chan struct{}) {
	t.Helper()
	started, release = make(chan struct{}, 8), make(chan struct{})
	pickerOp(t, func(ctx context.Context) error {
		started <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("op: %w", ctx.Err())
		}
	})
	return started, release
}

// pickerStarted waits until `op` runs.
func pickerStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("op was never called")
	}
}

func TestPicker_ClearCancels(t *testing.T) {
	for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
		srv, _ := pickerServer(t)
		started, _ := pickerBlock(t)
		done := make(chan map[string]any, 1)
		go func() { done <- wireCall(t, srv, line) }()
		pickerStarted(t, started)
		clearWithin(t, srv)
		pickerWantCode(t, line, <-done, "cleared")
	}
}

// An answer that `op` still gave after the clear or behind the locked screen is
// not passed on.
func TestPicker_LateAnswerIsWithheld(t *testing.T) {
	for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
		srv, screen, _ := lockPolicyServer(t)
		pickerOp(t, func(context.Context) error { srv.clearAll(); return nil })
		pickerWantCode(t, line, wireCall(t, srv, line), "cleared")

		pickerOp(t, func(context.Context) error { screen.setLocked(true); return nil })
		pickerWantCode(t, line, wireCall(t, srv, line), "locked")
		rows := pickerAuditRows(t)
		if len(rows) != 2 || rows[0]["error"] != "cleared" || rows[1]["error"] != "locked" {
			t.Errorf("%s: audit rows = %v", line, rows)
		}
	}
}

func TestPicker_FetchingNamesTheRequest(t *testing.T) {
	for line, kind := range map[string]string{pickerVaults: "vaults", pickerItems: "items", pickerFields: "fields"} {
		srv, _ := pickerServer(t)
		callerAgentStub(t, srv, callerAgentClaude)
		started, release := pickerBlock(t)
		done := make(chan struct{})
		go func() { defer close(done); wireCall(t, srv, line) }()
		pickerStarted(t, started)
		fetching, _ := statusOf(t, srv)["fetching"].(map[string]any)
		if fetching["kind"] != kind || fetching["actor"] != callerAgentClaude.Actor {
			t.Errorf("%s: fetching = %v", line, fetching)
		}
		close(release)
		<-done
		statusWantAbsent(t, statusOf(t, srv), "fetching")
	}
}

func TestPicker_OneOpCallAtATime(t *testing.T) {
	srv, _ := pickerServer(t)
	var running, most atomic.Int32
	calls := pickerOp(t, func(context.Context) error {
		if n := running.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
		return nil
	})
	var wg sync.WaitGroup
	for range 3 {
		for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
			wg.Go(func() {
				if reply := wireCall(t, srv, line); reply["ok"] != true {
					t.Errorf("%s: error = %v", line, reply["error"])
				}
			})
		}
	}
	wg.Wait()
	if most.Load() != 1 || len(calls.all()) != 12 {
		t.Errorf("%d op calls at once, %d in all, want 1 and 12", most.Load(), len(calls.all()))
	}
}

// A request that waited for another one asks for no approval behind a screen
// that was locked meanwhile, also when the event of the lock was missed.
func TestPicker_QueuedRequestFindsTheLock(t *testing.T) {
	for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
		srv, screen, _ := lockPolicyServer(t)
		calls := pickerOp(t, nil)
		srv.turn <- struct{}{}
		done := make(chan map[string]any, 1)
		go func() { done <- wireCall(t, srv, line) }()
		clearWaitQueued(t, "exclusively")
		screen.setLocked(true)
		<-srv.turn
		pickerWantCode(t, line, <-done, "locked")
		if n := len(calls.all()); n != 0 {
			t.Errorf("%s: %d op calls", line, n)
		}
	}
}

func TestPicker_StopEndsTheRunningCall(t *testing.T) {
	for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
		started, _ := pickerBlock(t)
		sock, daemonErr := startTestDaemon(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			var req map[string]any
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				t.Error(err)
				return
			}
			if reply := rawCall(t, sock, req); reply["ok"] != false {
				t.Errorf("%s: ok = %v", line, reply["ok"])
			}
		}()
		pickerStarted(t, started)
		begin := time.Now()
		if reply := rawCall(t, sock, map[string]any{"op": "stop"}); reply["ok"] != true {
			t.Errorf("stop: %v", reply["error"])
		}
		select {
		case err := <-daemonErr:
			if err != nil {
				t.Errorf("daemon exit: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: the agent still runs %s after stop", line, time.Since(begin))
		}
		<-done
	}
}

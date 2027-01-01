package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	addSecretItemHead  = `{"id":"itm1","title":"GitLab deploy token","category":"API_CREDENTIAL","vault":{"id":"vlt1","name":"Work"},"fields":[` //nolint:gosec // no secret, only the word "token"
	addSecretTokenLine = "GITLAB_TOKEN=op://Work/itm1/token\n"                                                                                   //nolint:gosec // no secret, only a reference
	addSecretEntry     = "# GitLab deploy token  [api_credential]\n" + addSecretTokenLine
)

// addSecretRequest is a valid request with some fields changed.
func addSecretRequest(change map[string]string) map[string]string {
	req := map[string]string{"op": "add", "vault": "vlt1", "item": "itm1", "field": "credential", "name": "GITLAB_TOKEN"}
	maps.Copy(req, change)
	return req
}

func addSecretCall(t *testing.T, srv *agentServer, change map[string]string) map[string]any {
	t.Helper()
	return wireCall(t, srv, pickerRequest(t, addSecretRequest(change)))
}

func addSecretRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func addSecretProfile(t *testing.T) string {
	t.Helper()
	return addSecretRead(t, os.Getenv("OPLOAD_PROFILE"))
}

func addSecretWantOK(t *testing.T, reply map[string]any, name string, added bool) {
	t.Helper()
	if reply["ok"] != true || reply["name"] != name || reply["added"] != added {
		t.Errorf("ok = %v, name = %v, added = %v, error = %v, want name %s, added %v",
			reply["ok"], reply["name"], reply["added"], reply["error"], name, added)
	}
}

// addSecretWantRefused also checks that the agent's profile still is before.
func addSecretWantRefused(t *testing.T, reply map[string]any, code, before string) {
	t.Helper()
	pickerWantCode(t, "add", reply, code)
	statusWantAbsent(t, reply, "name", "added")
	if got := addSecretProfile(t); got != before {
		t.Errorf("the profile changed: %q, want %q", got, before)
	}
}

// addSecretWantEmptyDir checks that a refused request created nothing.
func addSecretWantEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s holds %v", dir, entries)
	}
}

// A bad request is refused before the wait for another batch and before any
// `op` call, creates no file, and nothing of it is logged.
func TestAddSecret_RejectsBadRequests(t *testing.T) {
	const absent = "\x00absent"
	bad := map[string][]string{
		"vault": {absent, "", "--help", "a b", strings.Repeat("a", 65), "\x1b[31mSENT-BYTES"},
		"item":  {absent, "", "--help", "a/b", strings.Repeat("a", 65), "\x1b[31mSENT-BYTES"},
		"field": {absent, "", strings.Repeat("a", 129), "SENT-BYTES\n", "\x1b[31mSENT-BYTES", "SENT-BYTES\u202e", "SENT-BYTES\x7f"},
		"name": {
			absent, "", "PATH", "path", "OPLOAD_X", "LD_PRELOAD", "a-b", "1A", strings.Repeat("a", 129), "SENT-BYTES", "A\n", "A=op://SENT-BYTES/y/z",
			"$(SENT-BYTES)", "\x1b[31mSENT-BYTES",
		},
		"profile": {"SENT-BYTES/profile.env", "./SENT-BYTES", "~/SENT-BYTES\x1b[31m"},
	}
	for key, values := range bad {
		for _, value := range values {
			t.Run(fmt.Sprintf("%s %.40q", key, value), func(t *testing.T) {
				srv, log := pickerServer(t)
				calls := pickerOp(t, nil)
				dir := t.TempDir()
				t.Chdir(dir) // where a relative path would lead
				req := addSecretRequest(map[string]string{"profile": filepath.Join(dir, "profile.env")})
				req[key] = value
				if value == absent {
					delete(req, key)
				}
				srv.turn <- struct{}{} // a batch is running
				defer func() { <-srv.turn }()

				reply := wireCall(t, srv, pickerRequest(t, req))
				addSecretWantRefused(t, reply, "bad_request", "\n")
				addSecretWantEmptyDir(t, dir)
				if n := len(calls.all()); n != 0 {
					t.Errorf("%d op calls", n)
				}
				rows := pickerAuditRows(t)
				if len(rows) != 1 || rows[0]["mode"] != "add" || rows[0]["error"] != "bad_request" {
					t.Fatalf("audit rows = %v", rows)
				}
				statusWantAbsent(t, rows[0], "vault", "item", "item_id", "cached")
				for what, text := range map[string]string{"audit log": pickerAuditLog(t), "agent log": log.String(), "reply": fmt.Sprint(reply)} {
					for _, sent := range []string{"SENT-BYTES", "\x1b", "u001b", "[31m", "--help", "aaaa", "LD_PRELOAD"} {
						if strings.Contains(text, sent) {
							t.Errorf("the %s holds %q", what, sent)
						}
					}
				}
			})
		}
	}
}

// What only the fetched item can tell. Each is refused with nothing written.
func TestAddSecret_RefusedAfterTheFetch(t *testing.T) {
	const (
		other = `{"id":"itm9","title":"T","category":"LOGIN","vault":{"id":"vlt1","name":"Work"},"fields":[{"id":"credential","label":"token","type":"CONCEALED","value":"v"}]}`
		vault = `{"id":"itm1","title":"T","category":"LOGIN","vault":{"id":"vlt9","name":"Work"},"fields":[{"id":"credential","label":"token","type":"CONCEALED","value":"v"}]}`
	)
	for _, tc := range []struct{ name, answer, field string }{
		{"unknown field", pickerItemJSON, "nope"},
		{"label instead of id", pickerItemJSON, "token"},
		{"id in another case", pickerItemJSON, "CREDENTIAL"},
		{"OTP", pickerItemJSON, "otp1"},
		{"seed in a concealed field", pickerItemJSON, "f3"},
		{"seed, other spelling", addSecretItemHead + `{"id":"p","label":"password","type":"STRING","value":" \tOTPAuth://totp/x"}]}`, "p"},
		{"another item", other, "credential"},
		{"another vault", vault, "credential"},
		// the reference would have to name the first field by its id, which
		// also is the label of the second
		{"ambiguous reference", addSecretItemHead + `{"id":"password","label":"password","type":"CONCEALED","value":"v"},` +
			`{"id":"abc","label":"password","type":"CONCEALED","value":"v"}]}`, "password"},
		{"id used twice", addSecretItemHead + `{"id":"x","label":"one","type":"CONCEALED","value":"v"},` +
			`{"id":"x","label":"two","type":"CONCEALED","value":"v"}]}`, "x"},
		{"no usable name or id", addSecretItemHead + `{"id":"é","label":"a/b","type":"CONCEALED","value":"v"}]}`, "é"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := pickerServer(t, "OWN=op://Work/x/y")
			before := addSecretProfile(t)
			pickerAnswer(t, tc.answer)
			dir := t.TempDir()

			reply := addSecretCall(t, srv, map[string]string{"field": tc.field})
			addSecretWantRefused(t, reply, "bad_request", before)
			pickerWantNoLeak(t, "add", reply, log)
			rows := pickerAuditRows(t)
			if len(rows) != 1 || rows[0]["error"] != "bad_request" || rows[0]["vault"] != "vlt1" ||
				rows[0]["item_id"] != "itm1" || rows[0]["item"] != "GITLAB_TOKEN" {
				t.Errorf("audit rows = %v", rows)
			}

			srv.setList(nil) // as after a restart: another profile
			reply = addSecretCall(t, srv, map[string]string{"field": tc.field, "profile": filepath.Join(dir, "p.env")})
			addSecretWantRefused(t, reply, "bad_request", before)
			addSecretWantEmptyDir(t, dir)
		})
	}
}

// Reading a one-time-password field can return the seed of all its codes. The
// refusal must not depend on what a client was shown before.
func TestAddSecret_OneTimePasswordOverTheSocket(t *testing.T) {
	pickerOp(t, nil)
	sock, daemonErr := startTestDaemon(t)
	t.Cleanup(func() {
		rawCall(t, sock, map[string]any{"op": "stop"})
		if err := <-daemonErr; err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	})
	before := addSecretProfile(t)
	for _, field := range []string{"otp1", "f3"} {
		reply := rawCall(t, sock, map[string]any{
			"op": "add", "vault": "vlt1", "item": "itm1", "field": field, "name": "OTP", "profile": os.Getenv("OPLOAD_PROFILE"),
		})
		addSecretWantRefused(t, reply, "bad_request", before)
		if text, _ := reply["error"].(string); !strings.Contains(text, "one-time password") {
			t.Errorf("%s: error = %q", field, text)
		}
	}
}

func TestAddSecret_New(t *testing.T) {
	srv, log := pickerServer(t, "OWN=op://Work/x/y")
	calls := pickerOp(t, nil)
	reply := addSecretCall(t, srv, nil)
	addSecretWantOK(t, reply, "GITLAB_TOKEN", true)
	statusWantAbsent(t, reply, "error", "error_code", "value", "values", "fields", "suggested_name")
	pickerWantNoLeak(t, "add", reply, log)
	if got, want := addSecretProfile(t), "OWN=op://Work/x/y\n\n"+addSecretEntry; got != want {
		t.Errorf("profile = %q, want %q", got, want)
	}
	if got := fmt.Sprint(calls.all()); got != "[[vault list] [item get itm1 --vault vlt1]]" {
		t.Errorf("op calls = %s", got)
	}
	if len(srv.values) != 0 || len(srv.lastErrors) != 0 {
		t.Error("the server keeps something of the item")
	}
	entries, _ := statusOf(t, srv)["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("status entries = %v", entries)
	}
	if e, _ := entries[1].(map[string]any); e["name"] != "GITLAB_TOKEN" || e["title"] != "GitLab deploy token" || e["fresh"] != false {
		t.Errorf("status entry = %v", e)
	}
}

// Only `add` replies have the two fields.
func TestAddSecret_OtherRepliesHaveNoAdded(t *testing.T) {
	srv, _ := pickerServer(t, "OWN=op://Work/x/y")
	pickerOp(t, nil)
	for _, line := range []string{pickerVaults, pickerItems, pickerFields, `{"op":"status"}`, `{"op":"clear","source":"manual"}`} {
		statusWantAbsent(t, wireCall(t, srv, line), "name", "added")
	}
}

func TestAddSecret_ReferenceIsThere(t *testing.T) {
	for _, tc := range []struct{ name, lines, field, want string }{
		{"same name", addSecretEntry, "credential", "GITLAB_TOKEN"},
		{"another name", "MINE=op://Work/itm1/token", "credential", "MINE"},
		{"vault id", "MINE=op://vlt1/itm1/token", "credential", "MINE"},
		{"field id, another case", "MINE=op://work/ITM1/Credential", "credential", "MINE"},
		{"older form without a section", "MINE=op://Work/itm1/backup", "f2", "MINE"},
		{"section id", "export MINE='op://Work/itm1/s1/backup'", "f2", "MINE"},
		{"twice, one with the name", "MINE=op://Work/itm1/token\nGITLAB_TOKEN=op://vlt1/itm1/token", "credential", "GITLAB_TOKEN"},
		{"the exact spelling wins", "OTHER=op://vlt1/itm1/token\nMINE=op://Work/itm1/token", "credential", "MINE"},
		{"the name has another reference", "GITLAB_TOKEN=op://Work/x/y\nMINE=op://Work/itm1/token", "credential", "MINE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t, tc.lines)
			pickerOp(t, nil)
			before := addSecretProfile(t)
			addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"field": tc.field}), tc.want, false)
			if got := addSecretProfile(t); got != before {
				t.Errorf("the profile changed: %q", got)
			}
			if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["item"] != tc.want {
				t.Errorf("audit rows = %v", rows)
			}
		})
	}
}

func TestAddSecret_AfterInit(t *testing.T) {
	srv, _ := pickerServer(t)
	pickerOp(t, nil)
	stubAgent(t, srv)
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := runInit([]string{"--vault", "Work", "--items", "itm1"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := addSecretRead(t, path)
	if !strings.Contains(before, "GITLAB_DEPLOY_TOKEN=op://Work/itm1/token\n") {
		t.Fatalf("init wrote %q", before)
	}
	addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_DEPLOY_TOKEN", false)
	if got := addSecretRead(t, path); got != before {
		t.Errorf("the profile changed: %q", got)
	}
}

func TestAddSecret_SharedLabel(t *testing.T) {
	srv, _ := pickerServer(t, "OWN=op://Work/x/y")
	pickerAnswer(t, addSecretItemHead+`{"id":"k1","label":"token","type":"CONCEALED","value":"v"},{"id":"k2","label":"Token","type":"CONCEALED","value":"v"}]}`)
	addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"field": "k1", "name": "ONE"}), "ONE", true)
	addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"field": "k2", "name": "TWO"}), "TWO", true)
	got := addSecretProfile(t)
	if !strings.Contains(got, "\nONE=op://Work/itm1/k1\n") || !strings.HasSuffix(got, "\nTWO=op://Work/itm1/k2\n") {
		t.Errorf("profile = %q", got)
	}
}

func TestAddSecret_NameTaken(t *testing.T) {
	srv, _ := pickerServer(t, "GITLAB_TOKEN=op://Work/itm1/username")
	before := addSecretProfile(t)
	pickerOp(t, nil)
	addSecretWantRefused(t, addSecretCall(t, srv, nil), "name_taken", before)
	rows := pickerAuditRows(t)
	if len(rows) != 1 || rows[0]["error"] != "name_taken" || rows[0]["item"] != "GITLAB_TOKEN" {
		t.Errorf("audit rows = %v", rows)
	}
}

// The profile is the one of the request, never the agent's own.
func TestAddSecret_ProfileFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := filepath.Join(dir, "link.env")
	if err := os.Symlink(filepath.Join(dir, "target.env"), link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path, before, code, want string }{
		{name: "missing", path: filepath.Join(dir, "p.env"), want: profileHeader + "\n" + addSecretEntry},
		{name: "dangling symlink", path: link, want: profileHeader + "\n" + addSecretEntry},
		{name: "comments only", path: write("empty.env", "# mine\n", 0600), want: "# mine\n\n" + addSecretEntry},
		{name: "malformed", path: write("bad.env", "LEAK-MARKER\n", 0600), code: "bad_profile", want: "LEAK-MARKER\n"},
		{name: "read-only", path: write("ro.env", "A=op://W/a/f\n", 0400), code: "internal", want: "A=op://W/a/f\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := pickerServer(t, "OWN=op://Work/x/y")
			own := addSecretProfile(t)
			calls := pickerOp(t, nil)
			reply := addSecretCall(t, srv, map[string]string{"profile": tc.path})
			if tc.code != "" {
				addSecretWantRefused(t, reply, tc.code, own)
				if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["error"] != tc.code { // no path
					t.Errorf("audit rows = %v", rows)
				}
			} else {
				addSecretWantOK(t, reply, "GITLAB_TOKEN", true)
				info, err := os.Stat(tc.path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0600 {
					t.Errorf("mode = %v", info.Mode())
				}
			}
			if tc.code == "bad_profile" && len(calls.all()) != 0 {
				t.Error("op was asked although nothing can be written")
			}
			pickerWantNoLeak(t, tc.name, reply, log)
			if got := addSecretRead(t, tc.path); got != tc.want {
				t.Errorf("profile = %q, want %q", got, tc.want)
			}
			if got := addSecretProfile(t); got != own {
				t.Errorf("the agent's own profile changed: %q", got)
			}
		})
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced: %v", err)
	}
}

// A title is the user's text. One that status would not show again gets no
// comment line, so none can add a line to the file; a long one is cut.
func TestAddSecret_TitleComment(t *testing.T) {
	long := strings.Repeat("ü", 80)
	cut := strings.Repeat("ü", 79) + "…"
	for _, tc := range []struct{ title, category, comment string }{
		{"Zürich # = 'x' \"y\" $(z)", "LOGIN", "# Zürich # = 'x' \"y\" $(z)  [login]\n"},
		{long, "LOGIN", "# " + long + "  [login]\n"},
		{long + "ü", "LOGIN", "# " + cut + "  [login]\n"},
		{strings.Repeat("x", 78) + " yz", "LOGIN", "# " + strings.Repeat("x", 78) + "…  [login]\n"},
		{strings.Repeat("x", 80) + "\nNAME=op://x/y/z", "LOGIN", "# " + strings.Repeat("x", 79) + "…  [login]\n"},
		{"x\nNAME=op://x/y/z" + long, "LOGIN", ""},
		{"x\nNAME=op://x/y/z", "LOGIN", ""},
		{"x\rNAME=op://x/y/z", "LOGIN", ""},
		{"x\n# fake", "LOGIN", ""},
		{"x  [login]\nNAME=op://x/y/z\n# y", "LOGIN", ""},
		{"", "LOGIN", ""},
		{" x", "LOGIN", ""},
		{"x ", "LOGIN", ""},
		{"x\u202ey", "LOGIN", ""},
		{"\ufe0f", "LOGIN", ""},
		{"\ufe0fx\ufe0f\u202ey", "LOGIN", ""},
		{"\ufe0fx\nNAME=op://x/y/z", "LOGIN", ""},
		{"x\x1b[31m", "LOGIN", ""},
		{"x", "", ""},
		{"x", "LOG IN]\nNAME=op://x/y/z", ""},
	} {
		t.Run(fmt.Sprintf("%.30q %.10q", tc.title, tc.category), func(t *testing.T) {
			srv, _ := pickerServer(t, "OWN=op://Work/x/y")
			answer, err := json.Marshal(map[string]any{
				"id": "itm1", "title": tc.title, "category": tc.category, "vault": map[string]string{"id": "vlt1", "name": "Work"},
				"fields": []map[string]string{{"id": "credential", "label": "token", "type": "CONCEALED", "value": "v"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			pickerAnswer(t, string(answer))
			addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", true)
			want := "OWN=op://Work/x/y\n\n" + tc.comment + addSecretTokenLine
			got := addSecretProfile(t)
			if got != want {
				t.Errorf("profile = %q, want %q", got, want)
			}
			title := strings.TrimSuffix(strings.TrimPrefix(tc.comment, "# "), "  [login]\n")
			if shown := profileTitles(got)["GITLAB_TOKEN"]; shown != title {
				t.Errorf("title = %q, want %q", shown, title)
			}
		})
	}
}

func TestAddSecret_ConcurrentAddsAllSurvive(t *testing.T) {
	const n = 10
	fields := make([]string, n)
	for i := range fields {
		fields[i] = fmt.Sprintf(`{"id":"k%d","label":"key %d","type":"CONCEALED","value":"v"}`, i, i)
	}
	srv, _ := pickerServer(t)
	pickerAnswer(t, addSecretItemHead+strings.Join(fields, ",")+"]}")
	var wg sync.WaitGroup
	for i := range n {
		line := pickerRequest(t, addSecretRequest(map[string]string{"field": fmt.Sprintf("k%d", i), "name": fmt.Sprintf("KEY_%d", i)}))
		wg.Go(func() {
			if reply := wireCall(t, srv, line); reply["added"] != true {
				t.Errorf("KEY_%d: %v", i, reply["error"])
			}
		})
	}
	wg.Wait()
	entries, err := loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != n {
		t.Errorf("%d entries, want %d", len(entries), n)
	}
}

func TestAddSecret_ClearWhileOpWaits(t *testing.T) {
	srv, _ := pickerServer(t, "OWN=op://Work/x/y")
	before := addSecretProfile(t)
	callerAgentStub(t, srv, callerAgentClaude)
	started, _ := pickerBlock(t)
	line := pickerRequest(t, addSecretRequest(nil))
	done := make(chan map[string]any, 1)
	go func() { done <- wireCall(t, srv, line) }()
	pickerStarted(t, started)
	fetching, _ := statusOf(t, srv)["fetching"].(map[string]any)
	if fetching["kind"] != "add" || fetching["actor"] != callerAgentClaude.Actor {
		t.Errorf("fetching = %v", fetching)
	}
	clearWithin(t, srv)
	addSecretWantRefused(t, <-done, "cleared", before)
}

// What `op` still answered after a clear or behind a locked screen is not even
// looked at: the field is one that would be refused.
func TestAddSecret_LateAnswerIsNotUsed(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	before := addSecretProfile(t)
	pickerOp(t, func(context.Context) error { srv.clearAll(); return nil })
	addSecretWantRefused(t, addSecretCall(t, srv, map[string]string{"field": "otp1"}), "cleared", before)
	pickerOp(t, func(context.Context) error { screen.setLocked(true); return nil })
	addSecretWantRefused(t, addSecretCall(t, srv, map[string]string{"field": "otp1"}), "locked", before)
}

func TestAddSecret_ExclusivelyChecksAfterwards(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	run := func(during func(), result error) error {
		_, err := exclusively(srv, srv.batchContext(), agentRequest{}, agentOpAdd,
			func(context.Context, onePassword) (struct{}, error) { during(); return struct{}{}, result })
		waitForCall(srv) // a clear abandons the call
		return err
	}
	for _, result := range []error{nil, errors.New("own")} {
		if err := run(func() { srv.clearAll() }, result); !errors.Is(err, errCleared) {
			t.Errorf("after a clear: err = %v", err)
		}
	}
	if err := run(func() { screen.setLocked(true) }, nil); !errors.Is(err, errLocked) {
		t.Errorf("after a lock: err = %v", err)
	}
}

// addSecretWaitFor waits until cond holds.
func addSecretWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the condition never became true")
		}
	}
}

// addSecretWhileFileLocked sends the request while another process writes the
// profile, and runs during once the item was read and the request waits.
func addSecretWhileFileLocked(t *testing.T, srv *agentServer, during func()) map[string]any {
	t.Helper()
	calls := pickerOp(t, nil)
	target, err := filepath.EvalSymlinks(os.Getenv("OPLOAD_PROFILE"))
	if err != nil {
		t.Fatal(err)
	}
	line := pickerRequest(t, addSecretRequest(nil))
	done := make(chan map[string]any, 1)
	err = withFileLock(target, func() error {
		go func() { done <- wireCall(t, srv, line) }()
		// 1Password has answered and the turn is free again: the request passed
		// the check after the read and can only wait for the file
		addSecretWaitFor(t, func() bool { return len(calls.all()) > 0 && len(srv.turn) == 0 })
		during()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return <-done
}

// The last moment at which a clear or a lock prevents the write.
func TestAddSecret_WithheldRightBeforeTheWrite(t *testing.T) {
	srv, screen, _ := lockPolicyServer(t)
	before := addSecretProfile(t)
	addSecretWantRefused(t, addSecretWhileFileLocked(t, srv, func() { srv.clearAll() }), "cleared", before)
	addSecretWantRefused(t, addSecretWhileFileLocked(t, srv, func() { screen.setLocked(true) }), "locked", before)
}

func addSecretWantAudited(t *testing.T, name string) {
	t.Helper()
	rows := pickerAuditRows(t)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %v", rows)
	}
	for key, want := range map[string]any{"mode": "add", "vault": "vlt1", "item_id": "itm1", "item": name} {
		if rows[0][key] != want {
			t.Errorf("audit: %s = %v, want %v", key, rows[0][key], want)
		}
	}
	statusWantAbsent(t, rows[0], "error")
}

// The reply holds no secret, so nothing that happens after the write may turn
// it, or its audit row, into a refusal. Any look at the screen after the write
// would find it locked or the values cleared.
func TestAddSecret_WrittenIsReported(t *testing.T) {
	for _, what := range []string{"clear", "lock"} {
		t.Run(what, func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			before := addSecretProfile(t)
			path := os.Getenv("OPLOAD_PROFILE")
			pickerOp(t, nil)
			var hook func()
			hook = func() {
				data, err := os.ReadFile(path)
				switch {
				case err != nil || string(data) == before:
					screen.set(func(f *lockPolicyScreen) { f.onQuery = hook })
				case what == "clear":
					srv.clearAll()
				default:
					screen.setLocked(true)
				}
			}
			screen.set(func(f *lockPolicyScreen) { f.onQuery = hook })
			addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", true)
			addSecretWantAudited(t, "GITLAB_TOKEN")
			if got := addSecretProfile(t); got != before+"\n"+addSecretEntry {
				t.Errorf("profile = %q", got)
			}
		})
	}
}

// The same when the entry was there already.
func TestAddSecret_ExistingIsReported(t *testing.T) {
	for _, what := range []string{"clear", "lock"} {
		t.Run(what, func(t *testing.T) {
			srv, screen, _ := lockPolicyServer(t)
			before := "MINE=op://Work/itm1/token\n"
			if err := os.WriteFile(os.Getenv("OPLOAD_PROFILE"), []byte(before), 0600); err != nil {
				t.Fatal(err)
			}
			reply := addSecretWhileFileLocked(t, srv, func() {
				if what == "clear" {
					srv.clearAll()
				} else {
					screen.setLocked(true)
				}
			})
			addSecretWantOK(t, reply, "MINE", false)
			addSecretWantAudited(t, "MINE")
			if got := addSecretProfile(t); got != before {
				t.Errorf("the profile changed: %q", got)
			}
		})
	}
}

func TestAddSecret_NameOf128Characters(t *testing.T) {
	srv, _ := pickerServer(t)
	pickerOp(t, nil)
	name := strings.Repeat("N", 128)
	addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"name": name}), name, true)
}

func TestAddSecret_OpFailures(t *testing.T) {
	for code, err := range map[string]error{
		"not_signed_in": fmt.Errorf("%w\n  op said: x", errNotSignedIn),
		"timeout":       fmt.Errorf("op: no answer: %w", context.DeadlineExceeded),
		"app_missing":   errAppMissing,
		"op_failed":     errors.New(`exit status 1: {"value":"LEAK-MARKER"}`),
	} {
		srv, log := pickerServer(t, "OWN=op://Work/x/y")
		pickerOp(t, func(context.Context) error { return err })
		reply := addSecretCall(t, srv, nil)
		addSecretWantRefused(t, reply, code, "OWN=op://Work/x/y\n")
		pickerWantNoLeak(t, code, reply, log)
	}
}

func TestAddSecret_Audit(t *testing.T) {
	srv, _ := pickerServer(t)
	callerAgentStub(t, srv, callerAgentClaude)
	pickerOp(t, nil)
	addSecretCall(t, srv, nil)
	rows := pickerAuditRows(t)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %v", rows)
	}
	for key, want := range map[string]any{"mode": "add", "vault": "vlt1", "item_id": "itm1", "item": "GITLAB_TOKEN"} {
		if rows[0][key] != want {
			t.Errorf("%s = %v, want %v", key, rows[0][key], want)
		}
	}
	statusWantAbsent(t, rows[0], "error", "cached")
	callerAgentWant(t, "add", auditRows(t)[0], callerAgentClaude)
	if text := pickerAuditLog(t); strings.Contains(text, "GitLab") || strings.Contains(text, "credential") {
		t.Errorf("the audit log names the item or its field: %s", text)
	}
}

// A clear or a lock after the check that follows `op`, before the reply. (Here
// and not in picker_test.go, although it is about the picker's requests.)
func TestAddSecret_PickerReplyIsWithheld(t *testing.T) {
	for _, line := range []string{pickerVaults, pickerItems, pickerFields} {
		for _, code := range []string{"cleared", "locked"} {
			t.Run(code+" "+line, func(t *testing.T) {
				srv, screen, _ := lockPolicyServer(t)
				atReply := func() {
					if code == "cleared" {
						srv.clearAll()
					} else {
						screen.setLocked(true)
					}
				}
				pickerOp(t, func(context.Context) error {
					// the first look at the screen from now on is runOpExclusive's
					screen.set(func(f *lockPolicyScreen) {
						f.onQuery = func() { screen.set(func(f *lockPolicyScreen) { f.onQuery = atReply }) }
					})
					return nil
				})
				pickerWantCode(t, line, wireCall(t, srv, line), code) // and no list
				if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["error"] != code {
					t.Errorf("audit rows = %v", rows)
				}
			})
		}
	}
}

// What `fields` suggests, `add` accepts, however long the title is.
func TestAddSecret_AcceptsTheSuggestedName(t *testing.T) {
	x := strings.Repeat("X", 200)
	for _, tc := range []struct{ name, title, want string }{
		{"long", x, x[:128]},
		{"exactly as long as allowed", x[:128], x[:128]},
		{"collision", x[:127] + "Y", x[:126]},
		{"collision of the shorter one too", x[:120] + "ABCDEFGH", x[:120] + "ABCDEF_2"},
		{"underscore at the cut", x[:127] + " " + x, x[:127]},
		{"digit first", "1" + x, "_1" + x[:126]},
		{"a name opload never exports", "opload " + x, "OP_OPLOAD_" + x[:118]},
		{"no letter of a name at the cut", x[:127] + "日本語" + x, x[:127]},
		{"an umlaut at the cut", x[:127] + "ü" + x, x[:127] + "U"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t,
				"A=op://Work/x/y", x[:127]+"Y=op://Work/x/y1",
				x[:120]+"ABCDEFGH=op://Work/x/y2", x[:120]+"ABCDEF=op://Work/x/y3")
			pickerAnswer(t, strings.Replace(pickerItemJSON, "GitLab deploy token", tc.title, 1))
			name, _ := wireCall(t, srv, pickerFields)["suggested_name"].(string)
			if name != tc.want {
				t.Errorf("suggested_name = %q (%d), want %q (%d)", name, len(name), tc.want, len(tc.want))
			}
			addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"name": name}), name, true)
		})
	}
}

// addSecretSteeringNames are variables that make other programs run commands or
// load code. `rename` must refuse them as a new name too.
var addSecretSteeringNames = []string{
	"GIT_SSH_COMMAND", "git_ssh_command", "GIT_PAGER", "git_pager", "GIT_EDITOR", "GIT_SEQUENCE_EDITOR",
	"GIT_EXTERNAL_DIFF", "GIT_PROXY_COMMAND", "GIT_ASKPASS", "SSH_ASKPASS", "SUDO_ASKPASS",
	"EDITOR", "VISUAL", "PAGER", "MANPAGER", "LESSOPEN", "LESSCLOSE", "BROWSER",
	"NODE_OPTIONS", "PYTHONPATH", "PYTHONSTARTUP", "PERL5LIB", "PERL5OPT", "RUBYLIB", "RUBYOPT", "JAVA_TOOL_OPTIONS",
	"BASH_ENV", "ENV", "PROMPT_COMMAND",
}

// Those, and the variables the agent hands to `op`, some of which change whom a
// program trusts.
func TestAddSecret_SteeringNamesRefused(t *testing.T) {
	for _, name := range slices.Concat(addSecretSteeringNames, []string{"OP_SESSION_x"}, agentEnvNames) {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t, "OWN=op://Work/x/y")
			before := addSecretProfile(t)
			calls := pickerOp(t, nil)
			addSecretWantRefused(t, addSecretCall(t, srv, map[string]string{"name": name}), "bad_request", before)
			if n := len(calls.all()); n != 0 {
				t.Errorf("%d op calls", n)
			}

			// an item with that title gets a name that `add` takes
			pickerAnswer(t, strings.Replace(pickerItemJSON, "GitLab deploy token", name, 1))
			suggested, _ := wireCall(t, srv, pickerFields)["suggested_name"].(string)
			if suggested != "OP_"+strings.ToUpper(name) {
				t.Errorf("suggested_name = %q", suggested)
			}
			addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"name": suggested}), suggested, true)
		})
	}
}

// Only the directory of the agent's own profile is created: the menu bar app
// needs that on a new Mac.
func TestAddSecret_MissingDirectory(t *testing.T) {
	for _, named := range []bool{true, false} {
		t.Run(fmt.Sprintf("default profile, named %v", named), func(t *testing.T) {
			srv, _ := pickerServer(t)
			pickerOp(t, nil)
			path := filepath.Join(t.TempDir(), "opload", "profile.env")
			t.Setenv("OPLOAD_PROFILE", path)
			change := map[string]string{}
			if named {
				change["profile"] = path
			}
			addSecretWantOK(t, addSecretCall(t, srv, change), "GITLAB_TOKEN", true)
			if got := addSecretRead(t, path); got != profileHeader+"\n"+addSecretEntry {
				t.Errorf("profile = %q", got)
			}
		})
	}
	t.Run("another path", func(t *testing.T) {
		srv, _ := pickerServer(t, "OWN=op://Work/x/y")
		before := addSecretProfile(t)
		calls := pickerOp(t, nil)
		dir := t.TempDir()
		reply := addSecretCall(t, srv, map[string]string{"profile": filepath.Join(dir, "SENT-BYTES", "p.env")})
		addSecretWantRefused(t, reply, "bad_request", before)
		addSecretWantEmptyDir(t, dir)
		if n := len(calls.all()); n != 0 {
			t.Errorf("%d op calls", n)
		}
		if strings.Contains(fmt.Sprint(reply)+pickerAuditLog(t), "SENT-BYTES") {
			t.Error("the reply or the log repeats the path")
		}
	})
}

// An emoji can hold characters that show nothing. They do not cost the item its
// title: it is written, by `init` too, and shown without them.
func TestAddSecret_InvisibleCharactersInATitle(t *testing.T) {
	const zero = "\u200b"
	for _, tc := range []struct{ name, title, shown string }{
		{"emoji", "\u2764\ufe0f Stripe", "\u2764 Stripe"},
		{"flag", "\U0001f1ed\U0001f1fa Bank", "\U0001f1ed\U0001f1fa Bank"},
		{"flag made of tags", "\U0001f3f4\U000e0067\U000e007f England", "\U0001f3f4 England"},
		{"zero width", "x" + zero + "y", "xy"},
		{"space at the end after dropping", "x \ufe0f", "x"},
		{"space at the start after dropping", "\ufe0f x", "x"},
		{"300 characters", strings.Repeat("a", 300), strings.Repeat("a", 79) + "…"},
		{"many that show nothing", "x" + strings.Repeat(zero, 400_000), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := addSecretTokenLine
			if tc.shown != "" {
				want = "# " + tc.shown + "  [api_credential]\n" + addSecretTokenLine
			}
			srv, _ := pickerServer(t, "OWN=op://Work/x/y")
			pickerAnswer(t, strings.Replace(pickerItemJSON, "GitLab deploy token", tc.title, 1))
			addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", true)
			if got := addSecretProfile(t); got != "OWN=op://Work/x/y\n\n"+want {
				t.Errorf("add wrote %d bytes: %.200q", len(got), got)
			}
			if entries, err := loadProfile(); err != nil || len(entries) != 2 {
				t.Fatalf("%d entries, err = %v", len(entries), err)
			}
			if got, _ := statusEntry(t, srv, "GITLAB_TOKEN")["title"].(string); got != tc.shown {
				t.Errorf("title in status = %.200q, want %q", got, tc.shown)
			}

			items := []itemSummary{{ID: "itm1", Title: tc.title, Category: "API_CREDENTIAL"}}
			stubAgent(t, srv)
			_, comments := buildProfileEntries(vault{ID: "vlt1", Name: "Work"}, items, []string{"itm1"}, []profileEntry{{"GITLAB_TOKEN", "op://Work/itm1/token"}}, io.Discard)
			comment := ""
			if tc.shown != "" {
				comment = tc.shown + "  [api_credential]"
			}
			if got := comments["GITLAB_TOKEN"]; got != comment {
				t.Errorf("init's comment has %d bytes: %.200q, want %q", len(got), got, comment)
			}
		})
	}
}

// A field ID is only compared, so what shows nothing in it is no reason to refuse.
func TestAddSecret_FieldIDWithAnEmoji(t *testing.T) {
	srv, _ := pickerServer(t)
	pickerAnswer(t, addSecretItemHead+`{"id":"k\u2764\ufe0f","label":"token","type":"CONCEALED","value":"v"}]}`)
	addSecretWantOK(t, addSecretCall(t, srv, map[string]string{"field": "k\u2764\ufe0f"}), "GITLAB_TOKEN", true)
}

// An entry that would make the profile too large to be read is refused.
func TestAddSecret_ProfileWouldGrowTooLarge(t *testing.T) {
	const line = "OWN=op://Work/x/y"
	srv, _ := pickerServer(t, "#"+strings.Repeat("x", maxProfileSize-len(line)-10), line)
	pickerOp(t, nil)
	before := addSecretProfile(t)
	reply := addSecretCall(t, srv, nil)
	pickerWantCode(t, "add", reply, "bad_profile")
	statusWantAbsent(t, reply, "name", "added")
	if text, _ := reply["error"].(string); !strings.Contains(text, "would grow past the limit of 1 MiB") {
		t.Errorf("error = %q", text)
	}
	if addSecretProfile(t) != before {
		t.Error("the profile changed")
	}
	if entries, _ := statusOf(t, srv)["entries"].([]any); len(entries) != 1 {
		t.Errorf("status entries = %v, want the one from before", entries)
	}
	if rows := pickerAuditRows(t); len(rows) != 1 || rows[0]["error"] != "bad_profile" {
		t.Errorf("audit rows = %v", rows)
	}
}

// The log tells an add that wrote from one that found its entry.
func TestAddSecret_AuditSaysExisting(t *testing.T) {
	srv, _ := pickerServer(t, "OWN=op://Work/x/y")
	pickerOp(t, nil)
	addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", true)
	addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", false)
	addSecretWantRefused(t, addSecretCall(t, srv, map[string]string{"field": "nope"}), "bad_request", addSecretProfile(t))
	rows := pickerAuditRows(t)
	if len(rows) != 3 {
		t.Fatalf("audit rows = %v", rows)
	}
	statusWantAbsent(t, rows[0], "existing")
	if rows[1]["existing"] != true {
		t.Errorf("audit row of the second add = %v, want existing", rows[1])
	}
	statusWantAbsent(t, rows[2], "existing")
}

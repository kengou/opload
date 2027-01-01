package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"opload/touchid"
)

var goldenUpdate = flag.Bool("update", false, "rewrite the golden files in testdata/wire")

// goldenDir holds one JSON file per kind of output. The Swift contract test of
// the app decodes the same files.
var goldenDir = filepath.Join("testdata", "wire")

// goldenTime is what stubNow is given in every golden test.
var goldenTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// goldenCaller is the caller that the goldens show.
var goldenCaller = callerInfo{
	PID: 4343, PPID: 4300, Actor: "claude", Via: "release.sh", Context: "in iTerm2", Trace: traceTraced,
}

// goldenPaths maps the paths of this test run, longest first, to the ones a
// golden shows. Paths that are already an example's are left alone.
func goldenPaths(t *testing.T) (pairs [][2]string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	const example = "/Users/example"
	for _, p := range [][2]string{
		{os.Getenv("OPLOAD_PROFILE"), example + "/.config/opload/" + profileFileName},
		{os.Getenv("OPLOAD_AUDIT_LOG"), example + "/.local/state/opload"},
		{os.Getenv("OPLOAD_RUNTIME_DIR"), example + "/run/opload"},
		{os.Getenv("XDG_CONFIG_HOME"), example + "/.config"},
		{os.Getenv("XDG_STATE_HOME"), example + "/.local/state"},
		{home, example},
	} {
		if len(p[0]) > 1 && !strings.HasPrefix(p[0], example) {
			pairs = append(pairs, p)
		}
	}
	slices.SortStableFunc(pairs, func(a, b [2]string) int { return len(b[0]) - len(a[0]) })
	return pairs
}

// goldenJSON compares v, as indented JSON, with testdata/wire/<name>.json, or
// writes that file under -update. Paths of this test run are replaced by
// example ones; everything else that varies is the caller's to pin.
func goldenJSON(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	got = append(got, '\n')
	for _, p := range goldenPaths(t) {
		got = bytes.ReplaceAll(got, []byte(p[0]), []byte(p[1]))
	}
	path := filepath.Join(goldenDir, name+".json")
	if *goldenUpdate {
		if err := os.MkdirAll(goldenDir, 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (create it with: go test -run Wire . -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs (accept with: go test -run Wire . -update)\n got: %s\nwant: %s", path, got, want)
	}
}

// goldenReply is goldenJSON for what the agent sends for resp: the line comes
// from the real reply function, with the agent's own pid, start time and `op`
// path pinned.
func goldenReply(t *testing.T, name string, resp agentResponse) {
	t.Helper()
	if resp.Status != nil {
		st := *resp.Status // the caller's stays as it is
		st.PID = 4242
		st.StartedAt = goldenTime.Format(time.RFC3339)
		resp.Status = &st
	}
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		(&agentServer{logOut: io.Discard}).reply(server, resp)
	}()
	line, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatalf("golden %s: read reply: %v", name, err)
	}
	goldenJSON(t, name, json.RawMessage(line))
}

// goldenServer is newTestServer with a pinned clock and reads answering from
// reads: a value, or the error of the read. A reference that is not in reads
// fails as a missing item does.
func goldenServer(t *testing.T, reads map[string]any, entries ...string) *agentServer {
	t.Helper()
	stubNow(t, goldenTime)
	srv := newTestServer(t, entries...)
	srv.logOut = io.Discard
	srv.watch.setStatus(lockWatchInactive) // as on a Mac
	stubOp(t, func(args ...string) ([]byte, error) {
		ref := args[len(args)-1]
		switch v := reads[ref].(type) {
		case string:
			return []byte(v + "\n"), nil
		case error:
			return nil, v
		default:
			return nil, errors.New("the vault has no such item")
		}
	})
	return srv
}

func TestWire_Goldens(t *testing.T) {
	const (
		deploy = "op://Work/deploy/token"
		jira   = "op://Work/jira/token"
		mail   = "op://Work/mail/password"
	)
	profile := []string{"DEPLOY_TOKEN=" + deploy, "JIRA_TOKEN=" + jira, "MAIL_PASSWORD=" + mail}
	all := map[string]any{deploy: "dummy-value", jira: "dummy-value", mail: "dummy-value"}
	one := map[string]any{deploy: "dummy-value"}
	signedOut := errNotSignedIn
	warm := agentRequest{Op: agentOpWarm}
	refresh := agentRequest{Op: agentOpRefresh}
	get := agentRequest{Op: agentOpGet, Name: "DEPLOY_TOKEN"}

	for _, tc := range []struct {
		name   string
		reads  map[string]any
		before []agentRequest // sent first, their replies are not looked at
		req    agentRequest
	}{
		{name: "warm_ok", reads: all, req: warm},
		{name: "warm_noop", reads: all, before: []agentRequest{warm}, req: warm},
		{name: "warm_partial", reads: one, req: warm},
		{name: "warm_all_failed", req: warm},
		{name: "refresh_ok", reads: all, req: refresh},
		// two references fail on their own
		{name: "refresh_partial", reads: map[string]any{deploy: "dummy-value", jira: errors.New("no such item")}, req: refresh},
		{name: "refresh_all_failed", reads: map[string]any{deploy: signedOut}, req: refresh},
		{name: "export_partial", reads: one, req: agentRequest{Op: agentOpExport}},
		{name: "get_ok", reads: all, req: get},
		{name: "get_unknown_name", reads: all, req: agentRequest{Op: agentOpGet, Name: "NOPE"}},
		{name: "get_not_signed_in", reads: map[string]any{deploy: signedOut}, req: get},
		{name: "unknown_op", req: agentRequest{Op: "frobnicate"}},
		{name: "clear_ok", reads: all, before: []agentRequest{warm}, req: agentRequest{Op: agentOpClear, Source: clearManual}},
		{name: "clear_ignored", reads: all, before: []agentRequest{warm}, req: agentRequest{Op: agentOpClear, Source: clearScreenLock}},
		{name: "clear_bad_source", req: agentRequest{Op: agentOpClear, Source: "frobnicate"}},
		{name: "cancel_idle", reads: all, before: []agentRequest{warm}, req: agentRequest{Op: agentOpCancel}},
		{name: "stop", req: agentRequest{Op: agentOpStop}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := goldenServer(t, tc.reads, profile...)
			for _, req := range tc.before {
				srv.handle(req)
			}
			goldenReply(t, tc.name, srv.handle(tc.req))
		})
	}

	t.Run("get_no_profile", func(t *testing.T) {
		srv := goldenServer(t, nil, profile...)
		if err := os.Remove(os.Getenv("OPLOAD_PROFILE")); err != nil {
			t.Fatal(err)
		}
		goldenReply(t, "get_no_profile", srv.handle(get))
	})

	t.Run("locked", func(t *testing.T) {
		screen := lockPolicyStub(t)
		srv := goldenServer(t, all, profile...)
		srv.clearOn = clearPolicy{lock: true}
		if err := srv.startWatching(); err != nil {
			t.Fatal(err)
		}
		screen.setLocked(true)
		goldenReply(t, "get_locked", srv.handle(get))
		screen.onEnd(errors.New("the watch ended"))
		goldenReply(t, "status_lock_inactive", srv.handle(agentRequest{Op: agentOpStatus}))
	})

	// The cancel arrives while `op` reads the first entry.
	t.Run("cancel", func(t *testing.T) {
		srv := goldenServer(t, nil, profile...)
		var cancel agentResponse
		stubOp(t, func(...string) ([]byte, error) {
			cancel = srv.handle(agentRequest{Op: agentOpCancel})
			return []byte("dummy-value\n"), nil
		})
		resp := srv.handle(warm)
		waitForCall(srv) // the cancel above is made from inside the call
		goldenReply(t, "warm_cancelled", resp)
		goldenReply(t, "cancel_ok", cancel)
	})

	t.Run("status", func(t *testing.T) {
		goldenStatus(t, append([]string{"# GitLab deploy token  [api_credential]"}, profile...),
			map[string]any{deploy: "dummy-value", jira: errors.New("no such item")}, all)
	})

	// Every field set, so that a new one with omitempty cannot hide.
	t.Run("full_response", func(t *testing.T) {
		var resp agentResponse
		goldenFill(reflect.ValueOf(&resp).Elem())
		goldenReply(t, "full_response", resp)
	})
}

// One audit entry per mode, as the agent appends it to the log.
func TestWire_AuditGoldens(t *testing.T) {
	const ref = "op://Work/deploy/token"
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpRefresh, agentOpClear} {
		srv := goldenServer(t, map[string]any{ref: "dummy-value"}, "DEPLOY_TOKEN="+ref)
		stubUsername(t, "example")
		srv.handle(agentRequest{
			Op: op, Name: "DEPLOY_TOKEN", Source: clearManual,
			ClientPID: 999999, ClientPPID: 999998, ClientPName: "zsh", // the kernel's numbers win
			caller: goldenCaller,
		})
		log, err := os.ReadFile(filepath.Join(os.Getenv("OPLOAD_AUDIT_LOG"), "access-2026-01-02.log"))
		if err != nil {
			t.Fatal(err)
		}
		if n := bytes.Count(log, []byte("\n")); n != 1 {
			t.Fatalf("%s: %d audit entries, want 1", op, n)
		}
		name := "audit_" + op
		if op == agentOpRefresh {
			name = "audit_reload" // the mode it logs
		}
		goldenJSON(t, name, json.RawMessage(log))
	}

	srv := goldenServer(t, map[string]any{ref: "dummy-value"}, "DEPLOY_TOKEN="+ref)
	srv.handle(agentRequest{
		Op: agentOpGet, Name: "DEPLOY_TOKEN",
		ClientPID: 4343, ClientPPID: 4300, ClientPName: "zsh",
		caller: callerInfo{Trace: traceUntraceable},
	})
	log, err := os.ReadFile(filepath.Join(os.Getenv("OPLOAD_AUDIT_LOG"), "access-2026-01-02.log"))
	if err != nil {
		t.Fatal(err)
	}
	goldenJSON(t, "audit_untraceable", json.RawMessage(log))

	var full auditEntry
	goldenFill(reflect.ValueOf(&full).Elem())
	goldenJSON(t, "audit_full", full)
}

// The audit entry of a cancel that ended a load and of one that found none.
func TestWire_CancelAuditGoldens(t *testing.T) {
	srv := goldenServer(t, nil, "DEPLOY_TOKEN=op://Work/deploy/token")
	stubUsername(t, "example")
	cancel := agentRequest{Op: agentOpCancel, ClientPName: "Opload", caller: goldenCaller}
	stubOp(t, func(...string) ([]byte, error) {
		srv.handle(cancel)
		return []byte("dummy-value\n"), nil
	})
	srv.handle(agentRequest{Op: agentOpWarm, caller: goldenCaller})
	waitForCall(srv)
	srv.handle(cancel)
	lines := slices.DeleteFunc(slices.Collect(strings.Lines(pickerAuditLog(t))), func(line string) bool {
		return !strings.Contains(line, `"mode":"cancel"`)
	})
	if len(lines) != 2 {
		t.Fatalf("%d audit entries of a cancel, want 2", len(lines))
	}
	goldenJSON(t, "audit_cancel", json.RawMessage(lines[0]))
	goldenJSON(t, "audit_cancel_idle", json.RawMessage(lines[1]))
}

// The requests of the app's picker, with their audit entries.
func TestWire_PickerGoldens(t *testing.T) {
	vaults := agentRequest{Op: agentOpVaults}
	items := agentRequest{Op: agentOpItems, Vault: "vlt1"}
	fields := agentRequest{Op: agentOpFields, Vault: "vlt1", Item: "itm1"}
	signedOut := errNotSignedIn
	for _, tc := range []struct {
		name  string
		req   agentRequest
		opErr error
		out   string // what `op` prints, when it is not pickerOp's answer
		audit string // the golden of the audit entry, if any
	}{
		{name: "vaults_ok", req: vaults, audit: "audit_vaults"},
		{name: "vaults_not_signed_in", req: vaults, opErr: signedOut},
		{name: "items_ok", req: items, audit: "audit_items"},
		{name: "items_empty", req: items, out: "[]"},
		{name: "items_bad_request", req: agentRequest{Op: agentOpItems, Vault: "--help"}},
		{name: "fields_ok", req: fields, audit: "audit_fields"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := goldenServer(t, nil, "DEPLOY_TOKEN=op://Work/itm1/token")
			stubUsername(t, "example")
			pickerOp(t, func(context.Context) error { return tc.opErr })
			if tc.out != "" {
				pickerAnswer(t, tc.out)
			}
			tc.req.ClientPName, tc.req.caller = "Opload", goldenCaller
			goldenReply(t, tc.name, srv.handle(tc.req))
			if tc.audit != "" {
				goldenJSON(t, tc.audit, json.RawMessage(pickerAuditLog(t)))
			}
		})
	}
}

// The request that writes the profile, with its audit entry.
func TestWire_AddGoldens(t *testing.T) {
	for _, tc := range []struct{ name, entry, audit string }{
		{name: "add_ok", entry: "DEPLOY_TOKEN=op://Work/deploy/token", audit: "audit_add"},
		{name: "add_existing", entry: "DEPLOY_TOKEN=op://Work/itm1/token"},
		{name: "add_name_taken", entry: "GITLAB_TOKEN=op://Work/deploy/token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := goldenServer(t, nil, tc.entry)
			stubUsername(t, "example")
			pickerOp(t, nil)
			goldenReply(t, tc.name, srv.handle(agentRequest{
				Op: agentOpAdd, Vault: "vlt1", Item: "itm1", Field: "credential", Name: "GITLAB_TOKEN",
				ClientPName: "Opload", caller: goldenCaller,
			}))
			if tc.audit != "" {
				goldenJSON(t, tc.audit, json.RawMessage(pickerAuditLog(t)))
			}
		})
	}
}

// The requests that edit an entry of the profile, with their audit entries: each
// with a change and without one.
func TestWire_EditGoldens(t *testing.T) {
	remove := agentRequest{Op: agentOpRemove, Name: "GITLAB_TOKEN"}
	rename := agentRequest{Op: agentOpRename, Name: "GITLAB_TOKEN", NewName: "DEPLOY_TOKEN"}
	for _, tc := range []struct {
		name, entry string
		req         agentRequest
		audit       string
	}{
		{"remove_ok", "GITLAB_TOKEN=op://Work/itm1/token", remove, "audit_remove"},
		{"remove_missing", "DEPLOY_TOKEN=op://Work/itm1/token", remove, "audit_remove_missing"},
		{"rename_ok", "GITLAB_TOKEN=op://Work/itm1/token", rename, "audit_rename"},
		{"rename_noop", "DEPLOY_TOKEN=op://Work/itm1/token", rename, "audit_rename_noop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := goldenServer(t, nil, tc.entry)
			stubUsername(t, "example")
			tc.req.Profile = os.Getenv("OPLOAD_PROFILE")
			tc.req.ClientPName, tc.req.caller = "Opload", goldenCaller
			goldenReply(t, tc.name, srv.handle(tc.req))
			goldenJSON(t, tc.audit, json.RawMessage(pickerAuditLog(t)))
		})
	}
}

// A profile that somebody else changed: what status says, what the two answers to
// it say and leave in the log, and the entry of a user who did not confirm.
func TestWire_ProfileChangeGoldens(t *testing.T) {
	const deploy, jira = "op://Work/deploy/token", "op://Work/jira/token"
	changed := func(t *testing.T) (*agentServer, string) {
		t.Helper()
		srv := goldenServer(t, map[string]any{deploy: "dummy-value"}, "DEPLOY_TOKEN="+deploy, "OLD_TOKEN=op://Work/old/token")
		stubUsername(t, "example")
		path := os.Getenv("OPLOAD_PROFILE")
		srv.handle(agentRequest{Op: agentOpGet, Name: "DEPLOY_TOKEN"})
		if err := os.WriteFile(path, []byte("DEPLOY_TOKEN=op://Work/other/token\nJIRA_TOKEN="+jira+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir()) // without the row of the load
		return srv, path
	}
	t.Run("noticed", func(t *testing.T) {
		srv, path := changed(t)
		goldenReply(t, "status_profile_changed", srv.handle(agentRequest{Op: agentOpStatus, Profile: path}))
		srv.noteProfileChange()
		var row auditEntry
		if err := json.Unmarshal([]byte(pickerAuditLog(t)), &row); err != nil {
			t.Fatal(err)
		}
		row.PID, row.PPID, row.PName = 4242, 1, "launchd" // the agent's own
		goldenJSON(t, "audit_profile_changed", row)
	})
	for _, tc := range []struct{ name, op, audit string }{
		{"use_profile_ok", agentOpUseProfile, "audit_use_profile"},
		{"restore_profile_ok", agentOpRestoreProfile, "audit_restore_profile"},
		{"use_profile_not_confirmed", agentOpUseProfile, "audit_use_profile_not_confirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, path := changed(t)
			pickerOp(t, nil) // for the titles in the question
			if tc.name == "use_profile_not_confirmed" {
				stubPresence(t, touchid.ErrDeclined)
			}
			goldenReply(t, tc.name, srv.handle(agentRequest{Op: tc.op, Profile: path, ClientPName: "Opload", caller: goldenCaller}))
			_, last, _ := strings.Cut("\n"+strings.TrimSpace(pickerAuditLog(t)), "\n")
			goldenJSON(t, tc.audit, json.RawMessage(last[strings.LastIndex(last, "\n")+1:]))
		})
	}
}

// goldenCodes is every code constant by its name: `code...` is an error_code of
// a reply, `startCode...` a code of `agent start`. TestWire_CodeGolden fails for
// a constant that is declared with them and is not here.
var goldenCodes = map[string]string{
	"codeNotSignedIn":      codeNotSignedIn,
	"codeTimeout":          codeTimeout,
	"codeNoProfile":        codeNoProfile,
	"codeBadProfile":       codeBadProfile,
	"codeEmptyProfile":     codeEmptyProfile,
	"codeUnknownOp":        codeUnknownOp,
	"codeUnknownName":      codeUnknownName,
	"codeOpFailed":         codeOpFailed,
	"codeAppMissing":       codeAppMissing,
	"codeUnreachable":      codeUnreachable,
	"codeNoAccount":        codeNoAccount,
	"codePromptOpen":       codePromptOpen,
	"codeProfileChanged":   codeProfileChanged,
	"codeOtherProfile":     codeOtherProfile,
	"codeNotConfirmed":     codeNotConfirmed,
	"codeBadSettings":      codeBadSettings,
	"codeCleared":          codeCleared,
	"codeCancelled":        codeCancelled,
	"codeBadRequest":       codeBadRequest,
	"codeNameTaken":        codeNameTaken,
	"codeInternal":         codeInternal,
	"codeLocked":           codeLocked,
	"codeLockWatch":        codeLockWatch,
	"startCodeFailed":      startCodeFailed,
	"startCodeBadSettings": startCodeBadSettings,
	"startCodeLockWatch":   startCodeLockWatch,
}

var goldenCodeName = regexp.MustCompile(`^(code|startCode)[A-Z]`)

// declaredCodes returns the names of the code constants of the package's
// sources, those of files for other systems included, sorted: every constant of
// a const declaration in which one is named like a code.
func declaredCodes(t *testing.T) (names []string) {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			decl, ok := n.(*ast.GenDecl)
			if !ok || decl.Tok != token.CONST {
				return true
			}
			var declared []string
			for _, spec := range decl.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range value.Names {
						declared = append(declared, name.Name)
					}
				}
			}
			if slices.ContainsFunc(declared, goldenCodeName.MatchString) {
				names = append(names, declared...)
			}
			return false
		})
	}
	slices.Sort(names)
	return names
}

// The codes the app may branch on.
func TestWire_CodeGolden(t *testing.T) {
	declared, listed := declaredCodes(t), slices.Sorted(maps.Keys(goldenCodes))
	if !slices.Equal(declared, listed) {
		t.Fatalf("goldenCodes differs from the constants of the sources\ndeclared: %v\n  listed: %v", declared, listed)
	}
	var codes struct {
		ErrorCodes []string `json:"error_codes"`
		StartCodes []string `json:"start_codes"`
	}
	for name, code := range goldenCodes {
		if strings.HasPrefix(name, "startCode") {
			codes.StartCodes = append(codes.StartCodes, code)
		} else {
			codes.ErrorCodes = append(codes.ErrorCodes, code)
		}
	}
	slices.Sort(codes.ErrorCodes)
	slices.Sort(codes.StartCodes)
	goldenJSON(t, "codes", codes)
}

// One request per operation the app sends, with the values the Swift contract
// test uses too.
func TestWire_RequestGoldens(t *testing.T) {
	const profile = "/Users/example/.config/opload/" + profileFileName
	var written []string
	for _, req := range []agentRequest{
		{Op: agentOpStatus, Profile: profile},
		{Op: agentOpWarm, Profile: profile},
		{Op: agentOpRefresh, Profile: profile},
		{Op: agentOpClear, Source: clearManual},
		{Op: agentOpCancel},
		{Op: agentOpStop},
		{Op: agentOpVaults, Profile: profile},
		{Op: agentOpItems, Vault: "vlt1", Profile: profile},
		{Op: agentOpFields, Vault: "vlt1", Item: "itm1", Profile: profile},
		{Op: agentOpAdd, Vault: "vlt1", Item: "itm1", Field: "fld1", Name: "GITLAB_TOKEN", Profile: profile},
		{Op: agentOpRemove, Name: "GITLAB_TOKEN", Profile: profile},
		{Op: agentOpRename, Name: "GITLAB_TOKEN", NewName: "DEPLOY_TOKEN", Profile: profile},
		{Op: agentOpUseProfile, Profile: profile},
		{Op: agentOpRestoreProfile, Profile: profile},
		{Op: agentOpDoctor, Profile: profile},
	} {
		req.ClientPID, req.ClientPPID, req.ClientPName = 4343, 4300, "Opload"
		name := "req_" + req.Op
		written = append(written, name+".json")
		t.Run(req.Op, func(t *testing.T) {
			goldenJSON(t, name, req)
			data, err := os.ReadFile(filepath.Join(goldenDir, name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			// The agent ignores a key it does not know, so the test must not.
			var read agentRequest
			strict := json.NewDecoder(bytes.NewReader(data))
			strict.DisallowUnknownFields()
			if err := strict.Decode(&read); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			again, err := json.Marshal(read)
			if err != nil {
				t.Fatal(err)
			}
			// By value: the decoder also takes a key that differs in case.
			var want, got map[string]any
			if err := errors.Join(json.Unmarshal(data, &want), json.Unmarshal(again, &got)); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: the agent reads %v, the file has %v", name, got, want)
			}
		})
	}
	slices.Sort(written)
	var found []string
	for name := range goldenFiles(t) {
		if strings.HasPrefix(name, "req_") {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	if !slices.Equal(found, written) {
		t.Errorf("request goldens: %v, want %v", found, written)
	}
}

// goldenStatus writes the status goldens. With the reads of failing one entry
// loads and the others fail; with those of all every entry loads.
func goldenStatus(t *testing.T, profile []string, failing, all map[string]any) {
	t.Helper()
	status, warm := agentRequest{Op: agentOpStatus}, agentRequest{Op: agentOpWarm}

	srv := goldenServer(t, all, profile...)
	goldenReply(t, "status_cold", srv.handle(status))
	srv.handle(warm)
	goldenReply(t, "status_loaded", srv.handle(status))

	srv = goldenServer(t, failing, profile...)
	srv.handle(warm)
	goldenReply(t, "status_failed_entry", srv.handle(status))

	srv = goldenServer(t, nil, profile...)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	stubOp(t, func(...string) ([]byte, error) {
		close(started)
		<-release
		return nil, errNotSignedIn // fails the call
	})
	go func() {
		defer close(done)
		srv.handle(agentRequest{Op: agentOpWarm, caller: goldenCaller})
	}()
	<-started
	resp := srv.handle(status)
	close(release)
	<-done
	goldenReply(t, "status_fetching", resp)

	srv = goldenServer(t, nil, profile...)
	if err := os.Remove(os.Getenv("OPLOAD_PROFILE")); err != nil {
		t.Fatal(err)
	}
	goldenReply(t, "status_no_profile", srv.handle(status))
}

// goldenFill sets every field to a non-zero value.
func goldenFill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		goldenFill(v.Elem())
	case reflect.Struct:
		for field, f := range v.Fields() {
			if field.IsExported() { // the others are not sent
				goldenFill(f)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		goldenFill(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		goldenFill(key)
		goldenFill(elem)
		v.SetMapIndex(key, elem)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1)
	default:
		panic("golden: unhandled kind " + v.Kind().String())
	}
}

// goldenFiles returns every golden by file name.
func goldenFiles(t *testing.T) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(goldenDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no golden in %s", goldenDir)
	}
	files := make(map[string][]byte, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files[filepath.Base(path)] = data
	}
	return files
}

// goldenReplies is goldenFiles without the files that hold no agent reply.
func goldenReplies(t *testing.T) map[string][]byte {
	t.Helper()
	files := goldenFiles(t)
	maps.DeleteFunc(files, func(name string, _ []byte) bool {
		return strings.HasPrefix(name, "audit_") || strings.HasPrefix(name, "paths") || strings.HasPrefix(name, "start_") ||
			strings.HasPrefix(name, "req_") || name == "codes.json"
	})
	return files
}

// v1Response, v1Status and v1Entry are the reply types of the last release
// that spoke protocol version 1. They never change.
type v1Response struct {
	OK     bool              `json:"ok"`
	Error  string            `json:"error,omitempty"`
	Value  string            `json:"value,omitempty"`
	Values map[string]string `json:"values,omitempty"`
	Warmed int               `json:"warmed,omitempty"`
	Failed int               `json:"failed,omitempty"`
	Errors map[string]string `json:"errors,omitempty"`
	Status *v1Status         `json:"status,omitempty"`
}

type v1Status struct {
	PID             int       `json:"pid"`
	StartedAt       string    `json:"started_at"`
	Profile         string    `json:"profile"`
	TTLSeconds      int64     `json:"ttl_seconds"`
	Entries         []v1Entry `json:"entries"`
	OpBin           string    `json:"op_bin"`
	ServiceAccount  bool      `json:"service_account"`
	BiometricUnlock string    `json:"biometric_unlock"`
}

type v1Entry struct {
	Name     string `json:"name"`
	CachedAt string `json:"cached_at,omitempty"`
	Fresh    bool   `json:"fresh"`
}

// An older opload keeps working against a newer agent.
func TestWire_V1ClientDecodesEveryReply(t *testing.T) {
	for name, data := range goldenReplies(t) {
		var got v1Response
		if err := json.Unmarshal(data, &got); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var want map[string]any
		if err := json.Unmarshal(data, &want); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		wantError, _ := want["error"].(string) // absent on success
		if want["ok"] != got.OK || wantError != got.Error ||
			want["warmed"] != float64(got.Warmed) || want["failed"] != float64(got.Failed) {
			t.Errorf("%s: a version-1 client reads ok=%v error=%q warmed=%d failed=%d, the file has %v, %q, %v, %v",
				name, got.OK, got.Error, got.Warmed, got.Failed, want["ok"], wantError, want["warmed"], want["failed"])
		}
	}
}

func TestWire_EveryReplyGoldenHasProto(t *testing.T) {
	for name, data := range goldenReplies(t) {
		if !bytes.Contains(data, []byte("\n  \"proto\": 2,\n")) {
			t.Errorf("%s has no \"proto\": 2", name)
		}
	}
}

// goldenForeignPath finds a home directory that is not the example's and the
// temporary directories of a test run.
var goldenForeignPath = regexp.MustCompile(`/Users/[^/"\s]*|/home/|/var/folders/|/tmp/`)

func TestWire_GoldensLeakNothingOfThisMachine(t *testing.T) {
	for name, data := range goldenFiles(t) {
		for _, m := range goldenForeignPath.FindAllString(string(data), -1) {
			if m != "/Users/example" {
				t.Errorf("%s contains %q", name, m)
			}
		}
	}
}

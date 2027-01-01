package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func renameRequest(name, newName string) map[string]string {
	return map[string]string{"op": "rename", "name": name, "new_name": newName}
}

// renameWant checks a success, or the failure code when that is set.
func renameWant(t *testing.T, reply map[string]any, code, name string, renamed bool) {
	t.Helper()
	if code != "" {
		pickerWantCode(t, "rename", reply, code)
		statusWantAbsent(t, reply, "name", "renamed", "removed")
		return
	}
	if reply["ok"] != true || reply["name"] != name || reply["renamed"] != renamed {
		t.Errorf("ok = %v, name = %v, renamed = %v, error = %v, want name %s, renamed %v",
			reply["ok"], reply["name"], reply["renamed"], reply["error"], name, renamed)
	}
	statusWantAbsent(t, reply, "error", "error_code", "value", "values", "added", "removed")
}

func TestRenameSecret_RejectsBadRequests(t *testing.T) {
	reserved := []string{"PATH", "path", "OPLOAD_X", "LD_PRELOAD", "EDITOR", "GIT_SSH_COMMAND", "OP_SESSION_x"}
	for key, values := range map[string][]string{
		"name": profileEditBadNames, "new_name": append(reserved, profileEditBadNames...), "profile": profileEditBadPaths,
	} {
		for _, value := range values {
			t.Run(fmt.Sprintf("%s %.40q", key, value), func(t *testing.T) {
				reply := profileEditWantBadRequest(t, renameRequest("A", "B"), key, value)
				if text, _ := reply["error"].(string); !strings.HasPrefix(text, key+" ") {
					t.Errorf("error = %q, want it to name %s", text, key)
				}
			})
		}
	}
}

func TestRenameSecret_SteeringNames(t *testing.T) {
	for _, name := range addSecretSteeringNames {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t, "A=op://W/a/f", "KEEP=op://W/keep/f")
			path := os.Getenv("OPLOAD_PROFILE")
			before := addSecretProfile(t)
			reply := profileEditCall(t, srv, path, renameRequest("A", name))
			renameWant(t, reply, "bad_request", "", false)
			if text, _ := reply["error"].(string); !strings.HasPrefix(text, "new_name ") {
				t.Errorf("error = %q, want it to name new_name", text)
			}
			profileMergeRequireContent(t, path, before)

			// an entry the user wrote is loaded, and can get another name or go
			stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value", "op://W/keep/f": "dummy-value"})
			byHand := name + "=op://W/a/f\nKEEP=op://W/keep/f\n"
			profileEditWrite(t, path, byHand)
			srv.setList(nil) // as after a restart
			if resp := srv.handle(agentRequest{Op: agentOpGet, Name: name}); !resp.OK || resp.Value != "dummy-value" {
				t.Errorf("get: ok = %v, error = %q", resp.OK, resp.Error)
			}
			renameWant(t, profileEditCall(t, srv, path, renameRequest(name, "AWAY")), "", "AWAY", true)
			profileMergeRequireContent(t, path, "AWAY=op://W/a/f\nKEEP=op://W/keep/f\n")

			profileEditWrite(t, path, byHand)
			srv.setList(nil)
			removeWantOK(t, profileEditCall(t, srv, path, removeRequest(name)), name, true)
			profileMergeRequireContent(t, path, "KEEP=op://W/keep/f\n")
		})
	}
}

// The answers, by what the profile holds: at the first look, and again when the
// request gets the file. A request that would change nothing at the first look
// never waits for the file, so each case starts from an entry to rename there.
func TestRenameSecret_Answers(t *testing.T) {
	const absent = "\x00absent"
	for _, tc := range []struct {
		name, content string
		newName       string // B by default
		code          string
		renamed       bool
		want          string // the profile afterwards; empty: as before
	}{
		{name: "there, new name free", content: "A=op://W/a/f\nC=op://W/c/f\n", renamed: true, want: "B=op://W/a/f\nC=op://W/c/f\n"},
		{name: "there, new name is another entry's", content: "A=op://W/a/f\nB=op://W/b/f\n", code: "name_taken"},
		{name: "there, new name has the same reference", content: "A=op://W/a/f\nB=op://W/a/f\n", code: "name_taken"},
		{name: "there, equal names", content: "A=op://W/a/f\n", newName: "A"},
		{name: "gone, new name there", content: "B=op://W/a/f\n"},
		{name: "gone, new name there with another reference", content: "B=op://W/b/f\n"},
		{name: "neither there", content: "C=op://W/c/f\n", code: "unknown_name"},
		{name: "not there, equal names", content: "C=op://W/c/f\n", newName: "A", code: "unknown_name"},
		{name: "empty", content: "", code: "unknown_name"},
		{name: "comments only", content: "# A=op://W/a/f\n", code: "unknown_name"},
		{name: "missing", content: absent, code: "unknown_name"},
		{name: "malformed", content: "A=op://W/a/f\nLEAK-MARKER\n", code: "bad_profile"},
	} {
		newName := tc.newName
		if newName == "" {
			newName = "B"
		}
		set := func(t *testing.T, path string) {
			t.Helper()
			if tc.content != absent {
				profileEditWrite(t, path, tc.content)
			} else if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		check := func(t *testing.T, path string, reply map[string]any) {
			t.Helper()
			renameWant(t, reply, tc.code, newName, tc.renamed)
			row := map[string]any{"mode": "rename", "item": newName, "old_name": "A"}
			gone := []string{"removed"}
			if tc.renamed {
				row["renamed"], row["vault"] = true, "W"
			} else {
				gone = append(gone, "renamed", "vault")
			}
			if tc.code != "" {
				row["error"] = tc.code
			} else {
				gone = append(gone, "error")
			}
			profileEditRow(t, row, gone...)
			switch {
			case tc.content == absent:
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the profile was created: %v", err)
				}
			case tc.renamed:
				profileMergeRequireContent(t, path, tc.want)
			default:
				profileMergeRequireContent(t, path, tc.content)
			}
		}
		t.Run(tc.name+", first look", func(t *testing.T) {
			srv, _ := pickerServer(t)
			path := profileMergeFile(t, "")
			set(t, path)
			before := profileEditSnapshot(t, filepath.Dir(path))
			check(t, path, profileEditCall(t, srv, path, renameRequest("A", newName)))
			if !tc.renamed && profileEditSnapshot(t, filepath.Dir(path)) != before { // no lock file either
				t.Error("something was created")
			}
		})
		if newName == "A" {
			continue // answered at the first look, whatever it finds
		}
		t.Run(tc.name+", with the file locked", func(t *testing.T) {
			srv, _ := pickerServer(t)
			path := profileMergeFile(t, "A=op://W/a/f\n")
			line := profileEditLine(t, path, renameRequest("A", newName))
			check(t, path, profileEditWhileFileLocked(t, srv, path, line, func() { set(t, path) }))
		})
	}
}

// The same table for equal names on the entries of any look.
func TestRenameSecret_DecideEqualNames(t *testing.T) {
	entries := []profileEntry{{"A", "op://W/a/f"}}
	if e, rename, err := decideRename(entries, "A", "A"); err != nil || rename {
		t.Errorf("there: %v, %v, %v, want nothing to do", e, rename, err)
	}
	if _, rename, err := decideRename(entries, "B", "B"); rename || err == nil || pickerErrorCode(err) != "unknown_name" {
		t.Errorf("not there: %v, %v, want unknown_name", rename, err)
	}
}

func TestRenameSecret_ReferenceChangedWhileItWaited(t *testing.T) {
	const content = "A=op://W/new/f\n"
	srv, _ := pickerServer(t, "A=op://W/a/f")
	path := os.Getenv("OPLOAD_PROFILE")
	line := profileEditLine(t, path, renameRequest("A", "B"))
	reply := profileEditWhileFileLocked(t, srv, path, line, func() { profileEditWrite(t, path, content) })
	renameWant(t, reply, "bad_profile", "", false)
	if text, _ := reply["error"].(string); !strings.Contains(text, "the profile changed") {
		t.Errorf("error = %q", text)
	}
	profileMergeRequireContent(t, path, content)
	profileEditRow(t, map[string]any{"mode": "rename", "item": "B", "old_name": "A", "error": "bad_profile"}, "renamed", "vault")
}

// Nothing is created for a profile without entries.
func TestRenameSecret_NoEntries(t *testing.T) {
	dir := t.TempDir()
	for name, path := range profileEditWithoutEntry(t, dir) {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t)
			before := profileEditSnapshot(t, dir)
			renameWant(t, profileEditCall(t, srv, path, renameRequest("A", "B")), "unknown_name", "", false)
			if got := profileEditSnapshot(t, dir); got != before {
				t.Errorf("on disk:\n%swant:\n%s", got, before)
			}
		})
	}
}

func TestRenameSecret_BadProfile(t *testing.T) {
	profileEditWantBadFiles(t, renameRequest("A", "B"))
}

func TestRenameSecret_ReadOnlyProfile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	srv, _ := pickerServer(t, "A=op://W/a/f")
	path := os.Getenv("OPLOAD_PROFILE")
	before := addSecretProfile(t)
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	renameWant(t, profileEditCall(t, srv, path, renameRequest("A", "B")), "internal", "", false)
	profileMergeRequireContent(t, path, before)
	profileEditRow(t, map[string]any{"mode": "rename", "item": "B", "old_name": "A", "error": "internal"}, "renamed", "vault")
}

// Two renames that both saw the entry at their first look and wait for the file
// together: the one that gets it second decides again and finds the entry gone.
func TestRenameSecret_ConcurrentToTwoNames(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://W/a/f", "C=op://W/c/f")
	path := os.Getenv("OPLOAD_PROFILE")
	other := make(chan map[string]any, 1)
	line, otherLine := profileEditLine(t, path, renameRequest("A", "B1")), profileEditLine(t, path, renameRequest("A", "B2"))
	reply := profileEditWhileFileLocked(t, srv, path, line, func() {
		go func() { other <- wireCall(t, srv, otherLine) }()
		profileEditWaitForWriters(t, 2)
	})
	replies := map[string]map[string]any{"B1": reply, "B2": <-other}
	won, lost := "B1", "B2"
	if replies["B2"]["ok"] == true {
		won, lost = lost, won
	}
	renameWant(t, replies[won], "", won, true)
	renameWant(t, replies[lost], "unknown_name", "", false)
	profileMergeRequireContent(t, path, won+"=op://W/a/f\nC=op://W/c/f\n")
}

// The value belongs to the reference: it stays, and so does the last error.
func TestRenameSecret_KeepsTheValue(t *testing.T) {
	srv, _ := pickerServer(t, "# A item  [login]", "EDITOR=op://W/a/f", "BAD=op://W/gone/f")
	reads := stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value"})
	srv.handle(agentRequest{Op: agentOpWarm})
	path := os.Getenv("OPLOAD_PROFILE")
	entry, failed := statusEntry(t, srv, "EDITOR"), statusEntry(t, srv, "BAD")
	calls := len(*reads)

	renameWant(t, profileEditCall(t, srv, path, renameRequest("EDITOR", "MY_EDITOR")), "", "MY_EDITOR", true)
	renameWant(t, profileEditCall(t, srv, path, renameRequest("BAD", "WORSE")), "", "WORSE", true)
	profileMergeRequireContent(t, path, "# A item  [login]\nMY_EDITOR=op://W/a/f\nWORSE=op://W/gone/f\n")

	entry["name"], failed["name"] = "MY_EDITOR", "WORSE"
	if entry["fresh"] != true || entry["cached_at"] == nil || failed["last_error"] == nil {
		t.Fatalf("setup: entries = %v, %v", entry, failed)
	}
	if got := statusEntry(t, srv, "MY_EDITOR"); fmt.Sprint(got) != fmt.Sprint(entry) {
		t.Errorf("status = %v, want %v", got, entry)
	}
	if got := statusEntry(t, srv, "WORSE"); fmt.Sprint(got) != fmt.Sprint(failed) {
		t.Errorf("status = %v, want %v", got, failed)
	}
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "MY_EDITOR"}); !resp.OK || resp.Value != "dummy-value" {
		t.Errorf("get: ok = %v, error = %q", resp.OK, resp.Error)
	}
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "EDITOR"}); resp.ErrorCode != "unknown_name" {
		t.Errorf("get of the old name: code = %q", resp.ErrorCode)
	}
	if n := len(*reads); n != calls {
		t.Errorf("%d more op calls", n-calls)
	}
}

// Requests that run already are not ended and answer under the names they were
// asked for.
func TestRenameSecret_DuringALoad(t *testing.T) {
	for _, op := range clearLoadOps {
		t.Run(op, func(t *testing.T) {
			srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f")
			started, release, _ := clearBlockedOp(t, "op://W/a/f", nil)
			running := make(chan agentResponse, 1)
			go func() { running <- srv.handle(agentRequest{Op: op, Name: "A"}) }()
			<-started
			renameWant(t, profileEditCall(t, srv, os.Getenv("OPLOAD_PROFILE"), renameRequest("A", "A2")), "", "A2", true)
			close(release)
			resp := <-running
			if !resp.OK || resp.Failed != 0 {
				t.Errorf("%s: ok = %v, failed = %d, error = %q", op, resp.OK, resp.Failed, resp.Error)
			}
			if op == agentOpGet && resp.Value != "dummy-value" || op == agentOpExport && resp.Values["A"] != "dummy-value" {
				t.Errorf("%s: the value is missing", op)
			}
			if statusEntry(t, srv, "A2")["fresh"] != true {
				t.Error("A2 is not loaded")
			}
		})
	}
}

func TestRenameSecret_Audit(t *testing.T) {
	const sent = "/Users/SENT-BYTES/x"
	for name, content := range map[string]string{
		"renamed": "A=op://Work/a/f\n", "already": "B=op://Work/a/f\n", "taken": "A=op://Work/a/f\nB=op://Work/b/f\n",
		"unknown": "C=op://Work/a/f\n", "failed": "LEAK-MARKER\n",
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t)
			callerAgentStub(t, srv, callerAgentClaude)
			path := profileMergeFile(t, content)
			fields := renameRequest("A", "B")
			fields["vault"], fields["item"] = sent, "itm1"
			profileEditCall(t, srv, path, fields)
			want := map[string]any{"mode": "rename", "item": "B", "old_name": "A"}
			absent := []string{"removed"}
			if name == "renamed" {
				want["renamed"], want["vault"] = true, "Work"
			} else {
				absent = append(absent, "renamed", "vault")
			}
			profileEditRow(t, want, absent...)
			callerAgentWant(t, "rename", auditRows(t)[0], callerAgentClaude)
			for _, text := range []string{"SENT-BYTES", "itm1", "op://", filepath.Dir(path), "LEAK-MARKER"} {
				if strings.Contains(pickerAuditLog(t), text) {
					t.Errorf("the audit log holds %q", text)
				}
			}
		})
	}
}

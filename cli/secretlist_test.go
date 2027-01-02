package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"opload/touchid"
)

// stubPresence answers every question to the user with err and returns the
// reasons that were shown.
func stubPresence(t *testing.T, err error) *[]string {
	t.Helper()
	old := askPresence
	t.Cleanup(func() { askPresence = old })
	var reasons []string
	askPresence = func(_ context.Context, reason string) error {
		reasons = append(reasons, reason)
		return err
	}
	return &reasons
}

// secretListServer has loaded A and B, whose list it keeps. The references of the
// values are those 1Password would resolve.
func secretListServer(t *testing.T) (srv *agentServer, path string, asked *[]string) {
	t.Helper()
	srv = newTestServer(t, "# Item A  [login]", "A=op://W/a/f", "B=op://W/b/f")
	srv.logOut = io.Discard
	asked = new([]string)
	values := map[string]string{"op://W/a/f": "value-a", "op://W/b/f": "value-b", "op://Bank/x/f": "value-x"}
	stubOnePassword(t, &fakeOnePassword{
		resolveFn: func(_ context.Context, refs []string) (map[string]secret, error) {
			got := map[string]secret{}
			for _, ref := range refs {
				*asked = append(*asked, ref)
				if v, ok := values[ref]; ok {
					got[ref] = secret{value: v}
				} else {
					got[ref] = secret{err: errors.New("no such reference")}
				}
			}
			return got, nil
		},
		vaultsFn: func(context.Context) ([]vault, error) {
			return []vault{{ID: "vw", Name: "W"}, {ID: "vb", Name: "Bank"}}, nil
		},
		itemsFn: func(_ context.Context, vaultID string) ([]itemSummary, error) {
			if vaultID == "vb" {
				return []itemSummary{{ID: "x", Title: "Bank login"}, {ID: "z", Title: strings.Repeat("Long ", 100)}}, nil
			}
			return []itemSummary{{ID: "a", Title: "Jira"}, {ID: "b", Title: "GitLab"}, {ID: "root", Title: "Root\nCA key"}}, nil
		},
	})
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK || resp.Warmed != 2 {
		t.Fatalf("setup: %+v", resp)
	}
	*asked = nil
	return srv, os.Getenv("OPLOAD_PROFILE"), asked
}

const foreignProfile = "A=op://W/a/f\nB=op://W/b/f\nX=op://Bank/x/f\n"

func secretListNames(srv *agentServer) (names []string) {
	for _, e := range srv.handle(agentRequest{Op: agentOpStatus}).Status.Entries {
		names = append(names, e.Name)
	}
	return names
}

// While 1Password's approval lasts, a program that changes the file must not get
// a secret that nobody agreed to, by any request.
func TestSecretList_ChangedFileGivesNothing(t *testing.T) {
	for name, content := range map[string]string{
		"new entry":          foreignProfile,
		"old name, new item": "A=op://Bank/x/f\nB=op://W/b/f\n",
	} {
		t.Run(name, func(t *testing.T) {
			srv, path, asked := secretListServer(t)
			profileEditWrite(t, path, content)
			srv.handle(agentRequest{Op: agentOpClear, Source: clearManual}) // so that each must ask 1Password
			for _, req := range []agentRequest{
				{Op: agentOpGet, Name: "X"}, {Op: agentOpGet, Name: "A"}, {Op: agentOpWarm}, {Op: agentOpRefresh}, {Op: agentOpExport},
			} {
				resp := srv.handle(req)
				if resp.Value == "value-x" || slices.Contains(mapValues(resp.Values), "value-x") {
					t.Errorf("%s %s gave out the foreign secret", req.Op, req.Name)
				}
				if req.Name == "X" && resp.ErrorCode != codeUnknownName {
					t.Errorf("get X: code = %q", resp.ErrorCode)
				}
			}
			if slices.Contains(*asked, "op://Bank/x/f") {
				t.Errorf("1Password was asked for the foreign secret: %v", *asked)
			}
			if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); resp.Value != "value-a" {
				t.Errorf("A is %+v, want its old value", resp)
			}
			if names := secretListNames(srv); !slices.Equal(names, []string{"A", "B"}) {
				t.Errorf("status lists %v", names)
			}
		})
	}
	t.Run("file gone", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if resp := srv.handle(agentRequest{Op: agentOpExport}); !resp.OK || len(resp.Values) != 2 {
			t.Errorf("export: %+v", resp)
		}
	})
}

func mapValues(m map[string]string) (values []string) {
	for _, v := range m {
		values = append(values, v)
	}
	return values
}

// Another file is not used either, whatever the request.
func TestSecretList_AnotherFileIsRefused(t *testing.T) {
	srv, _, asked := secretListServer(t)
	other := filepath.Join(t.TempDir(), "other.env")
	profileEditWrite(t, other, "X=op://Bank/x/f\nA=op://W/a/f\n")
	for _, req := range []agentRequest{
		{Op: agentOpGet, Name: "X"}, {Op: agentOpGet, Name: "A"}, {Op: agentOpWarm}, {Op: agentOpRefresh}, {Op: agentOpExport},
		{Op: agentOpItems, Vault: "v"}, {Op: agentOpFields, Vault: "v", Item: "i"},
		{Op: agentOpRemove, Name: "X"}, {Op: agentOpRename, Name: "X", NewName: "Y"},
		{Op: agentOpUseProfile}, {Op: agentOpRestoreProfile},
	} {
		req.Profile = other
		if resp := srv.handle(req); resp.OK || resp.ErrorCode != codeOtherProfile {
			t.Errorf("%s %s: ok = %v, code = %q, want %s", req.Op, req.Name, resp.OK, resp.ErrorCode, codeOtherProfile)
		}
	}
	if len(*asked) > 0 {
		t.Errorf("1Password was asked for %v", *asked)
	}
	if st := srv.handle(agentRequest{Op: agentOpStatus, Profile: other}).Status; st.Profile == other || len(st.Entries) != 2 {
		t.Errorf("status is about %s with %d entries", st.Profile, len(st.Entries))
	}
}

// Before anything is approved the file is the list, and edits count at once.
func TestSecretList_NotKeptBeforeAnApproval(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	path := os.Getenv("OPLOAD_PROFILE")
	stubOnePassword(t, &fakeOnePassword{connectFn: func(context.Context) error { return errNotSignedIn }})
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); resp.ErrorCode != codeNotSignedIn {
		t.Fatalf("setup: %+v", resp)
	}
	if srv.heldList() != nil {
		t.Fatal("a refused approval fixed the list")
	}
	profileEditWrite(t, path, "N=op://W/n/f\n")
	if names := secretListNames(srv); !slices.Equal(names, []string{"N"}) {
		t.Errorf("status lists %v", names)
	}
}

// Before approval the file may change on every request. Failed attempts must
// not accumulate errors for all the profiles the agent has ever seen.
func TestSecretList_FailedApprovalsKeepOnlyCurrentErrors(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	path := os.Getenv("OPLOAD_PROFILE")
	stubOnePassword(t, &fakeOnePassword{connectFn: func(context.Context) error { return errNotSignedIn }})
	for _, ref := range []string{"op://W/a/f", "op://W/b/f"} {
		profileEditWrite(t, path, "A="+ref+"\n")
		if resp := srv.handle(agentRequest{Op: agentOpWarm}); resp.ErrorCode != codeNotSignedIn {
			t.Fatal(resp.ErrorCode)
		}
		if len(srv.lastErrors) != 1 || srv.lastErrors[ref].code != codeNotSignedIn {
			t.Errorf("kept errors for %d references, want just this one", len(srv.lastErrors))
		}
	}
	profileEditWrite(t, path, "A=op://W/c/f\n")
	srv.holdList(path)
	if len(srv.lastErrors) != 0 {
		t.Errorf("kept %d errors outside the approved profile", len(srv.lastErrors))
	}
}

// The approval is given with the first request of any kind, and also when the
// request it was for has ended: from then on the file does not count.
func TestSecretList_KeptFromTheApprovalOn(t *testing.T) {
	t.Run("a list of vaults", func(t *testing.T) {
		srv := newTestServer(t, "A=op://W/a/f")
		srv.logOut = io.Discard
		stubOnePassword(t, &fakeOnePassword{vaultsFn: func(context.Context) ([]vault, error) { return nil, nil }})
		if resp := srv.handle(agentRequest{Op: agentOpVaults}); !resp.OK {
			t.Fatalf("setup: %+v", resp)
		}
		profileEditWrite(t, os.Getenv("OPLOAD_PROFILE"), foreignProfile)
		if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "X"}); resp.ErrorCode != codeUnknownName {
			t.Errorf("get X: %+v", resp)
		}
	})
	t.Run("a late approval", func(t *testing.T) {
		srv := newTestServer(t, "A=op://W/a/f")
		srv.logOut = io.Discard
		prompt, approve := make(chan struct{}), make(chan struct{})
		stubOnePassword(t, &fakeOnePassword{connectFn: func(context.Context) error {
			close(prompt)
			<-approve
			return nil
		}})
		answered := make(chan agentResponse, 1)
		go func() { answered <- srv.handle(agentRequest{Op: agentOpWarm}) }()
		<-prompt
		srv.handle(agentRequest{Op: agentOpCancel})
		<-answered
		close(approve)
		waitForCall(srv)
		if srv.heldList() == nil {
			t.Error("the list is not kept although 1Password let the agent in")
		}
	})
}

// The request read the file before the prompt; by the approval it is another one.
func TestSecretList_FileChangesDuringThePrompt(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "X=op://Bank/x/f")
	srv.logOut = io.Discard
	path := os.Getenv("OPLOAD_PROFILE")
	var asked []string
	stubOnePassword(t, &fakeOnePassword{
		connectFn: func(context.Context) error {
			profileEditWrite(t, path, "A=op://W/a/f\n")
			return nil
		},
		resolveFn: func(_ context.Context, refs []string) (map[string]secret, error) {
			asked = append(asked, refs...)
			return map[string]secret{"op://W/a/f": {value: "value-a"}, "op://Bank/x/f": {value: "value-x"}}, nil
		},
	})
	resp := srv.handle(agentRequest{Op: agentOpExport})
	if !slices.Equal(asked, []string{"op://W/a/f"}) || resp.Values["A"] != "value-a" || resp.Values["X"] != "" || resp.Errors["X"] == "" {
		t.Errorf("asked %v, answer %+v", asked, resp)
	}
}

func TestSecretList_StatusTellsTheChange(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          profileChanges
	}{
		{"added", foreignProfile, profileChanges{Added: []string{"X"}, Usable: true}},
		{"removed", "A=op://W/a/f\n", profileChanges{Removed: []string{"B"}, Usable: true}},
		{"another item", "A=op://Bank/x/f\nB=op://W/b/f\n", profileChanges{Changed: []string{"A"}, Usable: true}},
		{"emptied", "", profileChanges{Removed: []string{"A", "B"}}},
		{"broken", "A=LEAK-MARKER\n", profileChanges{Removed: []string{"A", "B"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, path, _ := secretListServer(t)
			profileEditWrite(t, path, tc.content)
			st := srv.handle(agentRequest{Op: agentOpStatus}).Status
			if st.ProfileChange == nil || st.ProfileChange.String() != tc.want.String() || st.ProfileChange.Usable != tc.want.Usable ||
				!slices.Equal(st.ProfileChange.Removed, tc.want.Removed) {
				t.Errorf("change = %+v, want %+v", st.ProfileChange, tc.want)
			}
			if st.ProfileError != "" || len(st.Entries) != 2 {
				t.Errorf("error = %q, %d entries: the agent's list is fine", st.ProfileError, len(st.Entries))
			}
		})
	}
	t.Run("only comments and order", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		profileEditWrite(t, path, "# note\nB=op://W/b/f\nA=op://W/a/f\n")
		if c := srv.handle(agentRequest{Op: agentOpStatus}).Status.ProfileChange; c != nil {
			t.Errorf("change = %+v", c)
		}
	})
}

// A change is recorded once, and again when it comes back.
func TestSecretList_ChangeIsAudited(t *testing.T) {
	srv, path, _ := secretListServer(t)
	rows := func() (changes []string) {
		for _, row := range pickerAuditRows(t) {
			if row["mode"] == auditModeProfileChanged {
				text, _ := row["change"].(string)
				changes = append(changes, text)
			}
		}
		return changes
	}
	srv.noteProfileChange()
	if got := rows(); len(got) != 0 {
		t.Fatalf("rows before a change: %v", got)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		profileEditWrite(t, path, foreignProfile)
		srv.noteProfileChange()
		srv.noteProfileChange()
		profileEditWrite(t, path, string(original))
		srv.noteProfileChange()
	}
	if got := rows(); !slices.Equal(got, []string{"added X", "added X"}) {
		t.Errorf("rows = %q", got)
	}
}

func TestSecretList_UseProfile(t *testing.T) {
	use := func(srv *agentServer, path string) agentResponse {
		return srv.handle(agentRequest{Op: agentOpUseProfile, Profile: path})
	}
	t.Run("a new secret is confirmed", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		reasons := stubPresence(t, nil)
		profileEditWrite(t, path, foreignProfile)
		if resp := use(srv, path); !resp.OK {
			t.Fatalf("use: %+v", resp)
		}
		if want := "use a new secret from your changed profile: X (“Bank login”, f, in Bank)"; !slices.Equal(*reasons, []string{want}) {
			t.Errorf("asked %q, want %q", *reasons, want)
		}
		if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "X"}); resp.Value != "value-x" {
			t.Errorf("get X: %+v", resp)
		}
		if st := srv.handle(agentRequest{Op: agentOpStatus}).Status; st.ProfileChange != nil {
			t.Errorf("still changed: %v", st.ProfileChange)
		}
	})
	t.Run("a no changes nothing", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		stubPresence(t, touchid.ErrDeclined)
		profileEditWrite(t, path, foreignProfile)
		if resp := use(srv, path); resp.OK || resp.ErrorCode != codeNotConfirmed {
			t.Errorf("use: %+v", resp)
		}
		if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "X"}); resp.ErrorCode != codeUnknownName {
			t.Errorf("get X: %+v", resp)
		}
	})
	t.Run("the file changes while the user is asked", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		old := askPresence
		t.Cleanup(func() { askPresence = old })
		askPresence = func(context.Context, string) error {
			profileEditWrite(t, path, "Z=op://Bank/z/f\n")
			return nil
		}
		profileEditWrite(t, path, foreignProfile)
		if resp := use(srv, path); !resp.OK {
			t.Fatalf("use: %+v", resp)
		}
		if names := secretListNames(srv); !slices.Equal(names, []string{"A", "B", "X"}) {
			t.Errorf("the agent uses %v, want what the user was asked about", names)
		}
		if srv.handle(agentRequest{Op: agentOpStatus}).Status.ProfileChange == nil {
			t.Error("the later change is not reported")
		}
	})
	t.Run("nothing new asks nobody and forgets what left", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		reasons := stubPresence(t, touchid.ErrDeclined)
		profileEditWrite(t, path, "RENAMED=op://W/a/f\n")
		if resp := use(srv, path); !resp.OK || len(*reasons) != 0 {
			t.Fatalf("use: %+v, asked %q", resp, *reasons)
		}
		lockPolicyWantHeld(t, srv, 1)
		if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "RENAMED"}); resp.Value != "value-a" {
			t.Errorf("get RENAMED: %+v", resp)
		}
	})
	t.Run("a running load does not bring back what left", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		srv.handle(agentRequest{Op: agentOpClear, Source: clearManual})
		reading, read := make(chan struct{}), make(chan struct{})
		stubOnePassword(t, &fakeOnePassword{resolveFn: func(_ context.Context, refs []string) (map[string]secret, error) {
			close(reading)
			<-read
			got := map[string]secret{}
			for _, ref := range refs {
				got[ref] = secret{value: "late"}
			}
			return got, nil
		}})
		loaded := make(chan agentResponse, 1)
		go func() { loaded <- srv.handle(agentRequest{Op: agentOpWarm}) }()
		<-reading
		profileEditWrite(t, path, "A=op://W/a/f\n")
		if resp := use(srv, path); !resp.OK {
			t.Fatalf("use: %+v", resp)
		}
		close(read)
		<-loaded
		waitForCall(srv)
		lockPolicyWantHeld(t, srv, 0)
	})
	t.Run("a broken file is refused", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		profileEditWrite(t, path, "A=LEAK-MARKER\n")
		resp := use(srv, path)
		if resp.OK || resp.ErrorCode != codeBadProfile || strings.Contains(resp.Error, "LEAK-MARKER") {
			t.Errorf("use: %+v", resp)
		}
		if names := secretListNames(srv); len(names) != 2 {
			t.Errorf("the agent uses %v", names)
		}
	})
	t.Run("before an approval", func(t *testing.T) {
		srv := newTestServer(t, "A=op://W/a/f")
		reasons := stubPresence(t, touchid.ErrDeclined)
		if resp := use(srv, os.Getenv("OPLOAD_PROFILE")); !resp.OK || len(*reasons) != 0 || srv.heldList() != nil {
			t.Errorf("use: %+v, asked %q", resp, *reasons)
		}
	})
}

func TestSecretList_RestoreProfile(t *testing.T) {
	restore := func(t *testing.T, change func(path string)) (srv *agentServer, path, before string) {
		t.Helper()
		srv, path, _ = secretListServer(t)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		change(path)
		if resp := srv.handle(agentRequest{Op: agentOpRestoreProfile, Profile: path}); !resp.OK {
			t.Fatalf("restore: %+v", resp)
		}
		return srv, path, string(data)
	}
	for name, change := range map[string]func(path string){
		"changed": func(path string) { profileEditWrite(t, path, foreignProfile) },
		"broken":  func(path string) { profileEditWrite(t, path, "no profile") },
		"gone":    func(path string) { _ = os.Remove(path) },
	} {
		t.Run(name, func(t *testing.T) {
			srv, path, before := restore(t, change)
			profileMergeRequireContent(t, path, before) // comments too
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
				t.Errorf("mode = %v, %v", info, err)
			}
			if c := srv.handle(agentRequest{Op: agentOpStatus}).Status.ProfileChange; c != nil {
				t.Errorf("still changed: %v", c)
			}
		})
	}
	t.Run("a link stays one", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		target := filepath.Join(t.TempDir(), "dotfiles.env")
		profileEditWrite(t, target, foreignProfile)
		if err := errors.Join(os.Remove(path), os.Symlink(target, path)); err != nil {
			t.Fatal(err)
		}
		if resp := srv.handle(agentRequest{Op: agentOpRestoreProfile, Profile: path}); !resp.OK {
			t.Fatalf("restore: %+v", resp)
		}
		if link, err := os.Readlink(path); err != nil || link != target {
			t.Errorf("link = %q, %v", link, err)
		}
		if c := srv.handle(agentRequest{Op: agentOpStatus}).Status.ProfileChange; c != nil {
			t.Errorf("still changed: %v", c)
		}
	})
}

// An edit through opload must not take over what somebody else wrote.
func TestSecretList_EditOfAChangedFileIsRefused(t *testing.T) {
	srv, path, _ := secretListServer(t)
	pickerOp(t, nil)
	reasons := stubPresence(t, nil)
	profileEditWrite(t, path, foreignProfile)
	for _, req := range []agentRequest{
		{Op: agentOpAdd, Vault: "vlt1", Item: "itm1", Field: "credential", Name: "GITLAB_TOKEN"},
		{Op: agentOpRemove, Name: "A"},
		{Op: agentOpRename, Name: "A", NewName: "A2"},
	} {
		req.Profile = path
		if resp := srv.handle(req); resp.OK || resp.ErrorCode != codeProfileChanged {
			t.Errorf("%s: %+v", req.Op, resp)
		}
	}
	profileMergeRequireContent(t, path, foreignProfile)
	if len(*reasons) != 0 {
		t.Errorf("the user was asked %q in vain", *reasons)
	}
}

func TestSecretList_AddIsConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"yes", nil, ""},
		{"no", touchid.ErrDeclined, codeNotConfirmed},
		{"cannot ask", touchid.ErrUnavailable, codeNotConfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, log := pickerServer(t, "OWN=op://Work/x/y")
			before := addSecretProfile(t)
			pickerOp(t, nil)
			reasons := stubPresence(t, tc.err)
			reply := addSecretCall(t, srv, nil)
			if len(*reasons) != 1 || !strings.Contains((*reasons)[0], "GITLAB_TOKEN") || !strings.Contains((*reasons)[0], "“GitLab deploy token”") {
				t.Errorf("asked %q, want one question with the item and the name", *reasons)
			}
			if tc.code == "" {
				addSecretWantOK(t, reply, "GITLAB_TOKEN", true)
				if names := secretListNames(srv); !slices.Equal(names, []string{"OWN", "GITLAB_TOKEN"}) {
					t.Errorf("the agent uses %v", names)
				}
				return
			}
			addSecretWantRefused(t, reply, tc.code, before)
			pickerWantNoLeak(t, "add", reply, log)
			if names := secretListNames(srv); !slices.Equal(names, []string{"OWN"}) {
				t.Errorf("the agent uses %v", names)
			}
		})
	}
	t.Run("nothing to add asks nobody", func(t *testing.T) {
		srv, _ := pickerServer(t, addSecretEntry)
		pickerOp(t, nil)
		reasons := stubPresence(t, touchid.ErrDeclined)
		addSecretWantOK(t, addSecretCall(t, srv, nil), "GITLAB_TOKEN", false)
		if len(*reasons) != 0 {
			t.Errorf("asked %q", *reasons)
		}
	})
}

// The question is the one place where the user sees what a changed file brings in:
// it says all of it, in the words of 1Password and not in those of the file.
func TestSecretList_QuestionSaysWhatIsNew(t *testing.T) {
	ask := func(t *testing.T, content string, answers ...error) (agentResponse, []string, *agentServer) {
		t.Helper()
		srv, path, _ := secretListServer(t)
		var reasons []string
		old := askPresence
		t.Cleanup(func() { askPresence = old })
		askPresence = func(_ context.Context, reason string) error {
			reasons = append(reasons, reason)
			if len(reasons) <= len(answers) {
				return answers[len(reasons)-1]
			}
			return nil
		}
		profileEditWrite(t, path, content)
		resp := srv.handle(agentRequest{Op: agentOpUseProfile, Profile: path})
		return resp, reasons, srv
	}
	const intro = "use a new secret from your changed profile: "
	for name, tc := range map[string]struct{ content, want string }{
		"another item of the same vault":  {"A=op://W/root/key\nB=op://W/b/f\n", "A (“Root?CA key”, key, in W)"},
		"another field of the same item":  {"A=op://W/a/recovery/code\nB=op://W/b/f\n", "A (“Jira”, recovery/code, in W)"},
		"a title that lies":               {"# Jira  [login]\nX=op://Bank/x/f\n", "X (“Bank login”, f, in Bank)"},
		"IDs and another spelling":        {"X=op://VB/X/f\n", "X (“Bank login”, f, in Bank)"},
		"the item named by its title":     {"X=op://Bank/bank login/f\n", "X (“Bank login”, f, in Bank)"},
		"an item 1Password does not have": {"X=op://Bank/nope/f\n", "X (not found in 1Password: op://Bank/nope/f)"},
		"a vault 1Password does not have": {"X=op://Nope/x/f\n", "X (not found in 1Password: op://Nope/x/f)"},
	} {
		t.Run(name, func(t *testing.T) {
			if resp, reasons, _ := ask(t, tc.content); !resp.OK || !slices.Equal(reasons, []string{intro + tc.want}) {
				t.Errorf("%+v, asked %q, want %q", resp, reasons, intro+tc.want)
			}
		})
	}
	t.Run("long names push no other out of sight", func(t *testing.T) {
		content := ""
		for i := range 4 {
			content += fmt.Sprintf("N%d%s=op://Bank/z/%s\n", i, strings.Repeat("N", 500), strings.Repeat("f", 500))
		}
		_, reasons, _ := ask(t, content+"LAST=op://Bank/x/f\n")
		for i, reason := range reasons {
			if len([]rune(reason)) > maxAsked+80 || !strings.HasSuffix(reason, ", in Bank)") {
				t.Errorf("question %d is %q", i, reason)
			}
		}
		if len(reasons) != 4 || !strings.Contains(reasons[3], "LAST (“Bank login”, f, in Bank)") {
			t.Errorf("asked %q", reasons)
		}
	})
	t.Run("macOS shows each question whole", func(t *testing.T) {
		content := ""
		for i := range 8 {
			content += fmt.Sprintf("N%d=op://Bank/x/%s\n", i, strings.Repeat("😀", 60))
		}
		_, reasons, _ := ask(t, content)
		for i, reason := range reasons {
			if n := len(utf16.Encode([]rune(reason))); n > 512 {
				t.Errorf("question %d has %d characters, macOS cuts it after 512", i, n)
			}
		}
		if all := strings.Join(reasons, ""); strings.Count(all, "😀, in Bank)") != 8 {
			t.Errorf("asked %q", reasons)
		}
	})
	many := "A=op://W/a/f\nB=op://W/b/f\n"
	for i := range 14 {
		many += fmt.Sprintf("NEW_%d=op://Bank/x/f%d\n", i, i)
	}
	t.Run("many are asked about in parts", func(t *testing.T) {
		resp, reasons, srv := ask(t, many)
		all := strings.Join(reasons, "\n")
		if !resp.OK || len(reasons) < 2 || strings.Contains(all, "more") {
			t.Fatalf("%+v, asked %q", resp, reasons)
		}
		for i := range 14 {
			if strings.Count(all, fmt.Sprintf("NEW_%d (“Bank login”, f%d, in Bank)", i, i)) != 1 {
				t.Errorf("NEW_%d is not asked about once: %q", i, reasons)
			}
		}
		if names := secretListNames(srv); len(names) != 16 {
			t.Errorf("the agent uses %v", names)
		}
	})
	t.Run("a no to the second part changes nothing", func(t *testing.T) {
		resp, _, srv := ask(t, many, nil, touchid.ErrDeclined)
		if names := secretListNames(srv); resp.ErrorCode != codeNotConfirmed || len(names) != 2 {
			t.Errorf("%+v, the agent uses %v", resp, names)
		}
	})
	t.Run("1Password does not say", func(t *testing.T) {
		srv, path, _ := secretListServer(t)
		reasons := stubPresence(t, nil)
		stubOnePassword(t, &fakeOnePassword{vaultsFn: func(context.Context) ([]vault, error) { return nil, errNotSignedIn }})
		profileEditWrite(t, path, foreignProfile)
		resp := srv.handle(agentRequest{Op: agentOpUseProfile, Profile: path})
		if names := secretListNames(srv); resp.ErrorCode != codeNotSignedIn || len(*reasons) != 0 || len(names) != 2 {
			t.Errorf("%+v, asked %q, the agent uses %v", resp, *reasons, names)
		}
	})
}

// Status says that the user is asked, a cancel closes the question, and nobody
// waits for an answer for ever.
func TestSecretList_ConfirmEnds(t *testing.T) {
	setup := func(t *testing.T) (srv *agentServer, asked chan struct{}, answer chan map[string]any) {
		t.Helper()
		srv, _ = pickerServer(t, "OWN=op://Work/x/y")
		pickerOp(t, nil)
		old := askPresence
		t.Cleanup(func() { askPresence = old })
		asked = make(chan struct{})
		askPresence = func(ctx context.Context, _ string) error {
			close(asked)
			<-ctx.Done()
			return context.Cause(ctx)
		}
		answer = make(chan map[string]any, 1)
		return srv, asked, answer
	}
	t.Run("cancel", func(t *testing.T) {
		srv, asked, answer := setup(t)
		go func() { answer <- addSecretCall(t, srv, nil) }()
		<-asked
		if f := srv.handle(agentRequest{Op: agentOpStatus}).Status.Fetching; f == nil || f.Kind != fetchKindConfirm {
			t.Errorf("fetching = %+v", f)
		}
		cancelWant(t, srv, true)
		if reply := <-answer; reply["error_code"] != codeCancelled {
			t.Errorf("add: %v", reply)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		old := confirmTimeout
		confirmTimeout = 10 * time.Millisecond
		t.Cleanup(func() { confirmTimeout = old })
		srv, _, answer := setup(t)
		answer <- addSecretCall(t, srv, nil)
		if reply := <-answer; reply["error_code"] != codeNotConfirmed {
			t.Errorf("add: %v", reply)
		}
		if srv.handle(agentRequest{Op: agentOpStatus}).Status.Fetching != nil {
			t.Error("status still says that the user is asked")
		}
	})
}

// The commands that print every value go by what the agent says.
func TestSecretList_ExportGoesByTheAgent(t *testing.T) {
	srv, path, _ := secretListServer(t)
	stubAgent(t, srv)
	profileEditWrite(t, path, "X=op://Bank/x/f\nB=op://W/b/f\n")
	var errOut strings.Builder
	exports, failed, err := fetchAllExports(agentOpExport, &errOut)
	want := []exportPair{{"B", "value-b"}, {"A", "value-a"}}
	if err != nil || !slices.Equal(exports, want) || len(failed) != 0 {
		t.Errorf("exports = %v, failed = %v, err = %v", exports, failed, err)
	}
	if !strings.Contains(errOut.String(), "X not exported: it is not on the agent's list") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// `init` adds a secret only when the user says yes. Without one the file stays as
// it was: the next agent would take what is in it without a question.
func TestSecretList_Init(t *testing.T) {
	const own = "OWN=op://Work/x/y"
	for _, tc := range []struct {
		name   string
		answer error
		edit   string // the file, changed after the agent read it
		want   []string
	}{
		{name: "yes", want: []string{"GITLAB_DEPLOY_TOKEN", "OWN"}},
		{name: "no", answer: touchid.ErrDeclined, want: []string{"OWN"}},
		{name: "nobody answers", answer: context.DeadlineExceeded, want: []string{"OWN"}},
		{name: "yes to a changed file", edit: own + "\nX=op://Work/z/f\n", want: []string{"GITLAB_DEPLOY_TOKEN", "OWN", "X"}},
		{name: "no to a changed file", edit: own + "\nX=op://Work/z/f\n", answer: touchid.ErrDeclined, want: []string{"OWN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t, own)
			pickerOp(t, nil)
			stubAgent(t, srv)
			if tc.edit != "" {
				srv.holdList(os.Getenv("OPLOAD_PROFILE"))
				profileEditWrite(t, os.Getenv("OPLOAD_PROFILE"), tc.edit)
			}
			before := addSecretProfile(t)
			reasons := stubPresence(t, tc.answer)
			old := askPresence
			askPresence = func(ctx context.Context, reason string) error {
				if got := addSecretProfile(t); got != before {
					t.Errorf("written before the answer: %q", got)
				}
				return old(ctx, reason)
			}
			var errOut strings.Builder
			err := runInit([]string{"--vault", "Work", "--items", "itm1"}, io.Discard, &errOut)
			if (err == nil) != (tc.answer == nil) || len(*reasons) != 1 {
				t.Errorf("err = %v, asked %q", err, *reasons)
			}
			names := secretListNames(srv)
			slices.Sort(names)
			if !slices.Equal(names, tc.want) {
				t.Errorf("the agent uses %v, want %v", names, tc.want)
			}
			got := addSecretProfile(t)
			if tc.answer != nil && (got != before || strings.Contains(errOut.String(), "wrote") || !strings.Contains(err.Error(), "nothing was changed")) {
				t.Errorf("err = %v, stderr = %q, the file changed to %q", err, errOut.String(), got)
			}
			if tc.answer == nil && !strings.HasSuffix(got, "\n# GitLab deploy token  [api_credential]\nGITLAB_DEPLOY_TOKEN=op://Work/itm1/token\n") {
				t.Errorf("the file is %q", got)
			}
		})
	}
}

// The yes is for the file as it was: what another program writes meanwhile is
// neither taken over nor overwritten.
func TestSecretList_InitFileChangedWhileAsked(t *testing.T) {
	srv, _ := pickerServer(t, "OWN=op://Work/x/y")
	pickerOp(t, nil)
	stubAgent(t, srv)
	const changed = "OWN=op://Work/x/y\nX=op://Work/z/f\n"
	old := askPresence
	t.Cleanup(func() { askPresence = old })
	askPresence = func(context.Context, string) error {
		profileEditWrite(t, os.Getenv("OPLOAD_PROFILE"), changed)
		return nil
	}
	err := runInit([]string{"--vault", "Work", "--items", "itm1"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("err = %v", err)
	}
	if got, names := addSecretProfile(t), secretListNames(srv); got != changed || !slices.Equal(names, []string{"OWN"}) {
		t.Errorf("the file is %q, the agent uses %v", got, names)
	}
}

func TestSecretList_InitRefusedWithoutAFile(t *testing.T) {
	srv, _ := pickerServer(t)
	pickerOp(t, nil)
	stubAgent(t, srv)
	stubPresence(t, touchid.ErrDeclined)
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	err := runInit([]string{"--vault", "Work", "--items", "itm1"}, io.Discard, io.Discard)
	if _, statErr := os.Stat(path); err == nil || !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("err = %v, the file: %v", err, statErr)
	}
}

// The agent can be another one, or gone, by the time the entries are to be written.
func TestSecretList_InitAgentChanged(t *testing.T) {
	const own = "OWN=op://Work/x/y"
	for _, tc := range []struct {
		name    string
		agent   func(srv *agentServer, conn net.Conn) // instead of an answer to `init`; nil: none runs
		want    string                                // in the error, "" for success
		written bool
	}{
		{name: "older build", want: "run `opload agent stop`", agent: func(srv *agentServer, conn net.Conn) {
			srv.reply(conn, unknownOp(agentRequest{Op: agentOpInit}))
		}},
		{name: "hangs up", want: "look whether the new entries are in", agent: func(*agentServer, net.Conn) {}},
		{name: "started anew", want: "`opload init` again", agent: func(srv *agentServer, conn net.Conn) {
			srv.setList(nil)
			srv.reply(conn, srv.handle(agentRequest{Op: agentOpInit, Profile: os.Getenv("OPLOAD_PROFILE"),
				Entries: []profileChange{{Name: "N", Ref: "op://Work/z/f"}}}))
		}},
		{name: "not running", written: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t, own)
			pickerOp(t, nil)
			reasons := stubPresence(t, nil)
			before := addSecretProfile(t)
			old := dialAgent
			t.Cleanup(func() { dialAgent = old })
			var calls int
			dialAgent = func() (net.Conn, error) {
				calls++
				if calls == 4 && tc.agent == nil { // after vaults, items and fields
					return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.ENOENT)}
				}
				client, server := net.Pipe()
				if calls < 4 {
					go srv.handleConn(server)
					return client, nil
				}
				go func() {
					defer server.Close()
					if _, err := bufio.NewReader(server).ReadBytes('\n'); err == nil {
						tc.agent(srv, server)
					}
				}()
				return client, nil
			}
			var errOut strings.Builder
			err := runInit([]string{"--vault", "Work", "--items", "itm1"}, io.Discard, &errOut)
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err = %v, want %q in it", err, tc.want)
			}
			got := addSecretProfile(t)
			if changed := got != before; changed != tc.written || strings.Contains(errOut.String(), "wrote ") != tc.written {
				t.Errorf("the file is %q, stderr = %q", got, errOut.String())
			}
			if calls != 4 || len(*reasons) != 0 {
				t.Errorf("%d calls, asked %q", calls, *reasons)
			}
		})
	}
}

// Any program can send `init`. It gets nothing into the file that the user was not
// asked about.
func TestSecretList_InitCraftedEntries(t *testing.T) {
	const otp = "op://Work/z/f?attribute=otp"
	for name, tc := range map[string]struct {
		entries string
		asked   int
		names   []string
	}{
		"none":                {entries: `[]`},
		"no name":             {entries: `[{"ref":"op://Work/z/f"}]`},
		"two lines in a name": {entries: `[{"name":"A\nX","ref":"op://Work/z/f"}]`},
		"two lines in a ref":  {entries: `[{"name":"A","ref":"op://Work/z/f\nX=op://Work/q/f"}]`},
		"one-time password":   {entries: `[{"name":"A","ref":"` + otp + `"}]`},
		"repoints an entry":   {entries: `[{"name":"OWN","ref":"op://Work/z/f"}]`},
		"twice the same name": {entries: `[{"name":"A","ref":"op://Work/z/f"},{"name":"A","ref":"op://Work/q/f"}]`},
		"two lines in a comment": {
			entries: `[{"name":"A","ref":"op://Work/z/f","comment":"t\nX=op://Work/q/f"}]`, asked: 1, names: []string{"A"}},
		"asks to remove": {
			entries: `[{"name":"OWN","ref":"op://Work/x/y","prev_ref":"op://Work/x/y","Remove":true,"remove":true}]`, names: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t, "OWN=op://Work/x/y")
			pickerOp(t, nil)
			reasons := stubPresence(t, nil)
			path := os.Getenv("OPLOAD_PROFILE")
			srv.holdList(path)
			before := addSecretProfile(t)
			var req agentRequest
			if err := json.Unmarshal([]byte(`{"op":"init","entries":`+tc.entries+`}`), &req); err != nil {
				t.Fatal(err)
			}
			req.Profile = path
			resp := srv.handle(req)
			if resp.OK != (tc.names != nil) || len(*reasons) != tc.asked {
				t.Errorf("%+v, asked %q", resp, *reasons)
			}
			if got := addSecretProfile(t); tc.names == nil && got != before {
				t.Errorf("the file changed to %q", got)
			}
			file, err := loadProfile()
			if err != nil || !sameEntries(file, srv.heldList().entries) {
				t.Errorf("err = %v, the file has %v, the agent %v", err, file, srv.heldList().entries)
			}
			if names := secretListNames(srv); len(names) != 1+len(tc.names) || names[0] != "OWN" {
				t.Errorf("the agent uses %v", names)
			}
		})
	}
}

// What the agent answers becomes shell code. A name that is none ends the command
// before anything is printed.
func TestFetchAllExports_RefusesWhatIsNoName(t *testing.T) {
	for name, reply := range map[string]string{
		"value": `{"ok":true,"proto":2,"values":{"A":"v","B;touch pwned;C":"v"}}`,
		"error": `{"ok":true,"proto":2,"values":{"A":"v"},"errors":{"\u001b[31mB":"no"},"failed":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			writeTestProfile(t, "A=op://W/a/f")
			old := dialAgent
			t.Cleanup(func() { dialAgent = old })
			dialAgent = func() (net.Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					if _, err := bufio.NewReader(server).ReadBytes('\n'); err == nil {
						io.WriteString(server, reply+"\n") //nolint:errcheck // the client's error says it
					}
				}()
				return client, nil
			}
			var out, errOut strings.Builder
			err := run([]string{"env", "--export"}, &out, &errOut)
			if err == nil || out.String() != "" || strings.ContainsAny(errOut.String()+err.Error(), "\x1b;[") {
				t.Errorf("err = %v, printed %q and %q", err, out.String(), errOut.String())
			}
		})
	}
}

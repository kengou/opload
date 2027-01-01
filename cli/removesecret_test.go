package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The helpers profileEdit* are used by the tests of `rename` too.

// profileEditCall sends a request for the profile at path.
func profileEditCall(t *testing.T, srv *agentServer, path string, fields map[string]string) map[string]any {
	t.Helper()
	return wireCall(t, srv, profileEditLine(t, path, fields))
}

func profileEditLine(t *testing.T, path string, fields map[string]string) string {
	t.Helper()
	req := map[string]string{"profile": path}
	maps.Copy(req, fields)
	return pickerRequest(t, req)
}

// profileEditSnapshot describes everything below dir: names, types and the
// content of regular files.
func profileEditSnapshot(t *testing.T, dir string) string {
	t.Helper()
	var all strings.Builder
	below := os.DirFS(dir)
	err := fs.WalkDir(below, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fmt.Fprintf(&all, "%s %v", path, d.Type())
		if d.Type().IsRegular() {
			data, err := fs.ReadFile(below, path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&all, " %q", data)
		}
		all.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return all.String()
}

// profileEditWhileFileLocked sends line while another process writes the profile
// at path, and runs during once the request waits for the file, so after its
// first look at the entries.
func profileEditWhileFileLocked(t *testing.T, srv *agentServer, path, line string, during func()) map[string]any {
	t.Helper()
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan map[string]any, 1)
	err = withFileLock(target, func() error {
		go func() { done <- wireCall(t, srv, line) }()
		profileEditWaitForWriters(t, 1)
		during()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return <-done
}

// profileEditWaitForWriters waits until n requests wait for a locked profile. It
// fails the test when that does not happen.
func profileEditWaitForWriters(t *testing.T, n int) {
	t.Helper()
	buf := make([]byte, 1<<20)
	addSecretWaitFor(t, func() bool {
		waiting := 0
		for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			// The first one waits for the file, the others of this agent for the first.
			if strings.Contains(g, "editList(") && (strings.Contains(g, "[sleep") || strings.Contains(g, "[sync.Mutex.Lock")) {
				waiting++
			}
		}
		return waiting == n
	})
}

func profileEditWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// profileEditRow returns the only audit row, which must hold want and none of
// absent.
func profileEditRow(t *testing.T, want map[string]any, absent ...string) {
	t.Helper()
	rows := pickerAuditRows(t)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %v, want one", rows)
	}
	for key, value := range want {
		if rows[0][key] != value {
			t.Errorf("audit row: %s = %v, want %v", key, rows[0][key], value)
		}
	}
	statusWantAbsent(t, rows[0], append(absent, "cached", "item_id")...)
}

// profileEditBadFiles are paths below dir that hold no profile, by a description.
func profileEditBadFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	path := func(name string) string { return filepath.Join(dir, name) }
	profileEditWrite(t, path("bad.env"), "A=op://W/a/f\nLEAK-MARKER\n")
	profileEditWrite(t, path("text"), "LEAK-MARKER is some text\nof another program\n")
	profileEditWrite(t, path("large.env"), "A=op://W/a/f\n#"+strings.Repeat("x", maxProfileSize))
	if err := syscall.Mkfifo(path("fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"malformed": path("bad.env"), "another text file": path("text"),
		"over 1 MiB": path("large.env"), "FIFO": path("fifo"), "directory": dir,
	}
}

// profileEditWantBadFiles checks that the request is refused for each of
// profileEditBadFiles, at once, with nothing changed and no path in the log.
func profileEditWantBadFiles(t *testing.T, fields map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, path := range profileEditBadFiles(t, dir) {
		t.Run(name, func(t *testing.T) {
			srv, log := pickerServer(t)
			before := profileEditSnapshot(t, dir)
			start := time.Now()
			reply := profileEditCall(t, srv, path, fields)
			if took := time.Since(start); took > time.Second {
				t.Errorf("the answer took %v", took)
			}
			pickerWantCode(t, fields["op"], reply, "bad_profile")
			statusWantAbsent(t, reply, "name", "removed", "renamed")
			if profileEditSnapshot(t, dir) != before {
				t.Error("something changed on disk")
			}
			pickerWantNoLeak(t, name, reply, log)
			profileEditRow(t, map[string]any{"mode": fields["op"], "error": "bad_profile"}, "vault", "removed", "renamed")
			if strings.Contains(pickerAuditLog(t), dir) {
				t.Error("the audit log holds the path")
			}
		})
	}
}

func removeRequest(name string) map[string]string {
	return map[string]string{"op": "remove", "name": name}
}

func removeWantOK(t *testing.T, reply map[string]any, name string, removed bool) {
	t.Helper()
	if reply["ok"] != true || reply["name"] != name || reply["removed"] != removed {
		t.Errorf("ok = %v, name = %v, removed = %v, error = %v, want name %s, removed %v",
			reply["ok"], reply["name"], reply["removed"], reply["error"], name, removed)
	}
	statusWantAbsent(t, reply, "error", "error_code", "value", "values", "added", "renamed")
}

// profileEditWantBadRequest sends fields with key changed to value, or left out
// for the value absent, and checks that nothing was read, written or logged of it.
func profileEditWantBadRequest(t *testing.T, fields map[string]string, key, value string) map[string]any {
	t.Helper()
	srv, log := pickerServer(t, "OWN=op://Work/x/y")
	dir := t.TempDir()
	profileEditWrite(t, filepath.Join(dir, "profile.env"), "this is no profile")
	t.Chdir(dir) // where a relative path would lead
	before, own := profileEditSnapshot(t, dir), addSecretProfile(t)
	req := map[string]string{"profile": filepath.Join(dir, "profile.env"), "vault": "/SENT-BYTES"}
	maps.Copy(req, fields)
	req[key] = value
	if value == profileEditAbsent {
		delete(req, key)
	}
	reply := wireCall(t, srv, pickerRequest(t, req))
	pickerWantCode(t, fields["op"], reply, "bad_request")
	statusWantAbsent(t, reply, "name", "removed", "renamed")
	if profileEditSnapshot(t, dir) != before || addSecretProfile(t) != own {
		t.Error("something changed on disk")
	}
	profileEditRow(t, map[string]any{"mode": fields["op"], "error": "bad_request"},
		"vault", "item", "old_name", "removed", "renamed")
	for what, text := range map[string]string{"audit log": pickerAuditLog(t), "agent log": log.String(), "reply": fmt.Sprint(reply)} {
		for _, sent := range []string{"SENT-BYTES", "\x1b", "u001b", "[31m", "aaaa", dir} {
			if strings.Contains(text, sent) {
				t.Errorf("the %s holds %q", what, sent)
			}
		}
	}
	return reply
}

const profileEditAbsent = "\x00absent"

var (
	profileEditBadNames = []string{
		profileEditAbsent, "", "a-b", "1A", strings.Repeat("a", 4097), "SENT-BYTES", "A\n", " A", "A=op://SENT-BYTES/y/z", "\x1b[31mSENT-BYTES",
	}
	profileEditBadPaths = []string{profileEditAbsent, "", "profile.env", "./profile.env", "~/SENT-BYTES\x1b[31m"}
)

func TestRemoveSecret_RejectsBadRequests(t *testing.T) {
	for key, values := range map[string][]string{"name": profileEditBadNames, "profile": profileEditBadPaths} {
		for _, value := range values {
			t.Run(fmt.Sprintf("%s %.40q", key, value), func(t *testing.T) {
				profileEditWantBadRequest(t, removeRequest("A"), key, value)
			})
		}
	}
}

// The profile is the one of the request, never the agent's own. The names that
// `add` refuses can be removed.
func TestRemoveSecret_Removes(t *testing.T) {
	for _, name := range []string{"GITLAB_TOKEN", "EDITOR", "OPLOAD_X", "path", strings.Repeat("N", 128), strings.Repeat("N", 1000)} {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t, "OWN=op://Work/x/y", name+"=op://Work/x/z")
			own := addSecretProfile(t)
			path := profileMergeFile(t, "KEEP=op://Work/a/b\n\n# GitLab deploy token  [api_credential]\n"+name+"=op://Work/itm1/token\n")
			removeWantOK(t, profileEditCall(t, srv, path, removeRequest(name)), name, true)
			profileMergeRequireContent(t, path, "KEEP=op://Work/a/b\n\n")
			if got := addSecretProfile(t); got != own {
				t.Errorf("the agent's own profile changed: %q", got)
			}
		})
	}
}

func TestRemoveSecret_LastEntryLeavesTheHeader(t *testing.T) {
	srv, _ := pickerServer(t)
	path := profileMergeFile(t, profileHeader+"\n"+addSecretEntry)
	removeWantOK(t, profileEditCall(t, srv, path, removeRequest("GITLAB_TOKEN")), "GITLAB_TOKEN", true)
	profileMergeRequireContent(t, path, profileHeader+"\n")
	removeWantOK(t, profileEditCall(t, srv, path, removeRequest("GITLAB_TOKEN")), "GITLAB_TOKEN", false)
}

// profileEditWithoutEntry returns paths below dir of profiles that have no entry.
func profileEditWithoutEntry(t *testing.T, dir string) map[string]string {
	t.Helper()
	path := func(name string) string { return filepath.Join(dir, name) }
	profileEditWrite(t, path("empty.env"), "")
	profileEditWrite(t, path("comments.env"), "# A=op://W/a/f\n")
	if err := os.Symlink(path("target.env"), path("link.env")); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"missing": path("none.env"), "missing directory": path("no/such/p.env"), "dangling symlink": path("link.env"),
		"empty": path("empty.env"), "comments only": path("comments.env"),
	}
}

// Nothing is created for a name that is not there: no directory, no file and no
// lock file.
func TestRemoveSecret_NothingToRemove(t *testing.T) {
	dir := t.TempDir()
	paths := profileEditWithoutEntry(t, dir)
	paths["another name"] = filepath.Join(dir, "other.env")
	profileEditWrite(t, paths["another name"], "a=op://W/a/f\nAA=op://W/b/f")
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			srv, _ := pickerServer(t)
			before := profileEditSnapshot(t, dir)
			removeWantOK(t, profileEditCall(t, srv, path, removeRequest("A")), "A", false)
			if got := profileEditSnapshot(t, dir); got != before {
				t.Errorf("on disk:\n%swant:\n%s", got, before)
			}
			profileEditRow(t, map[string]any{"mode": "remove", "item": "A"}, "removed", "vault", "error")
		})
	}
}

func TestRemoveSecret_BadProfile(t *testing.T) {
	profileEditWantBadFiles(t, removeRequest("A"))
}

// A failed write keeps the value and lets a running batch finish.
func TestRemoveSecret_ReadOnlyProfile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	srv, _ := pickerServer(t, "A=op://W/a/f")
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value"})
	srv.handle(agentRequest{Op: agentOpWarm})
	batch := srv.batchContext()
	path := os.Getenv("OPLOAD_PROFILE")
	before := addSecretProfile(t)
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	reply := profileEditCall(t, srv, path, removeRequest("A"))
	pickerWantCode(t, "remove", reply, "internal")
	statusWantAbsent(t, reply, "name", "removed")
	profileMergeRequireContent(t, path, before)
	lockPolicyWantHeld(t, srv, 1)
	if batch.Err() != nil {
		t.Error("the running batch was ended")
	}
	rows := pickerAuditRows(t)
	row := rows[len(rows)-1]
	if row["mode"] != "remove" || row["error"] != "internal" || row["item"] != "A" {
		t.Errorf("audit row = %v", row)
	}
	statusWantAbsent(t, row, "vault", "removed")
}

// What the entry is when the request gets the file decides.
func TestRemoveSecret_ChangedWhileItWaited(t *testing.T) {
	for _, tc := range []struct{ name, content, code string }{
		{"entry gone", "B=op://W/b/f\n", ""},
		{"all gone", "", ""},
		{"another reference", "A=op://W/new/f\nB=op://W/b/f\n", "bad_profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f")
			path := os.Getenv("OPLOAD_PROFILE")
			line := profileEditLine(t, path, removeRequest("A"))
			reply := profileEditWhileFileLocked(t, srv, path, line, func() { profileEditWrite(t, path, tc.content) })
			profileMergeRequireContent(t, path, tc.content)
			if tc.code == "" {
				removeWantOK(t, reply, "A", false)
				profileEditRow(t, map[string]any{"mode": "remove", "item": "A"}, "removed", "vault", "error")
				return
			}
			pickerWantCode(t, "remove", reply, tc.code)
			if text, _ := reply["error"].(string); !strings.Contains(text, "the profile changed") {
				t.Errorf("error = %q", text)
			}
			profileEditRow(t, map[string]any{"mode": "remove", "item": "A", "error": tc.code}, "removed", "vault")
		})
	}
}

// Two removals that both saw the entry at their first look and wait for the file
// together: the one that gets it second decides again and finds the entry gone.
func TestRemoveSecret_ConcurrentRemovals(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f")
	path := os.Getenv("OPLOAD_PROFILE")
	line := profileEditLine(t, path, removeRequest("A"))
	other := make(chan map[string]any, 1)
	first := profileEditWhileFileLocked(t, srv, path, line, func() {
		go func() { other <- wireCall(t, srv, line) }()
		profileEditWaitForWriters(t, 2)
	})
	second := <-other
	if first["ok"] != true || second["ok"] != true || first["removed"] == second["removed"] {
		t.Errorf("removed = %v and %v, errors = %v and %v, want one true and one false",
			first["removed"], second["removed"], first["error"], second["error"])
	}
	profileMergeRequireContent(t, path, "B=op://W/b/f\n")
}

// Nothing is lost when an entry is added while another one is removed. The
// removal ends the batch, so it can end an `add` that has not written yet: that
// one says `cleared`, has written nothing and succeeds when it is repeated.
func TestRemoveSecret_ConcurrentWithAdd(t *testing.T) {
	const before = "KEEP=op://W/keep/f\nGONE=op://W/gone/f\n"
	wantBoth := func(t *testing.T, path string, round int) {
		t.Helper()
		entries, err := loadProfileAt(path)
		if err != nil || len(entries) != 2 || entries[0].Name != "KEEP" || entries[1].Name != "GITLAB_TOKEN" {
			t.Fatalf("round %d: entries = %v, err = %v", round, entries, err)
		}
	}
	t.Run("requests", func(t *testing.T) {
		srv, _ := pickerServer(t)
		pickerOp(t, nil)
		path := os.Getenv("OPLOAD_PROFILE")
		add := pickerRequest(t, addSecretRequest(map[string]string{"profile": path}))
		remove := profileEditLine(t, path, removeRequest("GONE"))
		for round := range 20 {
			profileEditWrite(t, path, before)
			srv.setList(nil) // as after a restart: either request may come first
			added := make(chan map[string]any, 1)
			go func() { added <- wireCall(t, srv, add) }()
			removeWantOK(t, wireCall(t, srv, remove), "GONE", true)
			reply := <-added
			if reply["error_code"] == "cleared" {
				profileMergeRequireContent(t, path, "KEEP=op://W/keep/f\n")
				reply = wireCall(t, srv, add)
			}
			addSecretWantOK(t, reply, "GITLAB_TOKEN", true)
			wantBoth(t, path, round)
		}
	})
	t.Run("writers", func(t *testing.T) {
		path := profileMergeFile(t, "")
		for round := range 20 {
			profileEditWrite(t, path, before)
			var wg sync.WaitGroup
			wg.Go(func() {
				added, _, err := mergeProfileEntries(path, profileMergeFixed(profileChange{Name: "GITLAB_TOKEN", Ref: "op://Work/itm1/token"}))
				if err != nil || added != 1 {
					t.Errorf("round %d: added = %d, err = %v", round, added, err)
				}
			})
			wg.Go(func() {
				if _, _, removed, err := newTestServer(t).removeEntry(agentRequest{Name: "GONE", Profile: path}); err != nil || !removed {
					t.Errorf("round %d: removed = %v, err = %v", round, removed, err)
				}
			})
			wg.Wait()
			wantBoth(t, path, round)
		}
	})
}

// A load that runs while its entry is removed must not put the value back.
func TestRemoveSecret_DuringALoad(t *testing.T) {
	for _, op := range clearLoadOps {
		t.Run(op, func(t *testing.T) {
			srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
			path := os.Getenv("OPLOAD_PROFILE")
			started, release, _ := clearBlockedOp(t, "op://W/b/f", nil)
			running := make(chan agentResponse, 1)
			go func() { running <- srv.handle(agentRequest{Op: op, Name: "B"}) }()
			<-started
			removeWantOK(t, profileEditCall(t, srv, path, removeRequest("B")), "B", true)
			close(release)
			waitForCall(srv)

			resp := <-running
			if resp.OK || resp.ErrorCode != "cleared" || resp.Value != "" || len(resp.Values) != 0 {
				t.Errorf("%s: ok = %v, code = %q, %d values, want cleared without a value", op, resp.OK, resp.ErrorCode, len(resp.Values))
			}
			if got := statusOf(t, srv)["cached_values"]; got != float64(0) { // one call reads them all: none is kept
				t.Errorf("cached_values = %v, want 0", got)
			}
			if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK || resp.Warmed != 2 {
				t.Errorf("the next load: ok = %v, warmed = %d, error = %q, want A and C", resp.OK, resp.Warmed, resp.Error)
			}
		})
	}
}

func TestRemoveSecret_NothingRemovedLeavesTheLoadRunning(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f")
	started, release, _ := clearBlockedOp(t, "op://W/a/f", nil)
	running := make(chan agentResponse, 1)
	go func() { running <- srv.handle(agentRequest{Op: agentOpWarm}) }()
	<-started
	removeWantOK(t, profileEditCall(t, srv, os.Getenv("OPLOAD_PROFILE"), removeRequest("NOPE")), "NOPE", false)
	close(release)
	if resp := <-running; !resp.OK || resp.Warmed != 2 {
		t.Errorf("load: ok = %v, warmed = %d, error = %q", resp.OK, resp.Warmed, resp.Error)
	}
}

func TestRemoveSecret_ForgetsOnlyItsValue(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f", "B2=op://W/b/f")
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value", "op://W/b/f": "dummy-value"})
	srv.handle(agentRequest{Op: agentOpWarm})
	lockPolicyWantHeld(t, srv, 2)
	path := os.Getenv("OPLOAD_PROFILE")

	removeWantOK(t, profileEditCall(t, srv, path, removeRequest("B")), "B", true)
	lockPolicyWantHeld(t, srv, 2) // B2 still names the reference
	if statusEntry(t, srv, "B2")["fresh"] != true {
		t.Error("B2 lost its value")
	}
	removeWantOK(t, profileEditCall(t, srv, path, removeRequest("B2")), "B2", true)
	lockPolicyWantHeld(t, srv, 1)
	if statusEntry(t, srv, "A")["fresh"] != true {
		t.Error("A lost its value")
	}
}

func TestRemoveSecret_ForgetsTheLastError(t *testing.T) {
	srv, _ := pickerServer(t, "A=op://W/a/f", "B=op://W/b/f")
	stubOp(t, func(...string) ([]byte, error) { return nil, errors.New("no such item") })
	srv.handle(agentRequest{Op: agentOpWarm})
	path := os.Getenv("OPLOAD_PROFILE")
	if _, failures := clearCounts(srv); failures != 2 {
		t.Fatalf("setup: %d failures", failures)
	}
	removeWantOK(t, profileEditCall(t, srv, path, removeRequest("A")), "A", true)
	profileEditWrite(t, path, "A=op://W/a/f\nB=op://W/b/f\n")
	srv.setList(nil) // as after a restart
	statusWantAbsent(t, statusEntry(t, srv, "A"), "last_error", "last_error_code", "last_error_at")
	if statusEntry(t, srv, "B")["last_error"] == nil {
		t.Error("the failure of B is forgotten")
	}
}

// The vault of a row is that of the deleted entry, never what a client sent.
func TestRemoveSecret_Audit(t *testing.T) {
	const sent = "/Users/SENT-BYTES/x"
	for _, tc := range []struct {
		name, content string
		want          map[string]any
		absent        []string
	}{
		{"removed", "A=op://Work/a/f\n", map[string]any{"removed": true, "vault": "Work"}, []string{"error"}},
		{"not there", "B=op://Work/b/f\n", nil, []string{"removed", "vault", "error"}},
		{"failed", "LEAK-MARKER\n", map[string]any{"error": "bad_profile"}, []string{"removed", "vault"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := pickerServer(t)
			callerAgentStub(t, srv, callerAgentClaude)
			path := profileMergeFile(t, tc.content)
			profileEditCall(t, srv, path, map[string]string{"op": "remove", "name": "A", "vault": sent, "item": "itm1"})
			want := map[string]any{"mode": "remove", "item": "A"}
			maps.Copy(want, tc.want)
			profileEditRow(t, want, append(tc.absent, "old_name", "renamed")...)
			callerAgentWant(t, "remove", auditRows(t)[0], callerAgentClaude)
			for _, text := range []string{"SENT-BYTES", "itm1", "op://", filepath.Dir(path), "LEAK-MARKER"} {
				if strings.Contains(pickerAuditLog(t), text) {
					t.Errorf("the audit log holds %q", text)
				}
			}
		})
	}
}

package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeAuditAt writes one audit entry with the clock stubbed to ts, so tests
// control both the entry timestamp and the log file it lands in.
func writeAuditAt(t *testing.T, ts time.Time, e auditEntry) {
	t.Helper()
	stubNow(t, ts)
	writeAuditEntry(e, io.Discard)
}

func setupAuditQueryFixture(t *testing.T, now time.Time) {
	t.Helper()
	setupTestAuditDir(t)
	stubUsername(t, "testuser")
	stubParentProcessName(t, "zsh-test")

	writeAuditAt(t, now.Add(-30*time.Minute),
		auditEntry{Mode: "lazy-resolve", Vault: "Acme", Item: "GitLab Token", Cached: new(false)})
	writeAuditAt(t, now.Add(-2*time.Hour),
		auditEntry{Mode: "lazy-resolve", Vault: "Acme", Item: "GitLab Token", Cached: new(true)})
	writeAuditAt(t, now.Add(-3*time.Hour),
		auditEntry{Mode: "eager", Vault: "Acme", Item: "AWS Key", Cached: new(true)})
	writeAuditAt(t, now.Add(-26*time.Hour),
		auditEntry{Mode: "eager", Vault: "Personal", Item: "Old Secret", Cached: new(false), Error: "fetch failed"})

	stubNow(t, now) // queries run at "now"
}

func runAuditToString(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := runAudit(args, &out, io.Discard); err != nil {
		t.Fatalf("runAudit(%v): %v", args, err)
	}
	return out.String()
}

// auditTableCell returns the cell of item's row that starts below the heading
// column and ends at the heading next.
func auditTableCell(t *testing.T, table, item, column, next string) string {
	t.Helper()
	lines := strings.Split(table, "\n")
	from, to := strings.Index(lines[0], column), strings.Index(lines[0], next)
	for _, line := range lines[1:] {
		if strings.Contains(line, item+" ") && len(line) >= to {
			return strings.TrimSpace(line[from:to])
		}
	}
	t.Fatalf("no row for %s:\n%s", item, table)
	return ""
}

func TestRunAudit(t *testing.T) {
	now := time.Date(2025, 7, 15, 12, 0, 0, 0, time.UTC)

	t.Run("no filters lists everything with summary", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t)
		for _, want := range []string{"GitLab Token", "AWS Key", "Old Secret", "zsh-test", "4 entries: 2 cache hits, 2 secrets read from 1Password, 1 errors"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("since excludes older entries", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--since", "24h")
		if strings.Contains(out, "Old Secret") {
			t.Errorf("entry older than 24h should be excluded:\n%s", out)
		}
		if !strings.Contains(out, "3 entries") {
			t.Errorf("expected 3 entries:\n%s", out)
		}
	})

	t.Run("since accepts day suffix", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--since", "7d")
		if !strings.Contains(out, "4 entries") {
			t.Errorf("7d should include everything:\n%s", out)
		}
	})

	t.Run("item filter is a case-insensitive substring", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--item", "gitlab")
		if !strings.Contains(out, "GitLab Token") || strings.Contains(out, "AWS Key") {
			t.Errorf("expected only GitLab entries:\n%s", out)
		}
		if !strings.Contains(out, "2 entries") {
			t.Errorf("expected 2 entries:\n%s", out)
		}
	})

	t.Run("uncached shows only op calls", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--uncached")
		if !strings.Contains(out, "2 entries: 0 cache hits, 2 secrets read from 1Password") {
			t.Errorf("expected the two MISS entries:\n%s", out)
		}
	})

	t.Run("errors shows only failures", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--errors")
		if !strings.Contains(out, "Old Secret") || !strings.Contains(out, "fetch failed") {
			t.Errorf("expected the failing entry:\n%s", out)
		}
		if !strings.Contains(out, "1 entries") {
			t.Errorf("expected 1 entry:\n%s", out)
		}
	})

	t.Run("clear entries show their source as the item", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		writeAuditAt(t, now.Add(-time.Hour), auditEntry{Mode: "clear", Source: "screen_lock", Cleared: new(3)})
		stubNow(t, now)
		out := runAuditToString(t, "--mode", "clear")
		lines := strings.Split(out, "\n")
		if len(lines) < 2 || strings.Index(lines[1], "screen_lock") != strings.Index(lines[0], "ITEM") {
			t.Errorf("no source in the item column:\n%s", out)
		}
		if !strings.Contains(out, "1 entries: 0 cache hits, 0 secrets read from 1Password, 0 errors") {
			t.Errorf("expected only the clear entry:\n%s", out)
		}
	})

	t.Run("the process column names a traced caller", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		for _, e := range []auditEntry{
			{Item: "FULL", Actor: "claude", Via: "release.sh", Context: "in iTerm2", Trace: "traced"},
			{Item: "NOVIA", Actor: "you", Context: "in iTerm2", Trace: "partly"},
			{Item: "NOCONTEXT", Actor: "claude", Via: "make", Trace: "traced"},
			{Item: "UNTRACED", Trace: "untraceable"},
			{Item: "OLDLINE"},
			// traced, but the name is blank: the client's claim must not fill it
			{Item: "BLANK", Trace: "traced"},
			{Item: "BLANKPARTLY", Via: "make", Context: "in iTerm2", Trace: "partly"},
		} {
			e.Mode, e.PID, e.PPID, e.PName, e.Error = "get", 4343, 4300, "you", "end"
			writeAuditAt(t, now, e)
		}
		out := runAuditToString(t, "--mode", "get")
		for item, want := range map[string]string{
			"FULL":        "claude via release.sh in iTerm2",
			"NOVIA":       "you in iTerm2",
			"NOCONTEXT":   "claude via make",
			"UNTRACED":    "you(4300)",
			"OLDLINE":     "you(4300)",
			"BLANK":       "unknown",
			"BLANKPARTLY": "unknown via make in iTerm2",
		} {
			if got := auditTableCell(t, out, item, "PROCESS", "ERROR"); got != want {
				t.Errorf("%s: process = %q, want %q", item, got, want)
			}
		}
	})

	t.Run("a clear the agent did by itself is opload's", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		for _, e := range []auditEntry{
			{Source: "sleep"},
			{Source: "manual", PID: 7, PPID: 6, PName: "zsh", Trace: "untraceable"},
			{Source: "session", PID: 7, Actor: "Opload", Trace: "traced"},
		} {
			e.Mode, e.Error = "clear", "end"
			writeAuditAt(t, now, e)
		}
		out := runAuditToString(t, "--mode", "clear")
		for item, want := range map[string]string{"sleep": "opload", "manual": "zsh(6)", "session": "Opload"} {
			if got := auditTableCell(t, out, item, "PROCESS", "ERROR"); got != want {
				t.Errorf("%s: process = %q, want %q", item, got, want)
			}
		}
	})

	t.Run("help says what uncached counts", func(t *testing.T) {
		var errOut strings.Builder
		if err := runAudit([]string{"-h"}, io.Discard, &errOut); err == nil || !strings.Contains(errOut.String(), "only secrets asked of 1Password") {
			t.Errorf("err = %v, help:\n%s", err, errOut.String())
		}
	})

	t.Run("a hostile line prints as one clean row", func(t *testing.T) {
		dir := setupTestAuditDir(t)
		stubNow(t, now)
		const evil = `a\u001b[2J\r\n\t\u0085\u009b\u202e\u200b\u061c\u00ad\u2028\ufeffz`
		for _, actor := range []string{evil, ""} {
			line := `{"v":1,"pid":1,"ppid":2,"user":"u"`
			for _, key := range []string{"ts", "pname", "vault", "item", "mode", "error", "source", "via", "context", "trace"} {
				line += `,"` + key + `":"` + evil + `"`
			}
			line += `,"actor":"` + actor + `"}` + "\n"
			line += `{"v":1,"ts":"2025-07-15T11:00:00Z","mode":"clear","source":"` + evil + `"}` + "\n"
			if err := os.WriteFile(filepath.Join(dir, "access-2025-07-15.log"), []byte(line), 0600); err != nil {
				t.Fatal(err)
			}

			out := runAuditToString(t)
			if n := strings.Count(out, "\n"); n != 5 { // header, two rows, an empty line, the summary
				t.Errorf("%d lines, want 5:\n%q", n, out)
			}
			if i := strings.IndexFunc(strings.ReplaceAll(out, "\n", ""), unprintable); i >= 0 {
				t.Errorf("a control character in the table: %q", out)
			}
			const clean = "a?[2J???????????z"
			want := 8 // ts, item, vault, mode, actor, via, context, error
			if actor == "" {
				want = 7 // "unknown" in place of the actor
			}
			if n := strings.Count(out, clean); n != want+1 { // and the source of the clear
				t.Errorf("%d cleaned texts, want %d:\n%s", n, want+1, out)
			}

			stored := runAuditToString(t, "--json")
			var e auditEntry
			if err := json.Unmarshal([]byte(strings.SplitN(stored, "\n", 3)[1]), &e); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(e.Item, "\x1b[2J\r\n\t") || !strings.Contains(e.Item, "\u202e") {
				t.Errorf("--json changed the item: %q", e.Item)
			}
		}
	})

	t.Run("a long text is not cut", func(t *testing.T) {
		setupTestAuditDir(t)
		long := strings.Repeat("x", 500)
		writeAuditAt(t, now, auditEntry{Mode: "get", Error: long})
		if out := runAuditToString(t); !strings.Contains(out, long) {
			t.Errorf("the error was cut:\n%s", out)
		}
	})

	t.Run("help lists the clear mode", func(t *testing.T) {
		var errOut strings.Builder
		if err := runAudit([]string{"-h"}, io.Discard, &errOut); err == nil || !strings.Contains(errOut.String(), "reload, clear)") {
			t.Errorf("err = %v, help:\n%s", err, errOut.String())
		}
	})

	t.Run("help says that json is not cleaned", func(t *testing.T) {
		var errOut strings.Builder
		if err := runAudit([]string{"-h"}, io.Discard, &errOut); err == nil || !strings.Contains(errOut.String(), "not cleaned for a terminal") {
			t.Errorf("err = %v, help:\n%s", err, errOut.String())
		}
	})

	t.Run("json emits parseable lines", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--item", "gitlab", "--json")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 JSON lines, got %d:\n%s", len(lines), out)
		}
		for _, line := range lines {
			var e auditEntry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Errorf("invalid JSON line %q: %v", line, err)
			}
			if e.Item != "GitLab Token" {
				t.Errorf("item = %q", e.Item)
			}
		}
	})

	t.Run("empty log reports no matches", func(t *testing.T) {
		setupTestAuditDir(t)
		stubNow(t, now)
		out := runAuditToString(t)
		if !strings.Contains(out, "no matching audit entries") {
			t.Errorf("got:\n%s", out)
		}
	})

	t.Run("json with no matches prints nothing", func(t *testing.T) {
		setupTestAuditDir(t)
		stubNow(t, now)
		if got := runAuditToString(t, "--json"); got != "" {
			t.Errorf("--json with no matches printed %q, want nothing (JSON-lines consumers)", got)
		}
		setupAuditQueryFixture(t, now)
		if got := runAuditToString(t, "--item", "nothing-like-this", "--json"); got != "" {
			t.Errorf("--json with a filter matching nothing printed %q, want nothing", got)
		}
		// the table form keeps its line, on stdout
		if got := runAuditToString(t, "--item", "nothing-like-this"); got != "no matching audit entries\n" {
			t.Errorf("table form printed %q", got)
		}
	})

	t.Run("results are in time order", func(t *testing.T) {
		setupAuditQueryFixture(t, now)
		out := runAuditToString(t, "--item", "gitlab")
		hit := strings.Index(out, "hit")
		miss := strings.Index(out, "MISS")
		if hit == -1 || miss == -1 || hit > miss {
			t.Errorf("expected the older hit before the newer MISS:\n%s", out)
		}
	})

	t.Run("invalid since is rejected", func(t *testing.T) {
		setupTestAuditDir(t)
		if err := runAudit([]string{"--since", "yesterday"}, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for invalid --since")
		}
	})
}

func TestParseSinceDuration(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"7d", 7 * 24 * time.Hour, false},
		{"1d", 24 * time.Hour, false},
		{"24h", 24 * time.Hour, false},
		{"90m", 90 * time.Minute, false},
		{"0d", 0, true},
		{"106751d", 106751 * 24 * time.Hour, false},
		{"106752d", 0, true}, // multiplying by 24h would wrap to a negative duration
		{"-2d", 0, true},
		{"xd", 0, true},
		{"", 0, true},
		{"-1h", 0, true},
	}
	for _, c := range cases {
		got, err := parseSinceDuration(c.in)
		if c.wantErr != (err != nil) {
			t.Errorf("parseSinceDuration(%q) error = %v, wantErr %v", c.in, err, c.wantErr)
			continue
		}
		if !c.wantErr && got != c.want {
			t.Errorf("parseSinceDuration(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestReadAuditFile(t *testing.T) {
	dir := setupTestAuditDir(t)
	path := filepath.Join(dir, "access-2026-06-11.log")
	// Keep long rows, skip corrupt ones and still decode a final complete object
	// without a newline. Doctor counts only the newline-terminated rows.
	long := strings.Repeat("x", 70_000)
	data := `{"item":"LONG","error":"` + long + `"}` + "\nmalformed\n" + `{"item":"LAST"}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if count, err := readAuditFile(path, nil); err != nil || count != 2 {
		t.Fatalf("count = %d, err = %v, want 2 complete lines", count, err)
	}
	got, err := collectAuditEntries(auditFilter{}, goldenTime, io.Discard)
	if err != nil || len(got) != 2 || got[0].Item != "LONG" || got[0].Error != long || got[1].Item != "LAST" {
		t.Fatalf("decoded %d entries, err = %v, want LONG then LAST", len(got), err)
	}
}

func TestReadAuditFile_SkipsOverlongLineAndResumes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "day.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("\n{}\n"), maxAuditLineBytes+1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	visited := 0
	count, err := readAuditFile(path, func(line []byte) {
		visited++
		if len(line) != 3 || string(line) != "{}\n" {
			t.Errorf("unexpected line of length %d", len(line))
		}
	})
	if err != nil || count != 2 || visited != 1 {
		t.Fatalf("count = %d, visited = %d, err = %v", count, visited, err)
	}
}

func TestCollectAuditEntries_SkipsYesterdayAtUTCMidnight(t *testing.T) {
	dir := setupTestAuditDir(t)
	// Yesterday's log cannot be opened, but none of it falls within the query.
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "access-2026-06-10.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "access-2026-06-11.log"),
		[]byte(`{"ts":"2026-06-11T00:00:00Z","item":"NOW"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 11, 1, 0, 0, 0, time.UTC)
	got, err := collectAuditEntries(auditFilter{since: time.Hour}, now, io.Discard)
	if err != nil || len(got) != 1 || got[0].Item != "NOW" {
		t.Fatalf("entries = %+v, err = %v, want NOW", got, err)
	}
}

// An add that found its entry is shown as such; an old line has no such field.
func TestRunAudit_ExistingAdd(t *testing.T) {
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	stubNow(t, now)
	dir := t.TempDir()
	t.Setenv("OPLOAD_AUDIT_LOG", dir)
	log := `{"v":1,"ts":"2026-06-11T11:00:00Z","item":"WROTE","vault":"vlt1","mode":"add"}
{"v":1,"ts":"2026-06-11T11:01:00Z","item":"FOUND","vault":"vlt1","mode":"add","existing":true}
`
	if err := os.WriteFile(filepath.Join(dir, "access-2026-06-11.log"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	out := runAuditToString(t, "--mode", "add")
	for item, want := range map[string]string{"WROTE": "add", "FOUND": "add (exists)"} {
		if got := auditTableCell(t, out, item, "MODE", "CACHE"); got != want {
			t.Errorf("mode of %s = %q, want %q", item, got, want)
		}
	}
	if out := runAuditToString(t, "--mode", "add", "--json"); strings.Count(out, `"existing":true`) != 1 {
		t.Errorf("json = %s, want existing once", out)
	}
}

// A row tells whether the profile was changed, and a rename shows both names.
func TestRunAudit_RemoveAndRename(t *testing.T) {
	stubNow(t, time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC))
	dir := t.TempDir()
	t.Setenv("OPLOAD_AUDIT_LOG", dir)
	log := `{"v":1,"ts":"2026-06-11T11:00:00Z","item":"GONE","vault":"Work","mode":"remove","removed":true}
{"v":1,"ts":"2026-06-11T11:01:00Z","item":"ABSENT","mode":"remove"}
{"v":1,"ts":"2026-06-11T11:02:00Z","item":"BROKEN","mode":"remove","error":"internal"}
{"v":1,"ts":"2026-06-11T11:03:00Z","item":"NEW1","vault":"Work","mode":"rename","renamed":true,"old_name":"OLD1"}
{"v":1,"ts":"2026-06-11T11:04:00Z","item":"NEW2","mode":"rename","old_name":"OLD2"}
{"v":1,"ts":"2026-06-11T11:05:00Z","item":"NEW3","mode":"rename","error":"name_taken","old_name":"OLD3"}
{"v":1,"ts":"2026-06-11T11:06:00Z","mode":"rename","error":"bad_request"}
{"v":1,"ts":"2026-06-11T11:07:00Z","item":"OTHER","vault":"Work","mode":"get","cached":true}
`
	if err := os.WriteFile(filepath.Join(dir, "access-2026-06-11.log"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	// not auditTableCell: it counts bytes, and the arrow has three
	for mode, rows := range map[string][]string{
		"remove": {"GONE Work remove - ", "ABSENT remove (not there) - ", "BROKEN remove - "},
		"rename": {"OLD1 → NEW1 Work rename - ", "OLD2 → NEW2 rename (no change) - ", "OLD3 → NEW3 rename - "},
	} {
		out := runAuditToString(t, "--mode", mode)
		text := strings.Join(strings.Fields(out), " ")
		for _, row := range rows {
			if !strings.Contains(text, " "+row) {
				t.Errorf("no row %q:\n%s", row, out)
			}
		}
		if strings.Contains(text, "OTHER") || strings.Count(out, " "+mode) != map[string]int{"remove": 3, "rename": 4}[mode] {
			t.Errorf("--mode %s:\n%s", mode, out)
		}
	}
	// a name also finds the rename that ended it
	for item, want := range map[string]int{"old1": 1, "new1": 1, "OLD": 3} {
		if out := runAuditToString(t, "--item", item, "--json"); strings.Count(out, "\n") != want {
			t.Errorf("--item %s:\n%s, want %d rows", item, out, want)
		}
	}
	var help strings.Builder
	if err := runAudit([]string{"-h"}, io.Discard, &help); err == nil || !strings.Contains(help.String(), " remove, rename,") {
		t.Errorf("err = %v, help:\n%s", err, help.String())
	}
}

// What is no regular file in the audit folder is skipped with a note.
func TestRunAudit_SkipsNoRegularFile(t *testing.T) {
	now := time.Date(2025, 7, 15, 12, 0, 0, 0, time.UTC)
	for kind, create := range notRegularFiles {
		if kind == "directory" {
			continue // skipped without a note, as any directory there
		}
		t.Run(kind, func(t *testing.T) {
			setupAuditQueryFixture(t, now)
			dir := shortTempDir(t)
			if err := os.CopyFS(dir, os.DirFS(os.Getenv("OPLOAD_AUDIT_LOG"))); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPLOAD_AUDIT_LOG", dir)
			path := filepath.Join(dir, "access-2025-07-13.log") // sorts before the others
			if err := create(t, path); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			withinASecond(t, path, func() {
				if err := runAudit([]string{"--json"}, &out, &errOut); err != nil {
					t.Errorf("runAudit: %v", err)
				}
			})
			if n := strings.Count(out.String(), "\n"); n != 4 {
				t.Errorf("%d entries, want the 4 of the other files:\n%s", n, out.String())
			}
			if want := "warn: audit log skipped: " + path + " is not a regular file\n"; errOut.String() != want {
				t.Errorf("stderr = %q, want %q", errOut.String(), want)
			}
		})
	}
}

// Any other file that cannot be read still fails the query: a list without its
// entries would look complete.
func TestRunAudit_UnreadableFileFails(t *testing.T) {
	setupAuditQueryFixture(t, time.Date(2025, 7, 15, 12, 0, 0, 0, time.UTC))
	link := filepath.Join(os.Getenv("OPLOAD_AUDIT_LOG"), "access-2025-07-13.log")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), link); err != nil {
		t.Fatal(err)
	}
	if err := runAudit(nil, io.Discard, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v, want the failed open", err)
	}
}

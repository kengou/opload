package main

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setupTestAuditDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("OPLOAD_AUDIT_LOG", dir)
	return dir
}

func stubUsername(t *testing.T, name string) {
	t.Helper()
	orig := currentUsername
	currentUsername = func() string { return name }
	t.Cleanup(func() { currentUsername = orig })
}

func readAuditEntries(t *testing.T, dir string) []auditEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var result []auditEntry
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "access-") || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var ae auditEntry
			if err := json.Unmarshal([]byte(line), &ae); err != nil {
				t.Fatalf("invalid JSON line %q: %v", line, err)
			}
			result = append(result, ae)
		}
	}
	return result
}

func TestWriteAuditEntry_CreatesLogFile(t *testing.T) {
	dir := setupTestAuditDir(t)
	now := time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC)
	stubNow(t, now)
	stubUsername(t, "testuser")

	writeAuditEntry(auditEntry{Mode: "eager", Vault: "Work", Item: "AWS Key"}, io.Discard)

	expected := filepath.Join(dir, "access-2025-07-15.log")
	info, err := os.Stat(expected)
	if err != nil {
		t.Fatalf("log file not created: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("log file perm = %o, want 0600", perm)
	}
}

func TestWriteAuditEntry_AppendsMultipleEntries(t *testing.T) {
	dir := setupTestAuditDir(t)
	now := time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC)
	stubNow(t, now)
	stubUsername(t, "testuser")

	writeAuditEntry(auditEntry{Mode: "eager", Vault: "Work", Item: "Key1"}, io.Discard)
	writeAuditEntry(auditEntry{Mode: "eager", Vault: "Work", Item: "Key2"}, io.Discard)
	writeAuditEntry(auditEntry{Mode: "shell", Vault: "Personal", Item: "Key3"}, io.Discard)

	entries := readAuditEntries(t, dir)
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(entries))
	}
	if entries[0].Item != "Key1" || entries[1].Item != "Key2" || entries[2].Item != "Key3" {
		t.Errorf("entries = %+v", entries)
	}
}

func TestWriteAuditEntry_FieldsPresent(t *testing.T) {
	dir := setupTestAuditDir(t)
	now := time.Date(2025, 7, 15, 14, 30, 0, 0, time.UTC)
	stubNow(t, now)
	stubUsername(t, "alice")

	cached := true
	writeAuditEntry(auditEntry{
		Mode:   "eager",
		Vault:  "Work",
		Item:   "DB Password",
		Cached: &cached,
	}, io.Discard)

	entries := readAuditEntries(t, dir)
	if len(entries) != 1 {
		t.Fatal("expected 1 entry")
	}
	e := entries[0]
	if e.Ts != "2025-07-15T14:30:00Z" {
		t.Errorf("ts = %q", e.Ts)
	}
	if e.PID == 0 {
		t.Error("pid should be non-zero")
	}
	if e.PPID == 0 {
		t.Error("ppid should be non-zero")
	}
	if e.PName == "" {
		t.Error("pname should be non-empty")
	}
	if e.User != "alice" {
		t.Errorf("user = %q, want alice", e.User)
	}
	if e.Mode != "eager" {
		t.Errorf("mode = %q", e.Mode)
	}
	if e.Vault != "Work" {
		t.Errorf("vault = %q", e.Vault)
	}
	if e.Item != "DB Password" {
		t.Errorf("item = %q", e.Item)
	}
	if e.Cached == nil || !*e.Cached {
		t.Error("cached should be true")
	}
	if e.Error != "" {
		t.Errorf("error should be empty, got %q", e.Error)
	}
}

func TestWriteAuditEntry_OmitemptyFields(t *testing.T) {
	dir := setupTestAuditDir(t)
	stubNow(t, time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC))
	stubUsername(t, "testuser")

	writeAuditEntry(auditEntry{Mode: "cache-clear"}, io.Discard)

	data, err := os.ReadFile(filepath.Join(dir, "access-2025-07-15.log"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(data))

	if strings.Contains(line, `"vault"`) {
		t.Error("vault field should be omitted when empty")
	}
	if strings.Contains(line, `"item"`) {
		t.Error("item field should be omitted when empty")
	}
	if strings.Contains(line, `"cached"`) {
		t.Error("cached field should be omitted when nil")
	}
	if strings.Contains(line, `"error"`) {
		t.Error("error field should be omitted when empty")
	}
}

func TestWriteAuditEntry_CachedFalseSerialised(t *testing.T) {
	dir := setupTestAuditDir(t)
	stubNow(t, time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC))
	stubUsername(t, "testuser")

	cached := false
	writeAuditEntry(auditEntry{Mode: "eager", Cached: &cached}, io.Discard)

	data, err := os.ReadFile(filepath.Join(dir, "access-2025-07-15.log"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(data))
	if !strings.Contains(line, `"cached":false`) {
		t.Errorf("cached:false should be serialised, got: %s", line)
	}
}

func TestPurgeOldAuditLogs(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC)

	oldFile := filepath.Join(dir, "access-2025-06-28.log")
	if err := os.WriteFile(oldFile, []byte(`{"mode":"test"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	recentFile := filepath.Join(dir, "access-2025-07-10.log")
	if err := os.WriteFile(recentFile, []byte(`{"mode":"test"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	todayFile := filepath.Join(dir, "access-2025-07-15.log")
	if err := os.WriteFile(todayFile, []byte(`{"mode":"test"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	unrelatedFile := filepath.Join(dir, "something.cache")
	if err := os.WriteFile(unrelatedFile, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	purgeOldAuditLogs(dir, now, io.Discard)

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Error("old log (17 days) should have been deleted")
	}
	if _, err := os.Stat(recentFile); err != nil {
		t.Error("recent log (5 days) should still exist")
	}
	if _, err := os.Stat(todayFile); err != nil {
		t.Error("today's log should still exist")
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Error("unrelated file should be untouched")
	}
}

func TestPurgeOldAuditLogs_ExactBoundary(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC)

	exactlyOld := filepath.Join(dir, "access-2025-07-01.log")
	if err := os.WriteFile(exactlyOld, []byte(`{}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	justInside := filepath.Join(dir, "access-2025-07-02.log")
	if err := os.WriteFile(justInside, []byte(`{}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	purgeOldAuditLogs(dir, now, io.Discard)

	if _, err := os.Stat(exactlyOld); !os.IsNotExist(err) {
		t.Error("file exactly at 14 days should be deleted")
	}
	if _, err := os.Stat(justInside); err != nil {
		t.Error("file at 13 days should be kept")
	}
}

func TestParentProcessName(t *testing.T) {
	name := parentProcessName(os.Getppid())
	if name == "" || name == "unknown" {
		t.Skipf("could not resolve parent name (ppid=%d), skipping on this platform", os.Getppid())
	}
}

func TestParentProcessName_InvalidPID(t *testing.T) {
	name := parentProcessName(999999999)
	if name != "unknown" {
		t.Errorf("expected unknown for invalid PID, got %q", name)
	}
}

// stubParentProcessName replaces the memoized parent-name resolver so the
// test doesn't depend on the platform/CI process tree.
// Tests using this helper must NOT use t.Parallel().
func stubParentProcessName(t *testing.T, name string) {
	t.Helper()
	orig := cachedParentProcessName
	cachedParentProcessName = func() string { return name }
	t.Cleanup(func() { cachedParentProcessName = orig })
}

// The parent process name must flow into every audit entry — the environment-
// dependent TestParentProcessName above skips in sandboxes, so this pins the
// plumbing deterministically.
func TestWriteAuditEntry_ParentProcessNameFlows(t *testing.T) {
	dir := setupTestAuditDir(t)
	stubNow(t, time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC))
	stubUsername(t, "testuser")
	stubParentProcessName(t, "zsh-test")

	writeAuditEntry(auditEntry{Mode: "eager", Vault: "Work", Item: "Key"}, io.Discard)

	entries := readAuditEntries(t, dir)
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	if entries[0].PName != "zsh-test" {
		t.Errorf("PName = %q, want %q", entries[0].PName, "zsh-test")
	}
	if entries[0].User != "testuser" {
		t.Errorf("User = %q, want %q", entries[0].User, "testuser")
	}
}

func TestAuditLogDir_EnvOverride(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", "/tmp/custom-audit")
	dir, err := auditLogDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != "/tmp/custom-audit" {
		t.Errorf("got %q, want /tmp/custom-audit", dir)
	}
}

func TestAuditLogDir_FallsToXDGStateHome(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", "")
	t.Setenv("XDG_STATE_HOME", "/tmp/test-state")
	dir, err := auditLogDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != "/tmp/test-state/opload" {
		t.Errorf("got %q, want /tmp/test-state/opload", dir)
	}
}

func TestWriteAuditEntry_FailureWarns(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", "/nonexistent/readonly/path")
	stubNow(t, time.Now())
	stubUsername(t, "testuser")

	var buf strings.Builder
	writeAuditEntry(auditEntry{Mode: "eager"}, &buf)

	if !strings.Contains(buf.String(), "warn:") {
		t.Errorf("expected warning on failure, got: %q", buf.String())
	}
}

// Only the agent's own entries carry the agent's identity.
func TestWriteAuditEntry_UntraceableIsNotThisProcess(t *testing.T) {
	dir := setupTestAuditDir(t)
	writeAuditEntry(auditEntry{Mode: "get", PName: "x", Trace: traceUntraceable}, io.Discard)
	if rows := readAuditEntries(t, dir); len(rows) != 1 || rows[0].PID != 0 || rows[0].PPID != 0 || rows[0].PName != "x" {
		t.Errorf("audit rows = %+v, want one without a pid", rows)
	}
}

func TestWriteAuditEntry_DirPermissions(t *testing.T) {
	parent := t.TempDir()
	auditDir := filepath.Join(parent, "audit-subdir")
	t.Setenv("OPLOAD_AUDIT_LOG", auditDir)
	stubNow(t, time.Now())
	stubUsername(t, "testuser")

	writeAuditEntry(auditEntry{Mode: "eager"}, io.Discard)

	info, err := os.Stat(auditDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0700 {
		t.Errorf("audit dir perm = %o, want 0700", perm)
	}
}

// The agent is the long-lived audit writer, so purging must re-run as days
// pass, not once per process: a 30-day-old agent must not keep day-0 logs.
func TestWriteAuditEntry_PurgesDailyInLongLivedProcess(t *testing.T) {
	dir := setupTestAuditDir(t)
	stubUsername(t, "testuser")
	auditPurge.lastDay = ""
	t.Cleanup(func() { auditPurge.lastDay = "" })

	day0 := time.Date(2025, 7, 15, 10, 0, 0, 0, time.UTC)
	stale := filepath.Join(dir, "access-2025-06-01.log")
	if err := os.WriteFile(stale, []byte(`{}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	stubNow(t, day0)
	writeAuditEntry(auditEntry{Mode: "get"}, io.Discard)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("pre-existing stale log should be purged on the first write")
	}
	day0Log := filepath.Join(dir, "access-2025-07-15.log")
	if _, err := os.Stat(day0Log); err != nil {
		t.Fatalf("day-0 log missing: %v", err)
	}

	stubNow(t, day0.AddDate(0, 0, 30))
	writeAuditEntry(auditEntry{Mode: "get"}, io.Discard)
	if _, err := os.Stat(day0Log); !os.IsNotExist(err) {
		t.Error("day-0 log should be purged by a write 30 days later in the same process")
	}
}

func TestRefVault(t *testing.T) {
	if got := refVault("op://Work/abc/credential"); got != "Work" {
		t.Errorf("refVault = %q, want Work", got)
	}
}

// notRegularFiles creates what an open must refuse at path, by kind. A path for
// the socket must be short: use shortTempDir.
var notRegularFiles = map[string]func(t *testing.T, path string) error{
	"FIFO":      func(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0600) },
	"directory": func(_ *testing.T, path string) error { return os.Mkdir(path, 0700) },
	"socket": func(t *testing.T, path string) error {
		l, err := net.Listen("unix", path)
		if err == nil {
			t.Cleanup(func() { l.Close() })
		}
		return err
	},
	"symlink to a FIFO": func(_ *testing.T, path string) error {
		if err := syscall.Mkfifo(path+".fifo", 0600); err != nil {
			return err
		}
		return os.Symlink(path+".fifo", path)
	},
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "oplt") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// withinASecond runs fn, which must not wait for the other end of the FIFO at
// path. If it does, the test fails and the other end is opened, so that nothing
// stays blocked.
func withinASecond(t *testing.T, path string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("not done after 1s")
		releaseFIFO(path, done)
	}
}

// releaseFIFO is both ends of the FIFO at path, again and again, until done.
func releaseFIFO(path string, done <-chan struct{}) {
	for {
		f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
		select {
		case <-done:
		case <-time.After(10 * time.Millisecond):
		}
		if err == nil {
			f.Close()
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

// What is no regular file at the day log's path is a failed write, not a wait.
func TestWriteAuditEntry_NoRegularFile(t *testing.T) {
	for kind, create := range notRegularFiles {
		t.Run(kind, func(t *testing.T) {
			dir := shortTempDir(t)
			t.Setenv("OPLOAD_AUDIT_LOG", dir)
			stubNow(t, goldenTime)
			doctorAgentFailedWrites(t, 0)
			path := filepath.Join(dir, "access-2026-01-02.log")
			if err := create(t, path); err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			withinASecond(t, path, func() { writeAuditEntry(auditEntry{Mode: "get"}, &log) })
			if want := "warn: audit log open: " + path + " is not a regular file\n"; log.String() != want {
				t.Errorf("log = %q, want %q", log.String(), want)
			}
			if status, detail := checkAuditWrite(); status != statusFail || !strings.HasPrefix(detail, "1 ") {
				t.Errorf("doctor: %s, %s; want one failed write", status, detail)
			}
		})
	}
}

func TestWriteAuditEntry_ThroughSymlink(t *testing.T) {
	dir := setupTestAuditDir(t)
	stubNow(t, goldenTime)
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "access-2026-01-02.log")); err != nil {
		t.Fatal(err)
	}
	writeAuditEntry(auditEntry{Mode: "get"}, io.Discard)
	if rows := readAuditEntries(t, dir); len(rows) != 2 || rows[1].Mode != "get" {
		t.Errorf("rows = %+v, want the old one and a get", rows)
	}
}

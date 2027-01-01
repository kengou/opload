package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

const settingsMarker = "LEAK-MARKER"

// settingsGoodValues holds one valid value for each known key.
var settingsGoodValues = map[string]string{
	"OPLOAD_CACHE_TTL": "45m",
	"OPLOAD_CLEAR_ON":  "lock,sleep",
	"OPLOAD_ACCOUNT":   "work",
}

// settingsTestPath points the settings file at a fresh directory, clears the
// known keys from the environment and returns the path; nothing exists there.
func settingsTestPath(t *testing.T) string {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "cfg")
	t.Setenv("XDG_CONFIG_HOME", cfg)
	for key := range settingsGoodValues {
		t.Setenv(key, "")
	}
	return filepath.Join(cfg, "opload", "agent.env")
}

// settingsTestFile is settingsTestPath with a file of exactly this mode.
func settingsTestFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := settingsTestPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	settingsWriteRaw(t, path, content, mode)
	return path
}

func settingsWriteRaw(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // beat the umask
		t.Fatal(err)
	}
}

func settingsRequireContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", path, got, err, want)
	}
}

func settingsRequireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != want {
		t.Errorf("%s has mode %o, want %o", path, fi.Mode().Perm(), want)
	}
}

func settingsRequireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists (stat error %v)", path, err)
	}
}

// runConfigCLI runs `opload config args...` and returns the exit code, stdout,
// and everything the user would see on stderr, a plain error included.
func runConfigCLI(args ...string) (exit int, stdout, stderr string) {
	var out, errOut strings.Builder
	err := run(append([]string{"config"}, args...), &out, &errOut)
	if err != nil {
		errOut.WriteString(err.Error())
	}
	return exitCodeOf(err), out.String(), errOut.String()
}

func TestSettingsPath(t *testing.T) {
	want := settingsTestPath(t)
	t.Setenv("OPLOAD_PROFILE", "/elsewhere/profile.env")
	if got, err := settingsPath(); err != nil || got != want {
		t.Errorf("settingsPath() = %q, %v; want %q", got, err, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/x")
	if got, err := settingsPath(); err != nil || got != "/home/x/.config/opload/agent.env" {
		t.Errorf("settingsPath() without XDG_CONFIG_HOME = %q, %v", got, err)
	}
}

func TestSettingsLoad_MissingFile(t *testing.T) {
	path := settingsTestPath(t)
	s, err := loadAgentSettings()
	if err != nil {
		t.Fatal(err)
	}
	if s.path != path || len(s.values) != 0 || len(s.unknown) != 0 {
		t.Errorf("settings = %+v, want none", s)
	}
}

func TestSettingsLoad_Parses(t *testing.T) {
	settingsTestFile(t, `
# a comment
OPLOAD_CACHE_TTL=45m
export OPLOAD_CLEAR_ON = lock,sleep

OPLOAD_ACCOUNT="'work'"
OPLOAD_FROM_THE_FUTURE=whatever
`, 0600)
	s, err := loadAgentSettings()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"OPLOAD_CACHE_TTL": "45m",
		"OPLOAD_CLEAR_ON":  "lock,sleep",
		"OPLOAD_ACCOUNT":   "'work'", // one level of quotes only
	}
	if !maps.Equal(s.values, want) {
		t.Errorf("values = %v, want %v", s.values, want)
	}
	if !slices.Equal(s.unknown, []string{"OPLOAD_FROM_THE_FUTURE"}) {
		t.Errorf("unknown = %v", s.unknown)
	}
}

func TestSettingsLoad_BadLineNamesLineAndKeyNotValue(t *testing.T) {
	cases := []struct{ name, line, key string }{
		{"ttl", "OPLOAD_CACHE_TTL=" + settingsMarker, "OPLOAD_CACHE_TTL"},
		{"negative ttl", "OPLOAD_CACHE_TTL=-5m", "OPLOAD_CACHE_TTL"},
		{"clear on", "OPLOAD_CLEAR_ON=" + settingsMarker, "OPLOAD_CLEAR_ON"},
		{"clear on order", "OPLOAD_CLEAR_ON=sleep,lock", "OPLOAD_CLEAR_ON"},
		{"account", "OPLOAD_ACCOUNT=" + settingsMarker + "\x1b[2J", "OPLOAD_ACCOUNT"},
		{"duplicate", "OPLOAD_ACCOUNT=" + settingsMarker + "\nOPLOAD_ACCOUNT=" + settingsMarker, "OPLOAD_ACCOUNT"},
		{"no equals", settingsMarker, ""},
		{"bad name", settingsMarker + "+x=1", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settingsTestFile(t, "# one\n\n"+tc.line+"\n", 0600)
			_, err := loadAgentSettings()
			if err == nil {
				t.Fatal("no error")
			}
			if !errors.Is(err, errBadSettings) {
				t.Errorf("err = %v does not wrap errBadSettings", err)
			}
			line := "line 3"
			if tc.name == "duplicate" {
				line = "line 4"
			}
			if !strings.Contains(err.Error(), line) || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("err = %v, want %q and %q", err, line, tc.key)
			}
			if strings.Contains(err.Error(), settingsMarker) || strings.Contains(err.Error(), "-5m") {
				t.Errorf("err = %q contains the value", err)
			}
		})
	}
}

func TestSettingsLoad_RefusesLooseFile(t *testing.T) {
	for _, mode := range []os.FileMode{0620, 0602} {
		path := settingsTestFile(t, "OPLOAD_CACHE_TTL="+settingsMarker+"\n", mode)
		check := func(what string) {
			t.Helper()
			_, err := loadAgentSettings()
			if err == nil || !errors.Is(err, errBadSettings) || !strings.Contains(err.Error(), "chmod 600") {
				t.Errorf("%s, mode %o: err = %v, want a chmod 600 hint", what, mode, err)
				return
			}
			if strings.Contains(err.Error(), "line ") || strings.Contains(err.Error(), "OPLOAD_CACHE_TTL") {
				t.Errorf("%s, mode %o: err = %v; the file was parsed", what, mode, err)
			}
		}
		check("file")
		target := filepath.Join(t.TempDir(), "real.env")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		check("symlink")
	}
}

func TestSettingsLoad_ReadsSymlinkToPrivateFile(t *testing.T) {
	path := settingsTestPath(t)
	target := filepath.Join(t.TempDir(), "real.env")
	settingsWriteRaw(t, target, "OPLOAD_ACCOUNT=work\n", 0600)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if s, err := loadAgentSettings(); err != nil || s.values["OPLOAD_ACCOUNT"] != "work" {
		t.Errorf("values = %v, %v", s.values, err)
	}
}

func TestSettingsLoad_RefusesNonRegularFile(t *testing.T) {
	path := settingsTestPath(t)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAgentSettings(); !errors.Is(err, errBadSettings) {
		t.Errorf("err = %v, want errBadSettings for a directory", err)
	}
}

func TestSettingsCheckOwner(t *testing.T) {
	uid := uint32(os.Getuid()) //nolint:gosec // G115: a uid fits
	if err := checkOwner(uid); err != nil {
		t.Errorf("own file refused: %v", err)
	}
	if err := checkOwner(uid + 1); err == nil {
		t.Error("another user's file accepted")
	}
}

func TestSettingsLookup(t *testing.T) {
	settingsTestPath(t)
	s := agentSettings{values: map[string]string{"OPLOAD_ACCOUNT": "file"}}
	if got := s.lookup("OPLOAD_ACCOUNT"); got != "file" {
		t.Errorf("empty variable: lookup = %q, want file", got)
	}
	t.Setenv("OPLOAD_ACCOUNT", "env")
	if got := s.lookup("OPLOAD_ACCOUNT"); got != "env" {
		t.Errorf("set variable: lookup = %q, want env", got)
	}
	if got := s.lookup("OPLOAD_CLEAR_ON"); got != "" {
		t.Errorf("unset key: lookup = %q", got)
	}
}

func TestConfigSet_KeepsOtherLines(t *testing.T) {
	path := settingsTestFile(t, "# mine\nexport OPLOAD_CLEAR_ON=off\n\n  # two\nFUTURE='x'\nOPLOAD_ACCOUNT=work", 0644)
	if exit, out, errOut := runConfigCLI("set", "OPLOAD_CLEAR_ON", "lock"); exit != 0 || out != "" ||
		!strings.Contains(errOut, "next starts") {
		t.Fatalf("exit %d, stdout %q, stderr %q", exit, out, errOut)
	}
	settingsRequireContent(t, path, "# mine\nOPLOAD_CLEAR_ON=lock\n\n  # two\nFUTURE='x'\nOPLOAD_ACCOUNT=work")
	settingsRequireMode(t, path, 0600)

	if exit, _, errOut := runConfigCLI("set", "OPLOAD_CACHE_TTL", "5m"); exit != 0 {
		t.Fatalf("exit %d, stderr %q", exit, errOut)
	}
	settingsRequireContent(t, path, "# mine\nOPLOAD_CLEAR_ON=lock\n\n  # two\nFUTURE='x'\nOPLOAD_ACCOUNT=work\nOPLOAD_CACHE_TTL=5m\n")
}

func TestConfigSet_CreatesPrivateFileAndGetReadsItBack(t *testing.T) {
	path := settingsTestPath(t)
	for key, value := range settingsGoodValues {
		if exit, _, errOut := runConfigCLI("set", key, value); exit != 0 {
			t.Fatalf("set %s: exit %d, stderr %q", key, exit, errOut)
		}
		if exit, out, errOut := runConfigCLI("get", key); exit != 0 || out != value+"\n" {
			t.Errorf("get %s: exit %d, stdout %q, stderr %q", key, exit, out, errOut)
		}
	}
	settingsRequireMode(t, path, 0600)
	settingsRequireMode(t, filepath.Dir(path), 0700)
	if s, err := loadAgentSettings(); err != nil || !maps.Equal(s.values, settingsGoodValues) {
		t.Errorf("loaded %v, %v", s.values, err)
	}
}

// settingsRequireRefused sets key to value once with no file and once with an
// existing one: both exit 1 without the value in the output or a change on disk.
func settingsRequireRefused(t *testing.T, key, value, leak string) {
	t.Helper()
	missing := settingsTestPath(t)
	exit, out, errOut := runConfigCLI("set", key, value)
	if exit != exitFailure || out != "" || !strings.Contains(errOut, key) || strings.Contains(errOut, leak) {
		t.Errorf("%s, no file: exit %d, stdout %q, stderr %q", key, exit, out, errOut)
	}
	settingsRequireAbsent(t, missing)

	const content = "# mine\nOPLOAD_ACCOUNT=old\nFUTURE=1"
	path := settingsTestFile(t, content, 0600)
	exit, out, errOut = runConfigCLI("set", key, value)
	if exit != exitFailure || out != "" || !strings.Contains(errOut, key) || strings.Contains(errOut, leak) {
		t.Errorf("%s, with a file: exit %d, stdout %q, stderr %q", key, exit, out, errOut)
	}
	settingsRequireContent(t, path, content)
}

func TestConfigSet_BadValueWritesNothing(t *testing.T) {
	for _, key := range []string{"OPLOAD_CACHE_TTL", "OPLOAD_CLEAR_ON"} {
		settingsRequireRefused(t, key, settingsMarker, settingsMarker)
	}
}

func TestConfigSet_ControlCharactersRefusedForEveryKey(t *testing.T) {
	settingsRequireRefused(t, "OPLOAD_ACCOUNT", "x\nOPLOAD_CLEAR_ON=evil", "evil")
	for key, value := range settingsGoodValues {
		for _, c := range []string{"\n", "\r", "\x1b", "\x7f"} {
			settingsRequireRefused(t, key, value+c+settingsMarker, settingsMarker)
			settingsRequireRefused(t, key, value+c, value+c)
		}
	}
}

func TestConfigSet_ValueMustReadBackAsGiven(t *testing.T) {
	for _, value := range []string{`"` + settingsMarker + `"`, `'` + settingsMarker + `'`, settingsMarker + " ", " " + settingsMarker} {
		settingsRequireRefused(t, "OPLOAD_ACCOUNT", value, settingsMarker)
		_, _, errOut := runConfigCLI("set", "OPLOAD_ACCOUNT", value)
		if !strings.Contains(errOut, "quotes and spaces") {
			t.Errorf("stderr = %q, want the reason", errOut)
		}
	}
	for key, value := range settingsGoodValues {
		settingsRequireRefused(t, key, `"`+value+`"`, `"`+value+`"`)
	}
}

func TestConfigSet_EmptyValuePointsToUnset(t *testing.T) {
	path := settingsTestPath(t)
	exit, _, errOut := runConfigCLI("set", "OPLOAD_ACCOUNT", "")
	if exit != exitFailure || !strings.Contains(errOut, "config unset OPLOAD_ACCOUNT") {
		t.Errorf("exit %d, stderr %q", exit, errOut)
	}
	settingsRequireAbsent(t, path)
}

// A bad value for another key must not block repairing this one.
func TestConfigSet_RepairsTwoBadValuesOneByOne(t *testing.T) {
	path := settingsTestFile(t, "OPLOAD_CACHE_TTL=bogus\nOPLOAD_CLEAR_ON=never\n", 0600)
	if exit, _, errOut := runConfigCLI("set", "OPLOAD_CLEAR_ON", "lock"); exit != 0 {
		t.Fatalf("first set: exit %d, stderr %q", exit, errOut)
	}
	settingsRequireContent(t, path, "OPLOAD_CACHE_TTL=bogus\nOPLOAD_CLEAR_ON=lock\n")
	if exit, _, errOut := runConfigCLI("set", "OPLOAD_CACHE_TTL", "5m"); exit != 0 {
		t.Fatalf("second set: exit %d, stderr %q", exit, errOut)
	}
	if _, err := loadAgentSettings(); err != nil {
		t.Errorf("repaired file does not load: %v", err)
	}
}

func TestConfigSet_ReplacesDuplicateLines(t *testing.T) {
	path := settingsTestFile(t, "OPLOAD_ACCOUNT=a\n# c\nOPLOAD_ACCOUNT=b\n", 0600)
	if exit, _, errOut := runConfigCLI("set", "OPLOAD_ACCOUNT", "work"); exit != 0 {
		t.Fatalf("exit %d, stderr %q", exit, errOut)
	}
	settingsRequireContent(t, path, "OPLOAD_ACCOUNT=work\n# c\n")
}

// Rewriting a loose file as 0600 would make whatever another user put into it
// look trusted, so the writer refuses it like the loader does.
func TestConfigWrite_RefusesLooseFile(t *testing.T) {
	const content = "OPLOAD_ACCOUNT=evil\n"
	path := settingsTestFile(t, content, 0620)
	for _, args := range [][]string{{"set", "OPLOAD_CLEAR_ON", "lock"}, {"unset", "OPLOAD_ACCOUNT"}} {
		if exit, _, errOut := runConfigCLI(args...); exit != exitFailure || !strings.Contains(errOut, "chmod 600") {
			t.Errorf("%s: exit %d, stderr %q", args[0], exit, errOut)
		}
		settingsRequireContent(t, path, content)
		settingsRequireMode(t, path, 0620)
	}
}

func TestConfigSet_KeepsSymlink(t *testing.T) {
	for _, dangling := range []bool{false, true} {
		path := settingsTestPath(t)
		target := filepath.Join(t.TempDir(), "real.env")
		if !dangling {
			settingsWriteRaw(t, target, "OPLOAD_ACCOUNT=old\n", 0600)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if exit, _, errOut := runConfigCLI("set", "OPLOAD_ACCOUNT", "work"); exit != 0 {
			t.Fatalf("dangling %v: exit %d, stderr %q", dangling, exit, errOut)
		}
		requireSymlink(t, path)
		settingsRequireContent(t, target, "OPLOAD_ACCOUNT=work\n")
		settingsRequireMode(t, target, 0600)
	}
}

// The file at the end of a dangling symlink is private from the start, before
// writeFileAtomic replaces it. Not parallel: it changes the process umask.
func TestSettingsTarget_DanglingSymlinkModeIgnoresUmask(t *testing.T) {
	for _, umask := range []int{0, 0o077, 0o277} {
		t.Run(fmt.Sprintf("umask %03o", umask), func(t *testing.T) {
			path := settingsTestPath(t)
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(dir, "real.env")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(want, path); err != nil {
				t.Fatal(err)
			}
			old := syscall.Umask(umask)
			t.Cleanup(func() { syscall.Umask(old) })
			target, err := settingsTarget(path)
			if err != nil || target != want {
				t.Fatalf("settingsTarget = %q, %v; want %q", target, err, want)
			}
			requireSymlink(t, path)
			settingsRequireMode(t, want, 0600)

			if exit, _, errOut := runConfigCLI("set", "OPLOAD_ACCOUNT", "work"); exit != 0 {
				t.Fatalf("exit %d, stderr %q", exit, errOut)
			}
			settingsRequireContent(t, want, "OPLOAD_ACCOUNT=work\n")
			settingsRequireMode(t, want, 0600)
		})
	}
}

// A refused value is refused before the disk is touched: no directory, no lock
// file, and no file at the far end of a dangling symlink.
func TestConfigSet_RefusedValueCreatesNothing(t *testing.T) {
	for _, value := range []string{`"` + settingsMarker + `"`, settingsMarker + " ", settingsMarker + "\n"} {
		path := settingsTestPath(t)
		if exit, _, _ := runConfigCLI("set", "OPLOAD_ACCOUNT", value); exit != exitFailure {
			t.Errorf("%q, no directory: exit %d", value, exit)
		}
		settingsRequireAbsent(t, filepath.Dir(path))

		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		targetDir := t.TempDir()
		if err := os.Symlink(filepath.Join(targetDir, "real.env"), path); err != nil {
			t.Fatal(err)
		}
		exit, out, errOut := runConfigCLI("set", "OPLOAD_ACCOUNT", value)
		if exit != exitFailure || strings.Contains(out+errOut, settingsMarker) {
			t.Errorf("%q, dangling symlink: exit %d, stdout %q, stderr %q", value, exit, out, errOut)
		}
		requireSymlink(t, path)
		for dir, want := range map[string]int{targetDir: 0, filepath.Dir(path): 1} { // 1 is the link
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != want {
				t.Errorf("%q: %s holds %v, %v; want %d entries", value, dir, entries, err, want)
			}
		}
	}
}

func TestConfigUnknownKeyExitsTwo(t *testing.T) {
	path := settingsTestPath(t)
	for _, args := range [][]string{{"set", "OPLOAD_NOPE", "x"}, {"get", "OPLOAD_NOPE"}, {"unset", "OPLOAD_NOPE"}} {
		if exit, out, errOut := runConfigCLI(args...); exit != exitUsage || out != "" || !strings.Contains(errOut, "OPLOAD_CLEAR_ON") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want 2 and the known keys", args, exit, out, errOut)
		}
	}
	// Swapped arguments put the value where the key belongs, so it is not echoed.
	for _, args := range [][]string{{"set", "OPLOAD_NOPE", settingsMarker}, {"get", settingsMarker}} {
		if exit, out, errOut := runConfigCLI(args...); exit != exitUsage || strings.Contains(out+errOut, settingsMarker) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want 2 without the typed text", args[0], exit, out, errOut)
		}
	}
	settingsRequireAbsent(t, filepath.Dir(path))
}

// The app reads "exit 1, nothing on stdout" as "not set", so a bad line for
// another key must not make this one look unset.
func TestConfigGet_IgnoresOtherBadLines(t *testing.T) {
	for name, other := range map[string]string{
		"bad value": "OPLOAD_CACHE_TTL=" + settingsMarker,
		"duplicate": "OPLOAD_CLEAR_ON=lock\nOPLOAD_CLEAR_ON=" + settingsMarker,
		"no equals": settingsMarker,
	} {
		t.Run(name, func(t *testing.T) {
			settingsTestFile(t, other+"\nOPLOAD_ACCOUNT=work\n", 0600)
			exit, out, errOut := runConfigCLI("get", "OPLOAD_ACCOUNT")
			if exit != 0 || out != "work\n" || strings.Contains(errOut, settingsMarker) {
				t.Errorf("exit %d, stdout %q, stderr %q; want 0 and the value", exit, out, errOut)
			}
			if _, err := loadAgentSettings(); !errors.Is(err, errBadSettings) {
				t.Errorf("loadAgentSettings() = %v; the agent's loader must stay strict", err)
			}
		})
	}
}

func TestConfigGet_RefusesItsOwnBadLine(t *testing.T) {
	for name, content := range map[string]string{
		"bad value": "# one\nOPLOAD_CLEAR_ON=" + settingsMarker + "\n",
		"duplicate": "OPLOAD_CLEAR_ON=lock\nOPLOAD_CLEAR_ON=" + settingsMarker + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			settingsTestFile(t, content, 0600)
			exit, out, errOut := runConfigCLI("get", "OPLOAD_CLEAR_ON")
			if exit != exitFailure || out != "" || strings.Contains(errOut, settingsMarker) ||
				!strings.Contains(errOut, "line 2") || !strings.Contains(errOut, "OPLOAD_CLEAR_ON") {
				t.Errorf("exit %d, stdout %q, stderr %q; want 1, line and key", exit, out, errOut)
			}
		})
	}
}

func TestConfigGet_RefusesLooseFile(t *testing.T) {
	settingsTestFile(t, "OPLOAD_ACCOUNT="+settingsMarker+"\n", 0620)
	exit, out, errOut := runConfigCLI("get", "OPLOAD_ACCOUNT")
	if exit != exitFailure || out != "" || !strings.Contains(errOut, "chmod 600") || strings.Contains(errOut, settingsMarker) {
		t.Errorf("exit %d, stdout %q, stderr %q; want 1 and a chmod 600 hint", exit, out, errOut)
	}
}

func TestConfigGet_NotInFile(t *testing.T) {
	path := settingsTestPath(t)
	t.Setenv("OPLOAD_ACCOUNT", "from-the-environment")
	for range 2 { // first without a file, then with one that lacks the key
		if exit, out, _ := runConfigCLI("get", "OPLOAD_ACCOUNT"); exit != exitFailure || out != "" {
			t.Errorf("exit %d, stdout %q; want 1 and nothing", exit, out)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		settingsWriteRaw(t, path, "OPLOAD_CLEAR_ON=lock\n", 0600)
	}
}

// The menu bar app reads this answer as "not set" and any other failure as an
// error: see EmbeddedCLI.getConfig in app/Sources/OploadKit/EmbeddedCLI.swift.
func TestConfigGet_UnsetMessage(t *testing.T) {
	settingsTestPath(t)
	exit, out, errOut := runConfigCLI("get", "OPLOAD_CLEAR_ON")
	if exit != exitFailure || out != "" || !strings.HasPrefix(errOut, "OPLOAD_CLEAR_ON is not set in ") {
		t.Errorf("exit %d, stdout %q, stderr %q; want 1, nothing and the not-set message", exit, out, errOut)
	}
}

func TestConfigUnset(t *testing.T) {
	path := settingsTestPath(t)
	if exit, _, errOut := runConfigCLI("unset", "OPLOAD_ACCOUNT"); exit != 0 {
		t.Errorf("no file: exit %d, stderr %q", exit, errOut)
	}
	settingsRequireAbsent(t, filepath.Dir(path))

	// a bad value elsewhere does not matter
	path = settingsTestFile(t, "# c\nOPLOAD_CACHE_TTL=bogus\nexport OPLOAD_ACCOUNT=work\nFUTURE=1\n", 0600)
	for range 2 { // the second time the key is missing
		if exit, out, errOut := runConfigCLI("unset", "OPLOAD_ACCOUNT"); exit != 0 || out != "" || !strings.Contains(errOut, "next starts") {
			t.Errorf("exit %d, stdout %q, stderr %q", exit, out, errOut)
		}
		settingsRequireContent(t, path, "# c\nOPLOAD_CACHE_TTL=bogus\nFUTURE=1\n")
	}
}

func TestConfigPath(t *testing.T) {
	path := settingsTestPath(t)
	if exit, out, _ := runConfigCLI("path"); exit != 0 || out != path+"\n" {
		t.Errorf("exit %d, stdout %q, want %q", exit, out, path)
	}
	settingsRequireAbsent(t, filepath.Dir(path))
}

func TestConfigUsage(t *testing.T) {
	path := settingsTestPath(t)
	cases := []struct {
		args []string
		exit int
	}{
		{nil, exitUsage},
		{[]string{"dance"}, exitUsage},
		{[]string{"get"}, exitUsage},
		{[]string{"get", "OPLOAD_ACCOUNT", "x"}, exitUsage},
		{[]string{"set", "OPLOAD_ACCOUNT"}, exitUsage},
		{[]string{"set", "OPLOAD_ACCOUNT", "x", "y"}, exitUsage},
		{[]string{"unset"}, exitUsage},
		{[]string{"path", "x"}, exitUsage},
		{[]string{"-h"}, exitHelp},
		{[]string{"set", "--help"}, exitHelp},
	}
	for _, tc := range cases {
		exit, out, errOut := runConfigCLI(tc.args...)
		if exit != tc.exit || out != "" || !strings.Contains(errOut, "usage: opload config") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit %d and the usage", tc.args, exit, out, errOut, tc.exit)
		}
	}
	settingsRequireAbsent(t, filepath.Dir(path))
}

func TestConfigSet_ConcurrentWritersKeepBothKeys(t *testing.T) {
	settingsTestPath(t)
	var wg sync.WaitGroup
	for i := range 20 {
		key, value := "OPLOAD_ACCOUNT", "work"
		if i%2 == 1 {
			key, value = "OPLOAD_CLEAR_ON", "lock"
		}
		wg.Go(func() {
			if exit, _, errOut := runConfigCLI("set", key, value); exit != 0 {
				t.Errorf("set %s: exit %d, stderr %q", key, exit, errOut)
			}
		})
	}
	wg.Wait()
	s, err := loadAgentSettings()
	if err != nil || s.values["OPLOAD_ACCOUNT"] != "work" || s.values["OPLOAD_CLEAR_ON"] != "lock" {
		t.Errorf("values = %v, %v; want both keys", s.values, err)
	}
}

func TestReadSettingsFile_NoRegularFile(t *testing.T) {
	for kind, create := range notRegularFiles {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(shortTempDir(t), "agent.env")
			if err := create(t, path); err != nil {
				t.Fatal(err)
			}
			withinASecond(t, path, func() {
				_, err := readSettingsFile(path)
				if want := path + " is not a regular file"; !errors.Is(err, errBadSettings) || !strings.HasSuffix(err.Error(), ": "+want) {
					t.Errorf("err = %v, want errBadSettings and %q", err, want)
				}
			})
		})
	}
}

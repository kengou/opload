package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// pathsEnvNames are the variables that move opload's files.
var pathsEnvNames = []string{
	"OPLOAD_RUNTIME_DIR", "OPLOAD_PROFILE", "OPLOAD_AUDIT_LOG",
	"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
}

// pathsGetenv is a getenv that knows only env.
func pathsGetenv(env map[string]string) func(string) string {
	return func(name string) string { return env[name] }
}

// pathsWant is the resolved paths for the four locations.
func pathsWant(runtimeDir, profile, settings, auditDir string) resolvedPaths {
	return resolvedPaths{
		RuntimeDir: runtimeDir, Socket: runtimeDir + "/agent.sock", AgentLog: runtimeDir + "/agent.log",
		Profile: profile, Settings: settings, AuditDir: auditDir,
	}
}

func TestResolvePaths(t *testing.T) {
	t.Setenv("HOME", "/Users/pathsuser")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const (
		cfg   = "/Users/pathsuser/.config/opload/"
		state = "/Users/pathsuser/.local/state/opload"
	)
	tmp := fmt.Sprintf("/tmp/opload-%d", os.Getuid())
	defaults := pathsWant(tmp, cfg+"profile.env", cfg+"agent.env", state)
	for _, tc := range []struct {
		name string
		env  map[string]string
		want resolvedPaths
	}{
		{"nothing set", nil, defaults},
		{"TMPDIR", map[string]string{"TMPDIR": "/t/x/"},
			pathsWant(fmt.Sprintf("/t/x/opload-%d", os.Getuid()), cfg+"profile.env", cfg+"agent.env", state)},
		{"OPLOAD_RUNTIME_DIR", map[string]string{"OPLOAD_RUNTIME_DIR": "/r", "XDG_RUNTIME_DIR": "/x"},
			pathsWant("/r", cfg+"profile.env", cfg+"agent.env", state)},
		{"XDG_RUNTIME_DIR", map[string]string{"XDG_RUNTIME_DIR": "/x"},
			pathsWant("/x/opload", cfg+"profile.env", cfg+"agent.env", state)},
		{"OPLOAD_PROFILE", map[string]string{"OPLOAD_PROFILE": "/p/my.env"},
			pathsWant(tmp, "/p/my.env", cfg+"agent.env", state)},
		{"XDG_CONFIG_HOME", map[string]string{"XDG_CONFIG_HOME": "/c"},
			pathsWant(tmp, "/c/opload/profile.env", "/c/opload/agent.env", state)},
		{"OPLOAD_AUDIT_LOG", map[string]string{"OPLOAD_AUDIT_LOG": "/a", "XDG_STATE_HOME": "/k"},
			pathsWant(tmp, cfg+"profile.env", cfg+"agent.env", "/a")},
		{"XDG_STATE_HOME", map[string]string{"XDG_STATE_HOME": "/k"},
			pathsWant(tmp, cfg+"profile.env", cfg+"agent.env", "/k/opload")},
		// the XDG specification: a relative path is invalid
		{"relative XDG values", map[string]string{"XDG_CONFIG_HOME": "c", "XDG_STATE_HOME": "k", "XDG_RUNTIME_DIR": "x"},
			defaults},
		// the client makes these absolute before the agent sees them
		{"relative files", map[string]string{"OPLOAD_PROFILE": "p.env", "OPLOAD_AUDIT_LOG": "logs"},
			pathsWant(tmp, filepath.Join(cwd, "p.env"), cfg+"agent.env", filepath.Join(cwd, "logs"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolvePaths(pathsGetenv(tc.env))
			if err != nil || got != tc.want {
				t.Errorf("got  %+v, %v\nwant %+v", got, err, tc.want)
			}
		})
	}
	for _, env := range []map[string]string{{"OPLOAD_RUNTIME_DIR": "rt"}, {"TMPDIR": "tmp"}} {
		if _, err := resolvePaths(pathsGetenv(env)); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("relative runtime dir: err = %v", err)
		}
	}
}

func TestPaths_CommandPrintsAndCreatesNothing(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	for _, name := range pathsEnvNames {
		t.Setenv(name, filepath.Join(gone, strings.ToLower(name)))
	}
	t.Setenv("HOME", filepath.Join(gone, "home"))
	stubPathsUserTempDir(t, func() (string, error) {
		t.Error("opload paths asked for the user temp directory")
		return "", errors.New("must not run")
	})

	var out, errOut strings.Builder
	if err := run([]string{"paths", "--json"}, &out, &errOut); err != nil {
		t.Fatalf("%v %s", err, errOut.String())
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Errorf("want one line, got %q", out.String())
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Errorf("fields = %v", got)
	}
	for _, key := range []string{"runtime_dir", "socket", "agent_log", "profile", "settings", "audit_dir"} {
		if !filepath.IsAbs(got[key]) {
			t.Errorf("%s = %q, want an absolute path", key, got[key])
		}
	}
	if got["runtime_dir"] != filepath.Join(gone, "opload_runtime_dir") {
		t.Errorf("runtime_dir = %q", got["runtime_dir"])
	}
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("something was created: %v", err)
	}
}

func TestPaths_Usage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		exit int
	}{
		{[]string{"paths"}, exitUsage},
		{[]string{"paths", "--json", "extra"}, exitUsage},
		{[]string{"paths", "--frobnicate"}, exitUsage},
		{[]string{"paths", "-h"}, exitHelp},
	} {
		var out, errOut strings.Builder
		err := run(tc.args, &out, &errOut)
		if sil, ok := errors.AsType[silentError](err); !ok || sil.exit != tc.exit {
			t.Errorf("%v: err = %v, want exit %d", tc.args, err, tc.exit)
		}
		if out.Len() != 0 || !strings.Contains(errOut.String(), "opload paths --json") {
			t.Errorf("%v: stdout %q, stderr %q", tc.args, out.String(), errOut.String())
		}
	}
	var out strings.Builder
	if err := run([]string{"help"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "\n  paths     ") {
		t.Error("help does not list the paths command")
	}
}

func TestWire_PathsGolden(t *testing.T) {
	var out strings.Builder
	if err := run([]string{"paths", "--json"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var got resolvedPaths
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatal(err)
	}
	goldenJSON(t, "paths", got)
}

func stubPathsUserTempDir(t *testing.T, fn func() (string, error)) {
	t.Helper()
	old := userTempDir
	userTempDir = fn
	t.Cleanup(func() { userTempDir = old })
}

// checkPathsSetup gives a shell with the default environment: none of the six
// variables, and TMPDIR naming the stubbed user temp directory.
func checkPathsSetup(t *testing.T) (tmp string) {
	t.Helper()
	tmp = t.TempDir()
	for _, name := range pathsEnvNames {
		setOrUnsetEnv(t, name, "")
	}
	t.Setenv("HOME", "/Users/pathsuser")
	t.Setenv("TMPDIR", tmp)
	stubPathsUserTempDir(t, func() (string, error) { return tmp + "/", nil })
	return tmp
}

func TestCheckPaths(t *testing.T) {
	locations := []string{"runtime directory", "profile", "settings file", "audit directory"}
	of := func(p resolvedPaths) []string { return []string{p.RuntimeDir, p.Profile, p.Settings, p.AuditDir} }
	const list = "check OPLOAD_RUNTIME_DIR, OPLOAD_PROFILE, OPLOAD_AUDIT_LOG, XDG_CONFIG_HOME, " +
		"XDG_STATE_HOME, XDG_RUNTIME_DIR, TMPDIR in your shell profile"
	for _, tc := range []struct {
		variable  string
		locations []string // the ones that differ
	}{
		{"OPLOAD_RUNTIME_DIR", []string{"runtime directory"}},
		{"XDG_RUNTIME_DIR", []string{"runtime directory"}},
		{"TMPDIR", []string{"runtime directory"}},
		{"OPLOAD_PROFILE", []string{"profile"}},
		{"XDG_CONFIG_HOME", []string{"profile", "settings file"}},
		{"OPLOAD_AUDIT_LOG", []string{"audit directory"}},
		{"XDG_STATE_HOME", []string{"audit directory"}},
	} {
		t.Run(tc.variable, func(t *testing.T) {
			tmp := checkPathsSetup(t)
			app, err := resolvePaths(defaultGetenv(tmp + "/"))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(tc.variable, "/elsewhere")
			shell, err := resolvePaths(os.Getenv)
			if err != nil {
				t.Fatal(err)
			}
			status, detail := checkPaths()
			if status != statusWarn || !strings.Contains(detail, "the menu bar app uses the default locations") ||
				!strings.Contains(detail, list) {
				t.Errorf("[%s] %s", status, detail)
			}
			for i, location := range locations {
				both := fmt.Sprintf("%s (shell: %s, app: %s)", location, of(shell)[i], of(app)[i])
				want := slices.Contains(tc.locations, location)
				if strings.Contains(detail, both) != want || strings.Contains(detail, location+" (") != want {
					t.Errorf("want %q: %v in %s", both, want, detail)
				}
			}
		})
	}

	t.Run("control characters", func(t *testing.T) {
		checkPathsSetup(t)
		t.Setenv("OPLOAD_PROFILE", "/p\x1b[2J")
		if _, detail := checkPaths(); strings.Contains(detail, "\x1b") {
			t.Errorf("detail = %q", detail)
		}
	})

	t.Run("equal", func(t *testing.T) {
		tmp := checkPathsSetup(t)
		for _, v := range []string{tmp, tmp + "/"} {
			t.Setenv("TMPDIR", v)
			if status, detail := checkPaths(); status != statusOK {
				t.Errorf("[%s] %s", status, detail)
			}
		}
		t.Setenv("OPLOAD_RUNTIME_DIR", filepath.Join(tmp, fmt.Sprintf("opload-%d", os.Getuid())))
		t.Setenv("XDG_CONFIG_HOME", "/Users/pathsuser/.config")
		t.Setenv("XDG_STATE_HOME", "/Users/pathsuser/.local/state/")
		if status, detail := checkPaths(); status != statusOK {
			t.Errorf("variables set to the defaults: [%s] %s", status, detail)
		}
	})

	t.Run("no user temp directory", func(t *testing.T) {
		checkPathsSetup(t)
		stubPathsUserTempDir(t, func() (string, error) { return "", errors.New("getconf failed") })
		status, detail := checkPaths()
		if status != statusWarn || !strings.Contains(detail, "runtime directory could not be compared") ||
			strings.Contains(detail, "default locations") {
			t.Errorf("[%s] %s", status, detail)
		}
		t.Setenv("OPLOAD_PROFILE", "/p.env")
		status, detail = checkPaths()
		if status != statusWarn || !strings.Contains(detail, "runtime directory could not be compared") ||
			!strings.Contains(detail, "profile (shell: /p.env, app: ") {
			t.Errorf("[%s] %s", status, detail)
		}
	})

	t.Run("unresolvable shell", func(t *testing.T) {
		checkPathsSetup(t)
		t.Setenv("OPLOAD_RUNTIME_DIR", "LEAK-MARKER")
		if status, detail := checkPaths(); status != statusWarn || strings.Contains(detail, leakMarker) {
			t.Errorf("[%s] %s", status, detail)
		}
	})
}

// A relative XDG directory is invalid, so this shell, the agent it starts,
// `paths --json` and `doctor` all behave as if it were not set.
func TestPaths_RelativeXDGIgnoredEverywhere(t *testing.T) {
	for _, variable := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		t.Run(variable, func(t *testing.T) {
			tmp := checkPathsSetup(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Chdir(t.TempDir())
			t.Setenv(variable, "LEAK-MARKER")

			want := pathsWant(filepath.Join(tmp, fmt.Sprintf("opload-%d", os.Getuid())),
				home+"/.config/opload/profile.env", home+"/.config/opload/agent.env", home+"/.local/state/opload")
			for _, got := range []struct {
				name string
				fn   func() (string, error)
				want string
			}{
				{"profilePath", profilePath, want.Profile},
				{"settingsPath", settingsPath, want.Settings},
				{"auditLogDir", auditLogDir, want.AuditDir},
				{"runtimeDir", runtimeDir, want.RuntimeDir},
			} {
				if path, err := got.fn(); err != nil || path != got.want {
					t.Errorf("%s() = %q, %v; want %q", got.name, path, err, got.want)
				}
			}

			var out strings.Builder
			if err := run([]string{"paths", "--json"}, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			var printed resolvedPaths
			if err := json.Unmarshal([]byte(out.String()), &printed); err != nil || printed != want {
				t.Errorf("paths --json = %+v, %v; want %+v", printed, err, want)
			}

			if n, _ := childEnvCount(newAgentCmd("/bin/self", io.Discard).Env, variable); n != 0 {
				t.Errorf("%s reaches the agent", variable)
			}

			if status, detail := checkPaths(); status != statusOK {
				t.Errorf("[%s] %s", status, detail)
			}
		})
	}
}

// Another spelling of the same directory is the same location.
func TestCheckPaths_Symlinks(t *testing.T) {
	// setup returns a home with ~/.config and ~/.local/state, the latter two empty,
	// and a way to make a symlink next to it.
	setup := func(t *testing.T) (tmp, home string, link func(target string) string) {
		t.Helper()
		tmp = checkPathsSetup(t)
		home = t.TempDir()
		t.Setenv("HOME", home)
		for _, dir := range []string{".config", ".local/state"} {
			if err := os.MkdirAll(filepath.Join(home, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		links := t.TempDir()
		return tmp, home, func(target string) string {
			t.Helper()
			path := filepath.Join(links, "link")
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			return path
		}
	}
	for _, tc := range []struct {
		name, variable string
		value          func(tmp, home string, link func(string) string) string
		want           string
	}{
		// the runtime directory itself does not exist
		{"TMPDIR", "TMPDIR", func(tmp, _ string, link func(string) string) string { return link(tmp) + "/" }, statusOK},
		{"XDG_CONFIG_HOME", "XDG_CONFIG_HOME",
			func(_, home string, link func(string) string) string { return link(home + "/.config") }, statusOK},
		{"missing leaf", "XDG_STATE_HOME",
			func(_, home string, link func(string) string) string { return link(home + "/.local/state") }, statusOK},
		{"missing leaves", "OPLOAD_PROFILE",
			func(_, home string, link func(string) string) string {
				return link(home) + "/.config/opload/profile.env"
			}, statusOK},
		{"link to another TMPDIR", "TMPDIR",
			func(_, home string, link func(string) string) string { return link(home) }, statusWarn},
		{"link to another directory", "XDG_CONFIG_HOME",
			func(_, home string, link func(string) string) string { return link(home + "/.local/state") }, statusWarn},
		{"dangling link", "XDG_STATE_HOME",
			func(_, home string, link func(string) string) string { return link(home + "/gone") }, statusWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp, home, link := setup(t)
			t.Setenv(tc.variable, tc.value(tmp, home, link))
			if status, detail := checkPaths(); status != tc.want {
				t.Errorf("[%s] %s, want %s", status, detail, tc.want)
			}
		})
	}
}

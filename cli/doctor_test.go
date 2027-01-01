package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCheckProfile(t *testing.T) {
	status, detail := checkProfile(filepath.Join(t.TempDir(), "missing.env"), error.Error)
	if status != statusWarn || !strings.Contains(detail, "opload init") {
		t.Errorf("missing profile: [%s] %s", status, detail)
	}

	path := filepath.Join(t.TempDir(), "profile.env")
	if err := os.WriteFile(path, []byte("A=op://W/a/f\nB=op://W/b/f\n"), 0600); err != nil {
		t.Fatal(err)
	}
	status, detail = checkProfile(path, error.Error)
	if status != statusOK || !strings.Contains(detail, "2 entries") {
		t.Errorf("valid profile: [%s] %s", status, detail)
	}

	if err := os.WriteFile(path, []byte("BROKEN LINE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	status, _ = checkProfile(path, error.Error)
	if status != statusFail {
		t.Errorf("malformed profile: [%s]", status)
	}
}

func TestCheckAgent_NotRunning(t *testing.T) {
	stubAgentDown(t)
	status, detail := checkAgent()
	if status != statusOK || !strings.Contains(detail, "on demand") {
		t.Errorf("[%s] %s", status, detail)
	}
}

func TestCheckRuntimeDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	t.Setenv("OPLOAD_RUNTIME_DIR", dir)
	status, detail := checkRuntimeDir()
	if status != statusOK {
		t.Errorf("[%s] %s", status, detail)
	}
}

// A loose existing directory is a FAIL (via runtimeDir's error), and the
// diagnostic must not change it.
func TestCheckRuntimeDir_LooseDirFailsUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPLOAD_RUNTIME_DIR", dir)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	status, detail := checkRuntimeDir()
	if status != statusFail || !strings.Contains(detail, dir) || !strings.Contains(detail, "chmod 700") {
		t.Errorf("[%s] %s, want FAIL naming the directory and the fix", status, detail)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0755 {
		t.Errorf("checkRuntimeDir changed the directory to %04o", info.Mode().Perm())
	}
}

// What is no regular file at the day log's path is named, not waited for.
func TestCheckAuditDir_DayLogNoRegularFile(t *testing.T) {
	for kind, create := range notRegularFiles {
		t.Run(kind, func(t *testing.T) {
			dir := shortTempDir(t)
			t.Setenv("OPLOAD_AUDIT_LOG", dir)
			stubNow(t, goldenTime)
			path := filepath.Join(dir, "access-2026-01-02.log")
			if err := create(t, path); err != nil {
				t.Fatal(err)
			}
			withinASecond(t, path, func() {
				status, detail := checkAuditDir()
				if want := path + " is not a regular file"; status != statusFail || detail != want {
					t.Errorf("[%s] %s, want [%s] %s", status, detail, statusFail, want)
				}
			})
		})
	}
}

func TestCheckAuditDir_CountsToday(t *testing.T) {
	dir := setupTestAuditDir(t)
	stubNow(t, goldenTime)
	if status, detail := checkAuditDir(); status != statusOK || detail != dir+" (writable)" {
		t.Errorf("no day log: [%s] %s", status, detail)
	}
	if err := os.WriteFile(filepath.Join(dir, "access-2026-01-02.log"), []byte("{}\n{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if status, detail := checkAuditDir(); status != statusOK || detail != dir+" (writable, 2 entries today)" {
		t.Errorf("two entries: [%s] %s", status, detail)
	}
}

// Without an agent the terminal command still runs every local check, and says
// why those of 1Password are missing.
func TestRunDoctor_AgentUnreachable(t *testing.T) {
	newTestServer(t, "A=op://W/a/f")
	stubDialErr(t, syscall.EACCES)
	spawns := stubSpawn(t)

	var out, errOut strings.Builder
	if err := runDoctor(nil, &out, &errOut); err == nil {
		t.Fatalf("doctor should fail; output:\n%s", out.String())
	}
	s := out.String()
	for _, want := range []string{"1Password app", "account", "1Password session", "entitlement", "settings", "profile",
		"runtime dir", "agent", "audit log", "code signing", "the agent could not check", "check(s) failed"} {
		if !strings.Contains(s, want) {
			t.Errorf("doctor output misses %q:\n%s", want, s)
		}
	}
	if *spawns != 0 {
		t.Errorf("%d spawns", *spawns)
	}
}

func TestCheckAppLibrary(t *testing.T) {
	old := libraryPaths
	t.Cleanup(func() { libraryPaths = old })
	lib := filepath.Join(t.TempDir(), "lib.dylib")
	libraryPaths = func() []string { return []string{lib} }
	if status, detail := checkAppLibrary(); status != statusFail || detail != errAppMissing.Error() {
		t.Errorf("missing: [%s] %s", status, detail)
	}
	if err := os.WriteFile(lib, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if status, detail := checkAppLibrary(); status != statusOK || !strings.Contains(detail, lib) {
		t.Errorf("there: [%s] %s", status, detail)
	}
}

func TestCheckAccount(t *testing.T) {
	for _, tc := range []struct{ account, status string }{
		{"", statusFail},
		{leakMarker, statusOK},
	} {
		setOrUnsetEnv(t, keyAccount, tc.account)
		setOrUnsetEnv(t, envAccount, "")
		if status, detail := checkAccount(); status != tc.status || strings.Contains(detail, leakMarker) {
			t.Errorf("%+v: [%s] %s", tc, status, detail)
		}
	}
}

func TestEntitlementStatus(t *testing.T) {
	const hardened = "Identifier=x\nCodeDirectory v=20500 size=1 flags=0x10000(runtime) hashes=1+1\n"
	const plain = "Identifier=x\nCodeDirectory v=20400 size=1 flags=0x2(adhoc) hashes=1+1\n"
	const granted = "<dict><key>" + libraryEntitlement + "</key><true/></dict>"
	for _, tc := range []struct{ info, entitlements, status string }{
		{hardened, granted, statusOK},
		{hardened, "", statusFail},
		{plain, "", statusWarn},
		{plain, granted, statusOK},
	} {
		if status, detail := entitlementStatus(tc.info, tc.entitlements); status != tc.status {
			t.Errorf("%q: [%s] %s, want %s", tc.info, status, detail, tc.status)
		}
	}
}

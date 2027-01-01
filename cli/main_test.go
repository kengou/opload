package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// stubAgent routes agentCall through an in-process server over net.Pipe, so
// CLI tests exercise the full client→protocol→handler path with no socket
// and no spawned process.
func stubAgent(t *testing.T, srv *agentServer) {
	t.Helper()
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		c1, c2 := net.Pipe()
		go srv.handleConn(c2)
		return c1, nil
	}
	t.Cleanup(func() { dialAgent = old })
}

// stubAgentDown makes every dial fail as if no agent were running (the
// socket file is absent) and none could be spawned.
func stubAgentDown(t *testing.T) {
	t.Helper()
	stubDialErr(t, syscall.ENOENT)
}

// stubDialErr makes every dial fail with errno, wrapped the way net.Dial
// wraps it.
func stubDialErr(t *testing.T, errno syscall.Errno) {
	t.Helper()
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", errno)}
	}
	t.Cleanup(func() { dialAgent = old })
}

func writeTestProfile(t *testing.T, lines ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRun_HelpAndUnknown(t *testing.T) {
	var out, errOut strings.Builder
	err := run([]string{"help"}, &out, &errOut)
	if err != nil {
		t.Errorf("help: %v", err)
	}
	if !strings.Contains(out.String(), "opload — pull 1Password secrets") {
		t.Errorf("help text missing")
	}
	if !strings.Contains(out.String(), "\n  OPLOAD_CLEAR_ON  ") {
		t.Errorf("help does not list OPLOAD_CLEAR_ON")
	}
	if !strings.Contains(out.String(), "\n  config    ") {
		t.Errorf("help does not list the config command")
	}

	// Bare `opload` prints help but exits 2 (nothing was done). The help goes
	// to stderr: shells eval this tool's stdout (`eval "$(opload env)"`), so a
	// bare or mistyped `eval "$(opload)"` must eval nothing.
	out.Reset()
	errOut.Reset()
	err = run([]string{}, &out, &errOut)
	var sil silentError
	if !errors.As(err, &sil) || sil.exit != exitUsage {
		t.Errorf("bare run: err = %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("bare run wrote to stdout (shells eval opload's stdout):\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "opload — pull 1Password secrets") {
		t.Errorf("bare run: usage missing from stderr: %q", errOut.String())
	}

	out.Reset()
	errOut.Reset()
	err = run([]string{"frobnicate"}, &out, &errOut)
	if exitCodeOf(err) != exitUsage || !strings.Contains(errOut.String(), "unknown command") {
		t.Errorf("unknown command: err = %v, stderr = %q", err, errOut.String())
	}
}

func TestRun_V1StyleArgumentsAreUnknownCommands(t *testing.T) {
	stubAgentDown(t) // must never reach the agent
	for _, arg := range []string{"--lazy", "-lazy", "--vault=W", "--cache-clear", "_resolve", "-x"} {
		var out, errOut strings.Builder
		err := run([]string{arg, "--vault", "W", "--item-id", "x"}, &out, &errOut)
		if exitCodeOf(err) != exitUsage {
			t.Errorf("%s: err = %v, want exit %d", arg, err, exitUsage)
		}
		want := fmt.Sprintf("unknown command %q (run `opload help`)\n", arg)
		if errOut.String() != want {
			t.Errorf("%s: stderr = %q, want %q", arg, errOut.String(), want)
		}
		if out.Len() != 0 {
			t.Errorf("%s: wrote to stdout: %q", arg, out.String())
		}
		for _, bad := range []string{"v1", "migration", "v2"} {
			if strings.Contains(errOut.String(), bad) {
				t.Errorf("%s: stderr mentions %q: %q", arg, bad, errOut.String())
			}
		}
	}
}

// warm, reload and shell take no arguments: -h/--help must print help and do
// nothing (reload would reread every secret, shell would exec with every secret),
// and a stray argument is a usage error.
func TestRun_NoArgCommandsParseFlags(t *testing.T) {
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		t.Error("agent dialled")
		return nil, errors.New("agent must not be dialled")
	}
	t.Cleanup(func() { dialAgent = old })
	for _, cmd := range []string{"warm", "reload", "shell"} {
		for _, tc := range []struct {
			arg  string
			exit int
		}{{"-h", exitHelp}, {"--help", exitHelp}, {"extra", exitUsage}, {"--bogus", exitUsage}} {
			var out, errOut strings.Builder
			err := run([]string{cmd, tc.arg}, &out, &errOut)
			var sil silentError
			if !errors.As(err, &sil) || sil.exit != tc.exit {
				t.Errorf("%s %s: err = %v, want exit %d", cmd, tc.arg, err, tc.exit)
			}
			if !strings.Contains(errOut.String(), "opload "+cmd) {
				t.Errorf("%s %s: no help on stderr: %q", cmd, tc.arg, errOut.String())
			}
		}
	}
}

func TestRunGet(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "TOKEN=op://W/t/f")
	stubOp(t, func(args ...string) ([]byte, error) {
		return []byte("s3cret\n"), nil
	})
	srv := newAgentServer(context.Background(), os.Stderr)
	stubAgent(t, srv)

	var out, errOut strings.Builder
	if err := run([]string{"get", "TOKEN"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if out.String() != "s3cret" {
		t.Errorf("stdout = %q (must be raw value, no newline)", out.String())
	}

	// Unknown name → agent error surfaces.
	out.Reset()
	if err := run([]string{"get", "NOPE"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "not on the agent's list") {
		t.Errorf("unknown name: %v", err)
	}

	// Invalid name is rejected client-side: usage error, message on stderr.
	errOut.Reset()
	if err := run([]string{"get", "bad-name!"}, &out, &errOut); exitCodeOf(err) != exitUsage || !strings.Contains(errOut.String(), "invalid env var name") {
		t.Errorf("invalid name: err = %v, stderr = %q", err, errOut.String())
	}

	// Missing arg.
	errOut.Reset()
	if err := run([]string{"get"}, &out, &errOut); exitCodeOf(err) != exitUsage || !strings.Contains(errOut.String(), "usage: opload get NAME") {
		t.Errorf("missing arg: err = %v, stderr = %q", err, errOut.String())
	}
}

func TestRunEnv_Stubs(t *testing.T) {
	writeTestProfile(t, "TOKEN=op://W/t/f", "OTHER=op://W/o/f")

	var out, errOut strings.Builder
	if err := run([]string{"env"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "token() { : OPLOAD-LAZY") || !strings.Contains(s, "opload-warm()") {
		t.Errorf("stub output:\n%s", s)
	}
	if strings.Contains(s, "op://") {
		t.Errorf("env output leaks refs:\n%s", s)
	}
}

func TestRunEnv_Export(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "TOKEN=op://W/t/f")
	stubOp(t, func(args ...string) ([]byte, error) {
		return []byte("v\n"), nil
	})
	srv := newAgentServer(context.Background(), os.Stderr)
	stubAgent(t, srv)

	var out, errOut strings.Builder
	if err := run([]string{"env", "--export"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if out.String() != "export TOKEN='v'\n" {
		t.Errorf("export output = %q", out.String())
	}
}

func TestRunEnv_NoProfile(t *testing.T) {
	t.Setenv("OPLOAD_PROFILE", filepath.Join(t.TempDir(), "missing.env"))
	var out, errOut strings.Builder
	err := run([]string{"env"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "opload init") {
		t.Errorf("err = %v, want init hint", err)
	}
}

func TestRunWarmAndReload(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "A=op://W/a/f", "B=op://W/b/f")
	fetches := 0
	stubOp(t, func(args ...string) ([]byte, error) {
		fetches++
		return []byte("v\n"), nil
	})
	srv := newAgentServer(context.Background(), os.Stderr)
	stubAgent(t, srv)

	var out, errOut strings.Builder
	if err := run([]string{"warm"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if fetches != 2 {
		t.Errorf("warm fetched %d, want 2", fetches)
	}
	if !strings.Contains(errOut.String(), "2 fetched") {
		t.Errorf("stderr = %q", errOut.String())
	}

	// reload = refresh → both entries fetched again though still fresh.
	errOut.Reset()
	if err := run([]string{"reload"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if fetches != 4 {
		t.Errorf("after reload fetches = %d, want 4", fetches)
	}
	if !strings.Contains(errOut.String(), "agent reload: 2 refreshed, 0 failed") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// Signed out: reload fails, says so, and the agent keeps serving its cache.
func TestRunReload_SignedOutKeepsCache(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "A=op://W/a/f")
	signedOut := false
	fetches := 0
	stubOp(t, func(args ...string) ([]byte, error) {
		fetches++
		if signedOut {
			return nil, errNotSignedIn
		}
		return []byte("old\n"), nil
	})
	stubAgent(t, newAgentServer(context.Background(), os.Stderr))

	var out, errOut strings.Builder
	if err := run([]string{"warm"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	signedOut = true
	err := run([]string{"reload"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "cached values kept") {
		t.Fatalf("reload err = %v, want 'cached values kept'", err)
	}
	if _, ok := errors.AsType[silentError](err); ok {
		t.Error("not-OK reload should return the agent's error, not a silentError")
	}
	out.Reset()
	if err := run([]string{"get", "A"}, &out, &errOut); err != nil || out.String() != "old" {
		t.Errorf("get after failed reload = %q, %v", out.String(), err)
	}
	if fetches != 2 {
		t.Errorf("op calls = %d, want 2 (warm + one failed refresh)", fetches)
	}
}

// Some entries fail: reload keeps their old values, says where the errors are,
// and exits 1 through a silentError.
func TestRunReload_PartialFailureExitsOne(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	// t.TempDir() itself is not 0700 and runtimeDir no longer repairs that;
	// a subdirectory it creates is.
	t.Setenv("OPLOAD_RUNTIME_DIR", filepath.Join(t.TempDir(), "rt"))
	writeTestProfile(t, "GOOD=op://W/good/f", "BAD=op://W/bad/f")
	phase2 := false
	stubOp(t, func(args ...string) ([]byte, error) {
		if phase2 {
			if args[1] == "op://W/bad/f" {
				return nil, errors.New("item not found")
			}
			return []byte("new\n"), nil
		}
		return []byte("old\n"), nil
	})
	stubAgent(t, newAgentServer(context.Background(), os.Stderr))

	var out, errOut strings.Builder
	if err := run([]string{"warm"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	phase2 = true
	errOut.Reset()
	err := run([]string{"reload"}, &out, &errOut)
	var sil silentError
	if !errors.As(err, &sil) || sil.exit != exitFailure {
		t.Fatalf("reload err = %v, want silentError exit 1", err)
	}
	msg := errOut.String()
	for _, want := range []string{"agent reload: 1 refreshed, 1 failed", "could not be refreshed; any previously cached value is kept", agentLogName, "shells that already exported"} {
		if !strings.Contains(msg, want) {
			t.Errorf("stderr missing %q:\n%s", want, msg)
		}
	}
	out.Reset()
	if err := run([]string{"get", "BAD"}, &out, &errOut); err != nil || out.String() != "old" {
		t.Errorf("get BAD = %q, %v; want old value", out.String(), err)
	}
}

// One unresolvable entry must not fail warm: the agent replied OK with the
// others warmed, so warm reports the failure and exits 0.
func TestRunWarm_PartialFailure(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "GOOD=op://W/good/f", "BAD=op://W/bad/f")
	stubOp(t, func(args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "/bad/") {
			return nil, errors.New("item not found")
		}
		return []byte("v\n"), nil
	})
	stubAgent(t, newAgentServer(context.Background(), io.Discard))

	var out, errOut strings.Builder
	if err := run([]string{"warm"}, &out, &errOut); err != nil {
		t.Fatalf("warm with one bad entry: %v\n%s", err, errOut.String())
	}
	if s := errOut.String(); !strings.Contains(s, "1 fetched, 1 failed") || !strings.Contains(s, "could not be fetched") {
		t.Errorf("stderr = %q", s)
	}
}

// env --export (and shell, via fetchAllExports) skips entries the agent
// could not resolve, warning per entry, and fails only when none resolved.
func TestRunEnvExport_SkipsFailedEntries(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "GOOD_ONE=op://W/g1/f", "BAD_REF=op://W/bad/f", "GOOD_TWO=op://W/g2/f")
	allFail := false
	stubOp(t, func(args ...string) ([]byte, error) {
		if allFail || strings.Contains(strings.Join(args, " "), "/bad/") {
			return nil, errors.New("item not found")
		}
		return []byte("v\n"), nil
	})
	stubAgent(t, newAgentServer(context.Background(), io.Discard))

	var out, errOut strings.Builder
	if err := run([]string{"env", "--export"}, &out, &errOut); err != nil {
		t.Fatalf("export: %v\n%s", err, errOut.String())
	}
	if want := "export GOOD_ONE='v'\nexport GOOD_TWO='v'\n"; out.String() != want {
		t.Errorf("stdout = %q, want %q", out.String(), want)
	}
	if s := errOut.String(); !strings.Contains(s, "BAD_REF not exported: ") || !strings.Contains(s, "item not found") {
		t.Errorf("stderr = %q", s)
	}

	// Nothing resolves → error, nothing printed. A fresh agent has no cache.
	allFail = true
	stubAgent(t, newAgentServer(context.Background(), io.Discard))
	out.Reset()
	if err := run([]string{"env", "--export"}, &out, &errOut); err == nil {
		t.Error("export with every entry failing: want error")
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty", out.String())
	}
}

// opload shell must hand the subshell exactly one value per resolved profile
// name (the new one, not an inherited one), and must not let an inherited
// value of an unresolved entry pass as if it were loaded.
func TestRunShell_ReplacesInheritedValues(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	t.Setenv("REVIEW_OK", "old")
	t.Setenv("REVIEW_MISSING", "old")
	t.Setenv("SHELL", "/bin/sh")
	writeTestProfile(t, "REVIEW_OK=op://W/a/f", "REVIEW_MISSING=op://W/b/f")
	stubOp(t, func(args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "/b/") {
			return nil, errors.New("item not found")
		}
		return []byte("new\n"), nil
	})
	stubAgent(t, newAgentServer(context.Background(), io.Discard))
	old := execFunc
	t.Cleanup(func() { execFunc = old })
	var ok, missing []string
	execFunc = func(_ string, _ []string, env []string) error {
		for _, v := range env {
			if strings.HasPrefix(v, "REVIEW_OK=") {
				ok = append(ok, v)
			}
			if strings.HasPrefix(v, "REVIEW_MISSING=") {
				missing = append(missing, v)
			}
		}
		return nil
	}
	if err := runShell(io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(ok) != 1 || ok[0] != "REVIEW_OK=new" {
		t.Errorf("want one resolved value, got %q", ok)
	}
	if len(missing) > 0 {
		t.Errorf("inherited value survived failed resolution: %q", missing)
	}
}

func TestRunAgentStatus_NotRunning(t *testing.T) {
	stubAgentDown(t)
	var out, errOut strings.Builder
	if err := run([]string{"agent", "status"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not running") {
		t.Errorf("status = %q", out.String())
	}
}

func TestRunAgentStop_NotRunning(t *testing.T) {
	stubAgentDown(t)
	var out, errOut strings.Builder
	if err := run([]string{"agent", "stop"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "not running") {
		t.Errorf("stop = %q", errOut.String())
	}
}

func TestRunAgentStatus_Running(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "A=op://W/a/f")
	srv := newAgentServer(context.Background(), os.Stderr)
	stubAgent(t, srv)

	var out, errOut strings.Builder
	if err := run([]string{"agent", "status"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "agent: running") || !strings.Contains(s, "A") || !strings.Contains(s, "not cached") {
		t.Errorf("status output:\n%s", s)
	}
}

func TestRunAgentStatus_ClearOn(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	writeTestProfile(t, "A=op://W/a/f")
	srv := newAgentServer(context.Background(), os.Stderr)
	stubAgent(t, srv)
	for policy, want := range map[clearPolicy]string{
		{}:                        "",
		{lock: true}:              "clear on: lock\n",
		{lock: true, sleep: true}: "clear on: lock,sleep\n",
	} {
		srv.clearOn = policy
		var out, errOut strings.Builder
		if err := run([]string{"agent", "status"}, &out, &errOut); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "clear on") != (want != "") {
			t.Errorf("policy %s: status output:\n%s", policy, out.String())
		}
	}
}

// The line is a warning: only a policy with lock and a dead watch need one.
func TestRunAgentStatus_LockWatch(t *testing.T) {
	for _, tc := range []struct {
		clearOn, lockWatch string
		want               bool
	}{
		{"lock", "inactive", true},
		{"lock,sleep", "inactive", true},
		{"lock", "active", false},
		{"sleep", "inactive", false},
		{"off", "inactive", false},
		{"", "", false}, // an older agent
	} {
		fakeAgent(t, &agentStatus{TTLSeconds: 60, ClearOn: tc.clearOn, LockWatch: tc.lockWatch})
		var out, errOut strings.Builder
		if err := run([]string{"agent", "status"}, &out, &errOut); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "lock watch: inactive"); got != tc.want {
			t.Errorf("%q, %q: status output:\n%s", tc.clearOn, tc.lockWatch, out.String())
		}
	}
}

func TestRunAgent_BadSubcommand(t *testing.T) {
	var out, errOut strings.Builder
	err := run([]string{"agent", "dance"}, &out, &errOut)
	var sil silentError
	if !errors.As(err, &sil) || sil.exit != exitUsage {
		t.Errorf("err = %v", err)
	}
}

// Only a missing socket or a refused connection means "not running". Any
// other dial failure may hide a live agent, so stop/status must surface it
// instead of reporting "not running" and exiting 0.
func TestAgentCall_OnlyAbsentOrRefusedIsNotRunning(t *testing.T) {
	for _, tc := range []struct {
		errno      syscall.Errno
		notRunning bool
	}{
		{syscall.ENOENT, true},
		{syscall.ECONNREFUSED, true},
		{syscall.EACCES, false},
		{syscall.ENAMETOOLONG, false},
	} {
		t.Run(tc.errno.Error(), func(t *testing.T) {
			stubDialErr(t, tc.errno)
			_, err := agentCall(agentRequest{Op: agentOpStop}, false)
			if got := errors.Is(err, errAgentNotRunning); got != tc.notRunning {
				t.Fatalf("err = %v, not-running = %v, want %v", err, got, tc.notRunning)
			}
			if !tc.notRunning && !errors.Is(err, tc.errno) {
				t.Errorf("err = %v, want the underlying %v", err, tc.errno)
			}
		})
	}

	stubDialErr(t, syscall.EACCES)
	var out, errOut strings.Builder
	if err := run([]string{"agent", "stop"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("agent stop err = %v (stderr %q), want permission denied", err, errOut.String())
	}
}

// `env --export` is what opload-warm runs: with one good and two failing
// entries it makes exactly three op reads (one per entry, no retries) and still
// succeeds, printing only the good one.
func TestRunEnvExport_PartialFailureReadsEachEntryOnce(t *testing.T) {
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	t.Setenv("OPLOAD_RUNTIME_DIR", t.TempDir())
	writeTestProfile(t, "GOOD=op://W/good/f", "BAD1=op://W/bad1/f", "BAD2=op://W/bad2/f")
	reads := 0
	stubOp(t, func(args ...string) ([]byte, error) {
		reads++
		if strings.Contains(args[1], "/bad") {
			return nil, errors.New("item not found")
		}
		return []byte("v\n"), nil
	})
	stubAgent(t, newAgentServer(context.Background(), io.Discard))

	var out, errOut strings.Builder
	if err := run([]string{"env", "--export"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if reads != 3 {
		t.Errorf("op reads = %d, want 3", reads)
	}
	if out.String() != "export GOOD='v'\n" {
		t.Errorf("stdout = %q", out.String())
	}
	for _, n := range []string{"BAD1", "BAD2"} {
		if !strings.Contains(errOut.String(), "opload: "+n+" not exported") {
			t.Errorf("stderr does not report %s: %q", n, errOut.String())
		}
	}
}

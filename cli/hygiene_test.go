package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// exitCodeOf is the process exit code main() would use for err.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if sil, ok := errors.AsType[silentError](err); ok {
		return sil.exit
	}
	return 1
}

// `opload agent run|status|stop|start` parse their arguments first: -h/--help prints
// the usage and does nothing, anything else unknown is a usage error, and
// neither case contacts, starts or creates anything.
func TestRunAgentCmd_ParsesArgumentsBeforeActing(t *testing.T) {
	cases := []struct {
		args []string
		exit int
	}{
		{[]string{"agent", "stop", "--help"}, exitHelp},
		{[]string{"agent", "stop", "-h"}, exitHelp},
		{[]string{"agent", "status", "--help"}, exitHelp},
		{[]string{"agent", "run", "--help"}, exitHelp},
		{[]string{"agent", "--help"}, exitHelp},
		{[]string{"agent", "-h"}, exitHelp},
		{[]string{"agent", "stop", "extra"}, exitUsage},
		{[]string{"agent", "status", "--bogus"}, exitUsage},
		{[]string{"agent", "run", "extra"}, exitUsage},
		{[]string{"agent", "start", "--help"}, exitHelp},
		{[]string{"agent", "start"}, exitUsage},
		{[]string{"agent", "start", "extra"}, exitUsage},
		{[]string{"agent", "start", "--bogus"}, exitUsage},
		{[]string{"agent", "start", "--detached=false"}, exitUsage},
		{[]string{"agent", "start", "--detached", "extra"}, exitUsage},
		{[]string{"agent"}, exitUsage},
		{[]string{"agent", "dance"}, exitUsage},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			// 0700, so a daemon started by mistake would bind here and the
			// "runtime dir stays empty" check below can catch it.
			runDir := filepath.Join(t.TempDir(), "rt")
			if err := os.Mkdir(runDir, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
			t.Setenv("OPLOAD_CACHE_TTL", "")
			t.Setenv("OPLOAD_PROFILE", filepath.Join(t.TempDir(), "profile.env"))
			dials := 0
			old := dialAgent
			dialAgent = func() (net.Conn, error) { dials++; return nil, errors.New("test: dial refused") }
			t.Cleanup(func() { dialAgent = old })
			spawns := stubSpawn(t)

			// run in a goroutine so a regression that starts the daemon fails
			// the test instead of hanging it
			var out, errOut bytes.Buffer
			done := make(chan error, 1)
			go func() { done <- run(tc.args, &out, &errOut) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("run did not return: it probably started the agent")
			}

			if got := exitCodeOf(err); got != tc.exit {
				t.Errorf("exit = %d (err %v), want %d", got, err, tc.exit)
			}
			if !strings.Contains(errOut.String(), "usage: opload agent run|status|stop\n"+
				"       opload agent start --detached ") {
				t.Errorf("usage missing from stderr: %q", errOut.String())
			}
			if out.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", out.String())
			}
			if dials != 0 || *spawns != 0 {
				t.Errorf("contacted the agent: %d dials, %d spawns", dials, *spawns)
			}
			entries, readErr := os.ReadDir(runDir)
			if readErr != nil || len(entries) != 0 {
				t.Errorf("runtime dir not empty: %v (read error %v)", entries, readErr)
			}
		})
	}
}

// docs/reference.md documents exit 2 for a usage error or unknown command;
// runtime failures stay at 1. Messages are printed on stderr.
func TestRun_UsageErrorsExitTwo(t *testing.T) {
	t.Setenv("OPLOAD_CACHE_TTL", "")
	t.Setenv("OPLOAD_RUNTIME_DIR", t.TempDir())
	writeTestProfile(t, "TOKEN=op://W/t/f")
	stubAgentDown(t)
	spawns := stubSpawn(t)

	cases := []struct {
		args []string
		exit int
		want string
	}{
		{[]string{"frobnicate"}, exitUsage, `unknown command "frobnicate"`},
		{[]string{"--lazy"}, exitUsage, `unknown command "--lazy"`},
		{[]string{"--bogus"}, exitUsage, `unknown command "--bogus"`},
		{[]string{"get"}, exitUsage, "usage: opload get NAME"},
		{[]string{"get", "A", "B"}, exitUsage, "usage: opload get NAME"},
		{[]string{"get", "bad-name!"}, exitUsage, `invalid env var name "bad-name!"`},
		// a runtime failure (agent down, spawn refused) is not a usage error
		{[]string{"get", "TOKEN"}, exitFailure, ""},
	}
	for _, tc := range cases {
		var out, errOut strings.Builder
		err := run(tc.args, &out, &errOut)
		if got := exitCodeOf(err); got != tc.exit {
			t.Errorf("%v: exit = %d (err %v), want %d", tc.args, got, err, tc.exit)
		}
		if tc.want != "" && !strings.Contains(errOut.String(), tc.want) {
			t.Errorf("%v: stderr = %q, want it to contain %q", tc.args, errOut.String(), tc.want)
		}
		if out.Len() != 0 {
			t.Errorf("%v: wrote to stdout: %q", tc.args, out.String())
		}
	}
	if *spawns != 1 {
		t.Errorf("spawn attempts = %d, want 1 (only the runtime-failure case)", *spawns)
	}
}

// The refusal must show a command that works: --force is only parsed before NAME.
func TestTTYRefusal_ShowsWorkingForceForm(t *testing.T) {
	msg := ttyRefusal("TOKEN").Error()
	for _, want := range []string{"opload get --force TOKEN", `"$(opload get TOKEN)"`, "scrollback"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "get TOKEN --force") {
		t.Errorf("refusal shows the form that does not work:\n%s", msg)
	}
}

// The agent outlives the shell, so it must not pin the spawning shell's cwd.
func TestNewAgentCmd_RunsFromRoot(t *testing.T) {
	cmd := newAgentCmd("/path/to/opload", io.Discard)
	if cmd.Dir != "/" {
		t.Errorf("Dir = %q, want /", cmd.Dir)
	}
	if got := strings.Join(cmd.Args, " "); got != "/path/to/opload agent run" {
		t.Errorf("Args = %q", got)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Error("agent is not started in its own session")
	}
	if cmd.Process != nil {
		t.Error("newAgentCmd started a process")
	}
}

// The agent holds secrets in memory: it must not be able to write a core dump.
func TestRunAgentDaemon_DisablesCoreDumps(t *testing.T) {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &lim); err != nil {
		t.Fatal(err)
	}
	if lim.Max == 0 {
		t.Skip("hard core limit is already 0; the test could not tell")
	}
	// start from a non-zero soft limit so the daemon is what lowers it
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: lim.Max, Max: lim.Max}); err != nil {
		t.Fatal(err)
	}
	_, daemonErr := startTestDaemon(t)
	t.Cleanup(func() {
		if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
		if err := <-daemonErr; err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	})

	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &lim); err != nil {
		t.Fatal(err)
	}
	if lim.Cur != 0 || lim.Max != 0 {
		t.Errorf("core limit after daemon start = cur %d max %d, want 0/0", lim.Cur, lim.Max)
	}
}

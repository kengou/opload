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
)

// setOrUnsetEnv sets name to v, or unsets it when v is "" (restored after the test).
func setOrUnsetEnv(t *testing.T, name, v string) {
	t.Helper()
	t.Setenv(name, v)
	if v == "" {
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// leakMarker stands in for a secret value in leak checks.
const leakMarker = "LEAK-MARKER"

func TestHandleStatus_AgentEnvironmentFacts(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	t.Setenv(envServiceToken, leakMarker) // of no interest
	t.Setenv(envAccount, "from-op")

	resp := srv.handleStatus(agentRequest{Op: agentOpStatus})
	st := resp.Status
	if st == nil || st.OpAccount != "from-op" || st.PromptOpen {
		t.Fatalf("status facts = %+v", st)
	}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if js := string(data); !strings.Contains(js, `"prompt_open":false`) || strings.Contains(js, leakMarker) {
		t.Errorf("status JSON = %s", js)
	}

	t.Setenv(keyAccount, "from-setting") // wins over OP_ACCOUNT
	st = srv.handleStatus(agentRequest{Op: agentOpStatus}).Status
	if st.OpAccount != "from-setting" {
		t.Errorf("status facts = %+v", st)
	}
}

// fakeAgent answers every request on dialAgent with the canned status.
func fakeAgent(t *testing.T, st *agentStatus) {
	t.Helper()
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		c1, c2 := net.Pipe()
		go func() {
			defer c2.Close()
			if _, err := bufio.NewReader(c2).ReadBytes('\n'); err != nil {
				return
			}
			data, _ := json.Marshal(agentResponse{OK: true, Status: st})
			c2.Write(append(data, '\n')) //nolint:errcheck // test pipe
		}()
		return c1, nil
	}
	t.Cleanup(func() { dialAgent = old })
}

// The agent never has the token, so a shell that has one is no difference.
func TestCheckAgent_TokenOfTheShellIsNoDifference(t *testing.T) {
	checkAgentSettings(t, "")
	fakeAgent(t, &agentStatus{PID: 42, Entries: []entryStatus{{Name: "A", Fresh: true}, {Name: "B"}}})
	t.Setenv(envServiceToken, leakMarker)
	status, detail := checkAgent()
	if status != statusOK || detail != "running (pid 42, 1/2 secrets fresh in memory)" {
		t.Errorf("[%s] %s", status, detail)
	}
}

func TestCheckAgent_DownUnchanged(t *testing.T) {
	stubAgentDown(t)
	if status, detail := checkAgent(); status != statusOK || detail != "not running (starts on demand)" {
		t.Errorf("[%s] %s", status, detail)
	}
}

// `opload agent status` prints exactly this text for a running agent.
func TestAgentStatusOutput_Unchanged(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	stubAgent(t, srv)
	var out strings.Builder
	if err := run([]string{"agent", "status"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("agent: running (pid %d, since %s)\nprofile: %s\nttl: %s\n  %-24s %s\n  %-24s %s\n",
		os.Getpid(), srv.startedAt.UTC().Format(time.RFC3339), os.Getenv("OPLOAD_PROFILE"), srv.ttl,
		"A", "not cached", "B", "not cached")
	if out.String() != want {
		t.Errorf("output:\n%q\nwant:\n%q", out.String(), want)
	}
}

func TestAgentStatusOutput_SaysWhyThereAreNoEntries(t *testing.T) {
	srv := newTestServer(t, "A=not-a-reference")
	stubAgent(t, srv)
	profile := os.Getenv("OPLOAD_PROFILE")
	status := func() string {
		var out strings.Builder
		if err := run([]string{"agent", "status"}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if want := "entries: none (" + profile + ": line 1: secret ref must start with op://)\n"; !strings.HasSuffix(status(), want) {
		t.Errorf("output = %q, want it to end with %q", status(), want)
	}
	// an agent of an earlier version gives no reason
	fakeAgent(t, &agentStatus{PID: 9, TTLSeconds: 1})
	if want := "entries: none (profile missing or empty)\n"; !strings.HasSuffix(status(), want) {
		t.Errorf("output = %q, want it to end with %q", status(), want)
	}
}

func TestRuntimeDir_RelativeRejected(t *testing.T) {
	for _, v := range []string{"rt", "./rt"} {
		t.Run(v, func(t *testing.T) {
			wd := t.TempDir()
			t.Chdir(wd)
			t.Setenv("OPLOAD_RUNTIME_DIR", v)
			_, err := runtimeDir()
			if err == nil || !strings.Contains(err.Error(), v) || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("err = %v, want one naming %q and \"absolute\"", err, v)
			}
			if _, statErr := os.Stat(filepath.Join(wd, "rt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("rt was created: %v", statErr)
			}
		})
	}
	t.Run("XDG", func(t *testing.T) {
		wd := t.TempDir()
		t.Chdir(wd)
		setOrUnsetEnv(t, "OPLOAD_RUNTIME_DIR", "")
		t.Setenv("XDG_RUNTIME_DIR", "xdg")
		// A relative XDG value is invalid and ignored: the default is used.
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		if got, err := runtimeDir(); err != nil || filepath.Dir(got) != tmp {
			t.Fatalf("runtimeDir() = %q, %v; want the default under TMPDIR", got, err)
		}
		if _, statErr := os.Stat(filepath.Join(wd, "xdg")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("xdg was created: %v", statErr)
		}
	})
	t.Run("absolute works", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "rt")
		t.Setenv("OPLOAD_RUNTIME_DIR", dir)
		if got, err := runtimeDir(); err != nil || got != dir {
			t.Errorf("got %q, %v", got, err)
		}
	})
}

func TestRunDoctor_RejectsArguments(t *testing.T) {
	stubOpCtx(t, func(_ context.Context, args ...string) ([]byte, error) {
		t.Errorf("op ran: %v", args)
		return nil, errors.New("must not run")
	})
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		t.Error("agent contacted")
		return nil, syscall.ENOENT
	}
	t.Cleanup(func() { dialAgent = old })
	wd := t.TempDir()
	t.Chdir(wd)
	t.Setenv("OPLOAD_RUNTIME_DIR", filepath.Join(wd, "rt"))

	var out, errOut strings.Builder
	err := run([]string{"doctor", "extra"}, &out, &errOut)
	if sil, ok := errors.AsType[silentError](err); !ok || sil.exit != exitUsage {
		t.Fatalf("err = %v, want exit %d", err, exitUsage)
	}
	if !strings.Contains(errOut.String(), `opload doctor takes no arguments (got "extra")`) ||
		!strings.Contains(errOut.String(), "opload doctor — check") {
		t.Errorf("stderr = %q", errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q", out.String())
	}
	if _, statErr := os.Stat(filepath.Join(wd, "rt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("runtime dir created")
	}
}

func TestRunDoctor_HelpRunsNothing(t *testing.T) {
	stubOpCtx(t, func(_ context.Context, args ...string) ([]byte, error) {
		t.Errorf("op ran: %v", args)
		return nil, errors.New("must not run")
	})
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		t.Error("agent contacted")
		return nil, syscall.ENOENT
	}
	t.Cleanup(func() { dialAgent = old })
	err := run([]string{"doctor", "--help"}, io.Discard, io.Discard)
	if sil, ok := errors.AsType[silentError](err); !ok || sil.exit != exitHelp {
		t.Fatalf("err = %v", err)
	}
}

// The child must see PWD=/ (its real working directory), and an empty
// OPLOAD_AUDIT_LOG must stay empty, not become the cwd.
func TestNewAgentCmd_PWDAndEmptyValues(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("OPLOAD_AUDIT_LOG", "")
	cmd := newAgentCmd("/bin/self", io.Discard)
	if n, v := childEnvCount(cmd.Env, "PWD"); n != 1 || v != "/" {
		t.Errorf("PWD: count %d value %q, want 1 \"/\"", n, v)
	}
	for _, name := range []string{"OPLOAD_AUDIT_LOG"} {
		if n, v := childEnvCount(cmd.Env, name); n > 1 || v != "" {
			t.Errorf("%s: count %d value %q, want empty", name, n, v)
		}
	}
}

// After an upgrade the old agent keeps running until it is stopped; a request
// it does not know must tell the user what to do, and its status has no TTL.
func TestAgentCall_UnknownOpNamesTheFix(t *testing.T) {
	stubAgent(t, newTestServer(t, "A=op://W/a/f"))
	_, err := agentCall(agentRequest{Op: "frobnicate"}, false)
	if err == nil || !strings.Contains(err.Error(), `unknown op "frobnicate"`) ||
		!strings.Contains(err.Error(), "opload agent stop") {
		t.Errorf("err = %v, want the unknown-op text plus the agent-stop hint", err)
	}
	// An ordinary error gets no such hint.
	if _, err := agentCall(agentRequest{Op: agentOpGet, Name: "NOPE"}, false); err == nil ||
		strings.Contains(err.Error(), "another opload version") {
		t.Errorf("err = %v, want a plain not-in-profile error", err)
	}
}

func TestRunAgentStatus_NoTTLFromOlderAgent(t *testing.T) {
	fakeAgent(t, &agentStatus{PID: 9, StartedAt: "2026-01-01T00:00:00Z", Profile: "/p"})
	var out, errOut strings.Builder
	if err := run([]string{"agent", "status"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ttl: unknown") || !strings.Contains(out.String(), "opload agent stop") ||
		strings.Contains(out.String(), "ttl: 0s") {
		t.Errorf("status = %q, want \"ttl: unknown\" with the agent-stop hint", out.String())
	}
}

// childEnvCount returns how many times name is set in env, and its value.
func childEnvCount(env []string, name string) (n int, val string) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			n++
			val = v
		}
	}
	return n, val
}

func TestNewAgentCmd_AbsolutePaths(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	here, err := os.Getwd() // what filepath.Abs will use
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_TEST_MARKER", "x")

	check := func(t *testing.T, name string, wantN int, want string) {
		t.Helper()
		cmd := newAgentCmd("/bin/self", io.Discard)
		if n, v := childEnvCount(cmd.Env, name); n != wantN || v != want {
			t.Errorf("%s: count %d value %q, want %d %q", name, n, v, wantN, want)
		}
		if n, v := childEnvCount(cmd.Env, "OPLOAD_TEST_MARKER"); n != 1 || v != "x" {
			t.Errorf("marker: count %d value %q", n, v)
		}
	}
	t.Run("relative", func(t *testing.T) {
		t.Setenv("OPLOAD_AUDIT_LOG", "logs")
		check(t, "OPLOAD_AUDIT_LOG", 1, filepath.Join(here, "logs"))
	})
	t.Run("absolute unchanged", func(t *testing.T) {
		t.Setenv("OPLOAD_AUDIT_LOG", "/var/audit")
		check(t, "OPLOAD_AUDIT_LOG", 1, "/var/audit")
	})
	t.Run("unset stays unset", func(t *testing.T) {
		setOrUnsetEnv(t, "OPLOAD_AUDIT_LOG", "")
		check(t, "OPLOAD_AUDIT_LOG", 0, "")
	})
}

func agentEnvHas(env []string, name string) bool {
	n, v := childEnvCount(env, name)
	return n == 1 && v != ""
}

func TestAgentEnv_AllowList(t *testing.T) {
	kept := []string{
		"OPLOAD_CACHE_TTL", "OPLOAD_ANYTHING", "OP_ACCOUNT",
		"HOME", "USER", "LOGNAME", "PATH", "PWD", "TMPDIR",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	}
	dropped := []string{
		"OP_FOO", "OP_DEVICE", "OP_SERVICE_ACCOUNT_TOKEN", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK", "ASDF_DIR",
		// what only `op` read
		"OP_SESSION", "OP_SESSION_abc", "OP_BIOMETRIC_UNLOCK_ENABLED", "OP_CONFIG_DIR", "OP_CONNECT_HOST", "OP_CONNECT_TOKEN",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		// near misses: only whole names and the prefix count
		"OP_ACCOUNT_X", "MY_OPLOAD_X", "PATHX", "Home",
	}
	var env []string
	for _, name := range append(append([]string{}, kept...), dropped...) {
		env = append(env, name+"=/canary")
	}
	got := agentEnv(env)
	for _, name := range kept {
		if !agentEnvHas(got, name) || !agentEnvAllowed(name) {
			t.Errorf("%s was dropped", name)
		}
	}
	for _, name := range dropped {
		if n, _ := childEnvCount(got, name); n != 0 || agentEnvAllowed(name) {
			t.Errorf("%s was kept", name)
		}
	}
	if len(got) != len(kept) {
		t.Errorf("%d variables kept, want %d", len(got), len(kept))
	}
}

func TestNewAgentCmd_AgentEnvDropsCanary(t *testing.T) {
	t.Setenv("OP_FOO", "canary")
	t.Setenv("OP_ACCOUNT", "canary")
	env := newAgentCmd("/bin/self", io.Discard).Env
	if n, _ := childEnvCount(env, "OP_FOO"); n != 0 {
		t.Error("OP_FOO reaches the agent")
	}
	if !agentEnvHas(env, "OP_ACCOUNT") {
		t.Error("OP_ACCOUNT does not reach the agent")
	}
}

// A relative XDG directory is invalid and the client ignores it, so it is left
// out: passed on in an absolute form, the agent would read another agent.env
// than the client checked.
func TestAgentEnv_RelativeXDGLeftOut(t *testing.T) {
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		for _, tc := range []struct {
			value string
			n     int
		}{
			{"cfg", 0},
			{"/abs/cfg", 1},
			{"", 1},
		} {
			want := ""
			if tc.n == 1 {
				want = tc.value
			}
			if n, v := childEnvCount(agentEnv([]string{name + "=" + tc.value}), name); n != tc.n || v != want {
				t.Errorf("%s=%q: count %d value %q, want %d %q", name, tc.value, n, v, tc.n, want)
			}
		}
	}
}

func TestAgentEnv_UnresolvableXDGLeftOut(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(gone, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := filepath.Abs("cfg"); err == nil {
		t.Skip("this system still names a deleted working directory")
	}
	got := agentEnv([]string{"XDG_CONFIG_HOME=cfg", "XDG_STATE_HOME=cache", "XDG_RUNTIME_DIR=/run/x"})
	if len(got) != 1 || !agentEnvHas(got, "XDG_RUNTIME_DIR") {
		t.Errorf("%d variables kept, want only XDG_RUNTIME_DIR", len(got))
	}
}

const agentEnvHelperMode = "agentenv-names"

func init() {
	// Stands in for the agent: records the variable names it was started with.
	testHelperModes[agentEnvHelperMode] = func() int {
		var lines []string
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			lines = append(lines, name)
		}
		out := filepath.Join(os.Getenv("OPLOAD_RUNTIME_DIR"), "names")
		if err := os.WriteFile(out+".tmp", []byte(strings.Join(lines, "\n")), 0600); err != nil {
			return 1
		}
		if err := os.Rename(out+".tmp", out); err != nil {
			return 1
		}
		return 0
	}
}

// The real spawn hands the filtered environment to the child. The child is this test binary in a helper mode, not an agent.
func TestSpawnAgent_PassesAgentEnv(t *testing.T) {
	runDir := filepath.Join(t.TempDir(), "rt")
	t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
	t.Setenv("OPLOAD_TEST_HELPER", agentEnvHelperMode)
	t.Setenv("OP_FOO", "canary")
	t.Setenv("OP_ACCOUNT", "canary")
	if err := spawnAgent(startConfig{}); err != nil {
		t.Fatal(err)
	}
	var data []byte
	deadline := time.Now().Add(10 * time.Second)
	for {
		var err error
		if data, err = os.ReadFile(filepath.Join(runDir, "names")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the spawned helper wrote nothing: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	lines := strings.Split(string(data), "\n")
	if slices.Contains(lines, "OP_FOO") || !slices.Contains(lines, "OP_ACCOUNT") {
		t.Errorf("child has OP_FOO: %v, OP_ACCOUNT: %v; want false, true",
			slices.Contains(lines, "OP_FOO"), slices.Contains(lines, "OP_ACCOUNT"))
	}
}

// checkAgentSettings writes agent.env into a fresh XDG_CONFIG_HOME and unsets
// what the shell could answer instead.
func checkAgentSettings(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range []string{keyAccount, envAccount} {
		setOrUnsetEnv(t, name, "")
	}
	if err := os.Mkdir(filepath.Join(dir, "opload"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "opload", settingsFileName), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// What the agent took from agent.env is no difference to a shell that does not
// export it.
func TestCheckAgent_AgentEnvValuesAreNoDifference(t *testing.T) {
	checkAgentSettings(t, "OPLOAD_ACCOUNT=work\n")
	fakeAgent(t, &agentStatus{PID: 1, OpAccount: "work"})
	if status, detail := checkAgent(); status != statusOK {
		t.Errorf("[%s] %s", status, detail)
	}
}

func TestCheckAgent_AccountDiffers(t *testing.T) {
	for _, tc := range []struct{ agent, shell, file, want string }{
		{"", "LEAK-MARKER-s", "", "account (agent: unset, shell: set)"},
		{"LEAK-MARKER-a", "", "", "account (agent: set, shell: unset)"},
		{"LEAK-MARKER-a", "LEAK-MARKER-s", "", "account (agent and shell name different accounts)"},
		{"LEAK-MARKER-a", "", "OPLOAD_ACCOUNT=LEAK-MARKER-f\n", "account (agent and shell name different accounts)"},
	} {
		checkAgentSettings(t, tc.file)
		setOrUnsetEnv(t, envAccount, tc.shell)
		fakeAgent(t, &agentStatus{PID: 1, OpAccount: tc.agent})
		status, detail := checkAgent()
		if status != statusWarn || !strings.Contains(detail, tc.want) || !strings.Contains(detail, "opload agent stop") {
			t.Errorf("[%s] %s, want %q", status, detail, tc.want)
		}
		if strings.Contains(detail, leakMarker) {
			t.Errorf("detail shows the account: %s", detail)
		}
	}
}

func TestCheckAgent_BadSettings(t *testing.T) {
	checkAgentSettings(t, "OPLOAD_CACHE_TTL=LEAK-MARKER\n")
	fakeAgent(t, &agentStatus{PID: 1})
	status, detail := checkAgent()
	if status != statusWarn || !strings.Contains(detail, "cannot compare") || !strings.Contains(detail, "settings check") ||
		strings.Contains(detail, "started with a different") || strings.Contains(detail, leakMarker) {
		t.Errorf("[%s] %s", status, detail)
	}
}

func TestCheckAgent_DeadLockWatch(t *testing.T) {
	for _, tc := range []struct {
		clearOn, watch string
		warn           bool
	}{
		{"lock", lockWatchInactive, true},
		{"lock,sleep", lockWatchInactive, true},
		{"off", lockWatchInactive, false},
		{"sleep", lockWatchInactive, false},
		{"lock", lockWatchActive, false},
		{"", "", false}, // an older agent
	} {
		checkAgentSettings(t, "")
		fakeAgent(t, &agentStatus{PID: 1, ClearOn: tc.clearOn, LockWatch: tc.watch})
		status, detail := checkAgent()
		warned := status == statusWarn && strings.Contains(detail, "no longer notices the screen lock") &&
			strings.Contains(detail, "refuses requests") && strings.Contains(detail, "`opload agent stop`")
		if warned != tc.warn || (!tc.warn && status != statusOK) {
			t.Errorf("clear_on %q, lock_watch %q: [%s] %s", tc.clearOn, tc.watch, status, detail)
		}
	}
}

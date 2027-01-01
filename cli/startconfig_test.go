package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// startConfigFile writes agent.env into a fresh XDG_CONFIG_HOME and returns its
// path.
func startConfigFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	path := filepath.Join(cfg, "opload", settingsFileName)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // not subject to the umask
		t.Fatal(err)
	}
	return path
}

// startConfigFailures are the reasons for which no agent may start.
var startConfigFailures = []struct {
	name, code, want string
	setup            func(t *testing.T)
}{
	{"bad agent.env", "bad_settings", "line 2: OPLOAD_CACHE_TTL", func(t *testing.T) {
		startConfigFile(t, "# mine\nOPLOAD_CACHE_TTL=bogus\n", 0600)
	}},
	{"loose agent.env", "bad_settings", "chmod 600", func(t *testing.T) {
		startConfigFile(t, "OPLOAD_CACHE_TTL=5m\n", 0666)
	}},
	{"bad environment value", "bad_settings", "OPLOAD_CACHE_TTL", func(t *testing.T) {
		t.Setenv("OPLOAD_CACHE_TTL", "bogus")
	}},
	{"bad clear policy in agent.env", "bad_settings", "line 1: OPLOAD_CLEAR_ON", func(t *testing.T) {
		startConfigFile(t, "OPLOAD_CLEAR_ON="+leakMarker+"\n", 0600)
	}},
	{"bad clear policy in the environment", "bad_settings", "OPLOAD_CLEAR_ON must be off", func(t *testing.T) {
		t.Setenv("OPLOAD_CLEAR_ON", leakMarker)
	}},
}

func startConfigCheckError(t *testing.T, err error, code, want string) {
	t.Helper()
	se, ok := errors.AsType[*startError](err)
	if !ok {
		t.Fatalf("err = %v, want a startError", err)
	}
	if se.code != code || !strings.Contains(err.Error(), want) {
		t.Errorf("code %q, err %v; want code %q and text %q", se.code, err, code, want)
	}
	if strings.Contains(err.Error(), leakMarker) {
		t.Error("the error repeats the value of the setting")
	}
}

func TestValidateAgentStart_Failures(t *testing.T) {
	for _, tc := range startConfigFailures {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			_, err := validateAgentStart()
			startConfigCheckError(t, err, tc.code, tc.want)
		})
	}
}

func TestValidateAgentStart_ResolvesSettings(t *testing.T) {
	// a line left from the time of `op` stops nothing
	startConfigFile(t, "OPLOAD_CACHE_TTL=5m\nOPLOAD_OP_BIN=no/such/op\nNEWER=1\n", 0600)
	cfg, err := validateAgentStart()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TTL != 5*time.Minute || !slices.Equal(cfg.Settings.unknown, []string{"OPLOAD_OP_BIN", "NEWER"}) {
		t.Errorf("config = %+v", cfg)
	}

	t.Setenv("OPLOAD_CACHE_TTL", "7m") // the environment wins
	if cfg, err = validateAgentStart(); err != nil || cfg.TTL != 7*time.Minute {
		t.Errorf("ttl = %v, %v; want 7m", cfg.TTL, err)
	}
}

func TestValidateAgentStart_ClearOn(t *testing.T) {
	lockPolicyStub(t)
	for _, tc := range []struct{ name, file, env, want string }{
		{"default", "", "", "off"},
		{"file", "OPLOAD_CLEAR_ON=lock\n", "", "lock"},
		{"environment", "", "sleep", "sleep"},
		{"environment wins", "OPLOAD_CLEAR_ON=lock\n", "off", "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startConfigFile(t, tc.file, 0600)
			t.Setenv("OPLOAD_CLEAR_ON", tc.env)
			cfg, err := validateAgentStart()
			if err != nil || cfg.ClearOn.String() != tc.want {
				t.Errorf("clear on %s, %v; want %s", cfg.ClearOn, err, tc.want)
			}
		})
	}
}

// A start that cannot work is reported by the client itself, at once, and no
// agent is spawned.
func TestAgentCall_StartErrorBlocksSpawn(t *testing.T) {
	for _, tc := range startConfigFailures {
		t.Run(tc.name, func(t *testing.T) {
			stubAgentDown(t)
			spawns := stubSpawn(t)
			writeTestProfile(t, "A=op://W/a/f")
			tc.setup(t)

			start := time.Now()
			_, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, true)
			startConfigCheckError(t, err, tc.code, tc.want)
			if d := time.Since(start); d > time.Second {
				t.Errorf("took %v, want at most 1s", d)
			}
			if *spawns != 0 {
				t.Errorf("spawn attempts = %d, want 0", *spawns)
			}
		})
	}
}

func TestGet_BadSettingsNotReportedAsSpawnFailure(t *testing.T) {
	stubAgentDown(t)
	spawns := stubSpawn(t)
	writeTestProfile(t, "A=op://W/a/f")
	path := startConfigFile(t, "\n\nOPLOAD_CLEAR_ON=never\n", 0600)

	var out, errOut strings.Builder
	err := run([]string{"get", "A"}, &out, &errOut)
	if err == nil {
		t.Fatal("get succeeded with a bad agent.env")
	}
	msg := err.Error() + errOut.String()
	if !strings.Contains(msg, path+": line 3: OPLOAD_CLEAR_ON") || strings.Contains(msg, "did not start") {
		t.Errorf("message = %q, want the settings error with its line", msg)
	}
	if *spawns != 0 || out.Len() != 0 {
		t.Errorf("spawns = %d, stdout = %q", *spawns, out.String())
	}
}

func TestRunAgentDaemon_StartErrorLeavesNothingBehind(t *testing.T) {
	for _, tc := range startConfigFailures {
		t.Run(tc.name, func(t *testing.T) {
			keepEnv(t)
			runDir := t.TempDir()
			t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
			tc.setup(t)

			done := make(chan error, 1)
			go func() { done <- runAgentDaemon(io.Discard) }()
			select {
			case err := <-done:
				startConfigCheckError(t, err, tc.code, tc.want)
			case <-time.After(3 * time.Second):
				t.Fatal("runAgentDaemon kept running")
			}
			if entries, err := os.ReadDir(runDir); err != nil || len(entries) != 0 {
				t.Errorf("runtime dir holds %v (read error %v), want nothing", entries, err)
			}
		})
	}
}

// startConfigStopDaemon ends a startTestDaemon daemon when the test does.
func startConfigStopDaemon(t *testing.T, daemonErr <-chan error) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
		if err := <-daemonErr; err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	})
}

func TestRunAgentDaemon_AppliesAgentSettings(t *testing.T) {
	for _, tc := range []struct {
		name, envTTL string
		want         int64
	}{
		{"file", "", 300},
		{"environment wins", "7m", 420},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startConfigFile(t, "OPLOAD_CACHE_TTL=5m\nOPLOAD_ACCOUNT=work\nOPLOAD_CLEAR_ON=sleep\n", 0600)
			t.Setenv("OPLOAD_CACHE_TTL", tc.envTTL)
			_, daemonErr := startTestDaemon(t)
			startConfigStopDaemon(t, daemonErr)

			resp, err := agentCall(agentRequest{Op: agentOpStatus}, false)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status.TTLSeconds != tc.want || resp.Status.OpAccount != "work" {
				t.Errorf("ttl %d s, account %q; want %d s and work",
					resp.Status.TTLSeconds, resp.Status.OpAccount, tc.want)
			}
			if resp.Status.ClearOn != "sleep" {
				t.Errorf("clear on %q, want sleep", resp.Status.ClearOn)
			}
		})
	}
	// The daemon ran in this process: its settings must not outlive the test.
	for _, name := range []string{keyCacheTTL, keyAccount, keyClearOn} {
		if os.Getenv(name) != "" {
			t.Errorf("%s is still set after the daemon ended", name)
		}
	}
}

func TestRunAgentDaemon_LogsUnknownSettingByName(t *testing.T) {
	keepEnv(t)
	startConfigFile(t, "OPLOAD_FUTURE=dummy-value\n", 0600)
	// A runtime dir the daemon refuses ends it right after the settings.
	t.Setenv("OPLOAD_RUNTIME_DIR", "relative")
	var log strings.Builder
	if err := runAgentDaemon(&log); err == nil {
		t.Fatal("daemon ran with a relative runtime dir")
	}
	if !strings.Contains(log.String(), "OPLOAD_FUTURE") || strings.Contains(log.String(), "dummy-value") {
		t.Errorf("log = %q, want the unknown key's name and not its value", log.String())
	}
}

// An agent started by launchd or by hand did not get its environment from
// agentEnv, so the daemon drops what agentEnv would have dropped, before it
// asks 1Password.
func TestRunAgentDaemon_DropsRefusedEnv(t *testing.T) {
	names := []string{"AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK", "OP_FOO", "OP_ACCOUNT"}
	for _, name := range names {
		t.Setenv(name, "canary")
	}
	var mu sync.Mutex
	seen := map[string][]string{} // first look of each stub, names only
	record := func(who string) {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := seen[who]; ok {
			return
		}
		found := []string{}
		for _, name := range names {
			if _, ok := os.LookupEnv(name); ok {
				found = append(found, name)
			}
		}
		seen[who] = found
	}
	stubOp(t, func(...string) ([]byte, error) { record("run"); return []byte("dummy-value\n"), nil })

	_, daemonErr := startTestDaemon(t)
	startConfigStopDaemon(t, daemonErr)
	if _, err := agentCall(agentRequest{Op: agentOpWarm}, false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, who := range []string{"run"} {
		if got, ok := seen[who]; !ok || !slices.Equal(got, []string{"OP_ACCOUNT"}) {
			t.Errorf("%s saw %v (called: %v), want only OP_ACCOUNT", who, got, ok)
		}
	}
}

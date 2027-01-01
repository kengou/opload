package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testHelperModes lets the test binary stand in for a child process: a test
// file registers a mode from init() and starts this binary with
// OPLOAD_TEST_HELPER set to its name.
var testHelperModes = map[string]func() int{}

func TestMain(m *testing.M) {
	// First, also for a helper mode: no test process builds a real client.
	onePasswordClient = &fakeOnePassword{connectFn: func(context.Context) error { return errNoFake }}
	// Nor does one show a prompt of macOS; a test that is about it has its own.
	askPresence = func(context.Context, string) error { return nil }
	if mode, ok := testHelperModes[os.Getenv("OPLOAD_TEST_HELPER")]; ok {
		os.Exit(mode())
	}
	os.Exit(runIsolated(m))
}

// runIsolated runs the tests with every opload path inside one throwaway
// directory, so no test can read the developer's settings, profile, agent or
// audit log. TestMain has replaced 1Password by one that fails.
func runIsolated(m *testing.M) int {
	// under /tmp: a unix socket path in the runtime dir must stay short
	dir, err := os.MkdirTemp("/tmp", "oplm")
	if err != nil {
		fmt.Fprintf(os.Stderr, "test setup: %v\n", err)
		return 1
	}
	defer os.RemoveAll(dir)

	if err := isolateEnv(dir); err != nil {
		fmt.Fprintf(os.Stderr, "test setup: %v\n", err)
		return 1
	}
	return m.Run()
}

// isolationKeeps are the variables of an agent that the tests take from the
// shell: Go and the system's tools need them.
var isolationKeeps = []string{"HOME", "USER", "LOGNAME", "PATH", "PWD", "TMPDIR"}

func isolateEnv(dir string) error {
	runDir := filepath.Join(dir, "rt")
	if err := os.Mkdir(runDir, 0700); err != nil {
		return err
	}
	// What an agent, and with it the start rule, would see of this shell.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !agentEnvAllowed(name) || slices.Contains(isolationKeeps, name) || strings.HasPrefix(name, "OPLOAD_TEST_") {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			return err
		}
	}
	for name, value := range map[string]string{
		"XDG_CONFIG_HOME":    filepath.Join(dir, "cfg"),
		"XDG_STATE_HOME":     filepath.Join(dir, "state"),
		"OPLOAD_RUNTIME_DIR": runDir,
		"OPLOAD_AUDIT_LOG":   filepath.Join(dir, "audit"),
		"OPLOAD_PROFILE":     filepath.Join(dir, "profile.env"),
	} {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}

// No variable of the developer's shell that an agent would get reaches a test.
func TestIsolateEnv(t *testing.T) {
	keepEnv(t)
	names := append([]string{"OPLOAD_VAULT", "OPLOAD_CLEAR_ON"}, agentEnvNames...)
	for _, name := range names {
		if !slices.Contains(isolationKeeps, name) {
			t.Setenv(name, "dummy")
		}
	}
	path := os.Getenv("PATH")
	if err := isolateEnv(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if os.Getenv(name) == "dummy" {
			t.Errorf("%s is still set", name)
		}
	}
	if os.Getenv("PATH") != path {
		t.Error("PATH changed")
	}
}

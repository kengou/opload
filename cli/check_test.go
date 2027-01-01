package main

import (
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"
)

func checkOutput(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := runCheck(args, &out, io.Discard); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	return out.String()
}

// The shell of a program hands over the functions it has. Those of a new secret are
// missing until the program was closed and opened again.
func TestRunCheck_Functions(t *testing.T) {
	srv := newTestServer(t, "JIRA_PAT=op://W/a/f", "TIME=op://W/b/f", "NEW_TOKEN=op://W/c/f", "PATH=op://W/d/f")
	srv.logOut = io.Discard
	stubAgent(t, srv)
	for _, tc := range []struct {
		name      string
		functions []string
		want, not string
	}{
		{"all", []string{"jira_pat", "new_token", "op_time"}, "$(name)          works for every secret", "Close"},
		{"a new secret", []string{"jira_pat", "op_time"}, "missing: new_token. Close this program", "jira_pat"},
		{"none", nil, "no functions here. Close this program", "missing:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkOutput(t, tc.functions...)
			if !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
				t.Errorf("want %q and not %q:\n%s", tc.want, tc.not, got)
			}
			if !strings.Contains(got, "opload get NAME  works, also for a new secret") {
				t.Errorf("nothing about `opload get`:\n%s", got)
			}
		})
	}
}

func TestRunCheck_Variables(t *testing.T) {
	srv := newTestServer(t, "JIRA_PAT=op://W/a/f", "GITLAB=op://W/b/f")
	srv.logOut = io.Discard
	stubAgent(t, srv)
	t.Setenv("JIRA_PAT", "")
	t.Setenv("GITLAB", "")
	if got := checkOutput(t); !strings.Contains(got, "$NAME            not set. A program") {
		t.Errorf("none:\n%s", got)
	}
	t.Setenv("JIRA_PAT", leakMarker)
	got := checkOutput(t)
	if !strings.Contains(got, "$NAME            set for 1 of 2") {
		t.Errorf("one:\n%s", got)
	}
	t.Setenv("GITLAB", leakMarker)
	if all := checkOutput(t); !strings.Contains(all, "$NAME            set for every secret") {
		t.Errorf("both:\n%s", all)
	} else if strings.Contains(got+all, leakMarker) {
		t.Errorf("a value was printed:\n%s", got+all)
	}
}

func TestRunCheck_EmptyList(t *testing.T) {
	srv := newTestServer(t, "")
	srv.logOut = io.Discard
	stubAgent(t, srv)
	err := runCheck(nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no secrets") {
		t.Errorf("err = %v", err)
	}
}

// It reads no value, so it opens no prompt and the log names no reader.
func TestRunCheck_ReadsNothing(t *testing.T) {
	srv := newTestServer(t, "JIRA_PAT=op://W/a/f")
	srv.logOut = io.Discard
	calls := doctorAgentOp(t, nil)
	stubAgent(t, srv)
	checkOutput(t, "jira_pat")
	if got := calls.all(); len(got) != 0 {
		t.Errorf("1Password was asked: %q", got)
	}
}

// A sandbox such as the one of Codex refuses the connection. The program has to learn
// what to do about it, from the check and from `get`.
func TestAgentCall_Sandboxed(t *testing.T) {
	writeTestProfile(t, "JIRA_PAT=op://W/a/f")
	stubDialErr(t, syscall.EPERM)
	spawns := stubSpawn(t)
	if _, err := agentCall(agentRequest{Op: agentOpGet, Name: "JIRA_PAT"}, true); err == nil ||
		!strings.Contains(err.Error(), "outside its sandbox") {
		t.Errorf("get: err = %v", err)
	}
	// What the program was started with is there all the same.
	t.Setenv("JIRA_PAT", leakMarker)
	var out strings.Builder
	err := runCheck(nil, &out, io.Discard)
	if silent := (silentError{}); !errors.As(err, &silent) || silent.exit != exitFailure {
		t.Errorf("check: err = %v", err)
	}
	for _, want := range []string{"opload get NAME  does not work", "outside its sandbox", "$NAME            set for every secret"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("check misses %q:\n%s", want, out.String())
		}
	}
	stubDialErr(t, syscall.EACCES)
	if _, err := agentCall(agentRequest{Op: agentOpStatus}, true); err == nil || strings.Contains(err.Error(), "sandbox") {
		t.Errorf("another refusal: err = %v", err)
	}
	if *spawns != 0 {
		t.Errorf("%d spawns", *spawns)
	}
}

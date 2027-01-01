package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// agentStartRuntimeDir gives the test a runtime directory whose socket path is
// short enough, and the setting without which nothing starts on a Mac.
func agentStartRuntimeDir(t *testing.T) string {
	t.Helper()
	keepEnv(t)
	dir, err := os.MkdirTemp("/tmp", "oplt") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("OPLOAD_RUNTIME_DIR", dir)
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	return dir
}

// agentStartDaemons makes a spawn run the daemon in this process, after before
// when that is set. It counts the spawns and ends the daemon with the test.
func agentStartDaemons(t *testing.T, before func()) *atomic.Int32 {
	t.Helper()
	spawns := new(atomic.Int32)
	var running sync.WaitGroup
	old := spawnAgentFn
	spawnAgentFn = func(startConfig) error {
		spawns.Add(1)
		if before != nil {
			before()
		}
		running.Go(func() {
			if err := runAgentDaemon(io.Discard); err != nil {
				t.Errorf("daemon: %v", err)
			}
		})
		return nil
	}
	t.Cleanup(func() {
		spawnAgentFn = old
		if spawns.Load() == 0 {
			return
		}
		if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
		running.Wait()
	})
	return spawns
}

// agentStartDecode requires that out is one line of JSON and returns it.
func agentStartDecode(t *testing.T, out string) startResult {
	t.Helper()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("stdout = %q, want one line", out)
	}
	var res startResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("stdout = %q: %v", out, err)
	}
	return res
}

// agentStartRun is `opload agent start --detached`.
func agentStartRun(t *testing.T) (res startResult, out string, exit int) {
	t.Helper()
	var stdout, stderr strings.Builder
	err := run([]string{"agent", "start", "--detached"}, &stdout, &stderr)
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q", stderr.String())
	}
	return agentStartDecode(t, stdout.String()), stdout.String(), exitCodeOf(err)
}

// agentStartWantFailure runs a start that must fail with code and a text that
// contains want.
func agentStartWantFailure(t *testing.T, dir, code, want string) startResult {
	t.Helper()
	res, out, exit := agentStartRun(t)
	if exit != exitFailure || res.OK || res.ErrorCode != code || !strings.Contains(res.Error, want) {
		t.Errorf("exit %d, %s; want exit 1, code %s and text %q", exit, out, code, want)
	}
	if res.Log != filepath.Join(dir, agentLogName) {
		t.Errorf("log = %q, want the agent log in %s", res.Log, dir)
	}
	if res.PID != 0 || res.Method != "" || res.Proto != 0 {
		t.Errorf("%s has fields of a success", out)
	}
	return res
}

func agentStartShorten(t *testing.T, bound *time.Duration, d time.Duration) {
	t.Helper()
	old := *bound
	*bound = d
	t.Cleanup(func() { *bound = old })
}

func TestAgentStart_DirectThenAlreadyRunning(t *testing.T) {
	dir := agentStartRuntimeDir(t)
	spawns := agentStartDaemons(t, nil)

	res, out, exit := agentStartRun(t)
	want := startResult{OK: true, PID: os.Getpid(), Method: "direct", Proto: protoVersion}
	if exit != 0 || res != want {
		t.Fatalf("exit %d, %s; want exit 0 and %+v", exit, out, want)
	}
	if !strings.HasPrefix(out, `{"ok":true,"pid":`) || !strings.HasSuffix(out, `,"method":"direct","proto":2}`+"\n") {
		t.Errorf("stdout = %q", out)
	}
	for _, name := range []string{"start.lock", agentLockName} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("%s: %v, %v; want mode 0600", name, info, err)
		}
	}

	// Nothing is started, so nothing is validated.
	startConfigFile(t, "OPLOAD_CACHE_TTL=bogus\n", 0600)
	t.Setenv("OP_BIOMETRIC_UNLOCK_ENABLED", "")
	want.Method = "already_running"
	if res, out, exit = agentStartRun(t); exit != 0 || res != want {
		t.Errorf("exit %d, %s; want exit 0 and %+v", exit, out, want)
	}
	if n := spawns.Load(); n != 1 {
		t.Errorf("%d spawns, want 1", n)
	}
}

func TestAgentStart_Failures(t *testing.T) {
	type failure struct {
		name, code, want string
		setup            func(t *testing.T)
	}
	cases := []failure{
		{"no lock watch", "lock_watch_unavailable", "no registration", func(t *testing.T) {
			lockPolicyStub(t)
			openLockWatch = func(context.Context, func(), func(error)) (*lockWatch, error) {
				return nil, errors.New("no registration")
			}
			startConfigFile(t, "OPLOAD_CLEAR_ON=lock\n", 0600)
		}},
	}
	for _, tc := range startConfigFailures {
		cases = append(cases, failure(tc))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := agentStartRuntimeDir(t)
			spawns := stubSpawn(t)
			tc.setup(t)
			res := agentStartWantFailure(t, dir, tc.code, tc.want)
			if strings.Contains(res.Error, leakMarker) || strings.Contains(res.Error, keyClearOn+" is ") {
				t.Errorf("the error repeats the value of a setting: %s", res.Error)
			}
			if *spawns != 0 {
				t.Errorf("%d spawns, want 0", *spawns)
			}
		})
	}
}

func TestAgentStart_SpawnFails(t *testing.T) {
	dir := agentStartRuntimeDir(t)
	spawns := stubSpawn(t)
	agentStartWantFailure(t, dir, "start_failed", "spawn refused")
	if *spawns != 1 {
		t.Errorf("%d spawns, want 1", *spawns)
	}

	agentStartShorten(t, &agentSpawnWait, 100*time.Millisecond)
	spawnAgentFn = func(startConfig) error { return nil } // restored by stubSpawn
	agentStartWantFailure(t, dir, "start_failed", "did not answer")
}

// No directory, no place for a lock or a log.
func TestAgentStart_UnusableRuntimeDir(t *testing.T) {
	dir := agentStartRuntimeDir(t)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	spawns := stubSpawn(t)
	res, out, exit := agentStartRun(t)
	if exit != exitFailure || res.OK || res.ErrorCode != "start_failed" || !strings.Contains(res.Error, "chmod 700") {
		t.Errorf("exit %d, %s", exit, out)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || *spawns != 0 {
		t.Errorf("directory holds %v (%v), %d spawns; want nothing", entries, err, *spawns)
	}
}

// The environment wins over agent.env: where it sets the policy, the advised
// command alone changes nothing.
func TestAgentStart_LockWatchHint(t *testing.T) {
	lockPolicyStub(t)
	openLockWatch = func(context.Context, func(), func(error)) (*lockWatch, error) {
		return nil, errors.New("no registration")
	}
	dir := agentStartRuntimeDir(t)
	stubSpawn(t)
	const hint = "unset OPLOAD_CLEAR_ON in the environment"
	startConfigFile(t, "OPLOAD_CLEAR_ON=lock\n", 0600)
	if res := agentStartWantFailure(t, dir, "lock_watch_unavailable", "config set OPLOAD_CLEAR_ON off"); strings.Contains(res.Error, hint) {
		t.Errorf("error = %q, but the environment does not set it", res.Error)
	}
	t.Setenv("OPLOAD_CLEAR_ON", "lock")
	agentStartWantFailure(t, dir, "lock_watch_unavailable", hint)
}

func TestAgentStart_ParallelStartsSpawnOnce(t *testing.T) {
	agentStartRuntimeDir(t)
	spawns := agentStartDaemons(t, nil)
	results := make([]startResult, 2)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = startAgentDetached() })
	}
	wg.Wait()
	methods := results[0].Method + " " + results[1].Method
	if methods != "direct already_running" && methods != "already_running direct" {
		t.Errorf("results %+v", results)
	}
	if results[0].PID == 0 || results[0].PID != results[1].PID || spawns.Load() != 1 {
		t.Errorf("results %+v, %d spawns; want one pid and 1 spawn", results, spawns.Load())
	}
}

// agentStartHoldLock takes name in dir as another process would.
func agentStartHoldLock(t *testing.T, dir, name string) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAgentStart_LockNeverReleased(t *testing.T) {
	for _, tc := range []struct {
		lock  string
		bound *time.Duration
	}{{agentLockName, &agentLockWait}, {"start.lock", &startLockWait}} {
		t.Run(tc.lock, func(t *testing.T) {
			dir := agentStartRuntimeDir(t)
			spawns := stubSpawn(t)
			agentStartHoldLock(t, dir, tc.lock)
			agentStartShorten(t, tc.bound, 200*time.Millisecond)
			start := time.Now()
			agentStartWantFailure(t, dir, "start_failed", tc.lock)
			if d := time.Since(start); d < 200*time.Millisecond || d > 5*time.Second {
				t.Errorf("took %v, want the bound of 200ms", d)
			}
			if *spawns != 0 {
				t.Errorf("%d spawns, want 0", *spawns)
			}
		})
	}
}

// A lock file that is none ends the start at once.
func TestAgentStart_LockIsFIFO(t *testing.T) {
	for _, lock := range []string{agentLockName, startLockName} {
		t.Run(lock, func(t *testing.T) {
			dir := agentStartRuntimeDir(t)
			spawns := stubSpawn(t)
			if err := syscall.Mkfifo(filepath.Join(dir, lock), 0600); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			agentStartWantFailure(t, dir, "start_failed", lock+" is not a regular file")
			if d := time.Since(start); d > time.Second {
				t.Errorf("took %v", d)
			}
			if *spawns != 0 {
				t.Errorf("%d spawns, want 0", *spawns)
			}
		})
	}
}

const agentStartOlderPID = 999999

// agentStartOlderAgent holds the socket and the lock like an agent of protocol
// version 1, which answers `status` without a proto, also while it shuts down.
// After answers replies it closes the socket and, a little later, frees the lock;
// with 0 it does so only when the test ends.
func agentStartOlderAgent(t *testing.T, dir string, answers int) {
	t.Helper()
	lock := agentStartHoldLock(t, dir, agentLockName)
	listener, err := net.Listen("unix", filepath.Join(dir, agentSockName))
	if err != nil {
		t.Fatal(err)
	}
	reply, err := json.Marshal(v1Response{OK: true, Status: &v1Status{
		PID: agentStartOlderPID, StartedAt: "2026-01-02T03:04:05Z", Profile: "/p", TTLSeconds: 60,
		Entries: []v1Entry{}, OpBin: "/op",
	}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := 1; ; n++ {
			conn, err := listener.Accept()
			if err != nil {
				return // the test ended
			}
			if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
				t.Errorf("older agent: %v", err)
			}
			if _, err := conn.Write(append(reply, '\n')); err != nil {
				t.Errorf("older agent: %v", err)
			}
			conn.Close()
			if n == answers {
				listener.Close()
				time.Sleep(300 * time.Millisecond)
				lock.Close()
				return
			}
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })
}

func TestAgentStart_OlderAgentShutsDown(t *testing.T) {
	dir := agentStartRuntimeDir(t)
	spawns := agentStartDaemons(t, nil)
	agentStartOlderAgent(t, dir, 2)
	// The first answer; the start gets the second.
	if resp, err := agentCall(agentRequest{Op: agentOpStatus}, false); err != nil || resp.Proto != 0 {
		t.Fatalf("the older agent: %+v, %v", resp, err)
	}
	res, out, exit := agentStartRun(t)
	if exit != 0 || !res.OK || res.Method != "direct" || res.PID == agentStartOlderPID || res.Proto != protoVersion {
		t.Errorf("exit %d, %s; want a new agent", exit, out)
	}
	if n := spawns.Load(); n != 1 {
		t.Errorf("%d spawns, want 1", n)
	}
}

func TestAgentStart_OlderAgentKeepsRunning(t *testing.T) {
	dir := agentStartRuntimeDir(t)
	spawns := stubSpawn(t)
	agentStartOlderAgent(t, dir, 0)
	agentStartShorten(t, &agentLockWait, 200*time.Millisecond)
	res := agentStartWantFailure(t, dir, "start_failed", "older opload agent is still running")
	if !strings.Contains(res.Error, "`opload agent stop`") {
		t.Errorf("error = %q, want the remedy", res.Error)
	}
	if *spawns != 0 {
		t.Errorf("%d spawns, want 0", *spawns)
	}
}

// A shell's own start takes no start lock: its agent may appear while this one
// waits for the agent lock.
func TestAgentStart_OtherAgentAppearsMeanwhile(t *testing.T) {
	_, daemonErr := startTestDaemon(t)
	startConfigStopDaemon(t, daemonErr)
	spawns := stubSpawn(t)
	var dials atomic.Int32
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, syscall.ECONNREFUSED // it does not listen yet
		}
		return old()
	}
	t.Cleanup(func() { dialAgent = old })
	begun := time.Now()
	if res, out, exit := agentStartRun(t); exit != 0 || res.Method != "already_running" || res.PID != os.Getpid() {
		t.Errorf("exit %d, %s", exit, out)
	}
	if d := time.Since(begun); d > agentLockWait/2 {
		t.Errorf("took %v although an agent answered", d)
	}
	if *spawns != 0 {
		t.Errorf("%d spawns, want 0", *spawns)
	}
}

func TestWire_AgentStartGoldens(t *testing.T) {
	dir := agentStartRuntimeDir(t)
	agentStartDaemons(t, nil)
	res, _, _ := agentStartRun(t)
	res.PID = 4242
	goldenJSON(t, "start_ok", res)
	goldenJSON(t, "start_failed", startFailure(dir, &startError{startCodeBadSettings, errBadSettings}))
}

const agentStartHelperMode = "agentstart-opload"

func init() {
	// The test binary as `opload` itself. The agent it spawns inherits the mode.
	testHelperModes[agentStartHelperMode] = func() int {
		return exitCodeOf(run(os.Args[1:], os.Stdout, os.Stderr))
	}
}

// The app reads both pipes to their end. An agent that inherited one would keep
// it open for as long as it lives.
func TestAgentStart_RealAgentKeepsNoPipeOpen(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "oplt") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	runDir := filepath.Join(dir, "rt")
	t.Setenv("OPLOAD_RUNTIME_DIR", runDir) // for the calls of this process
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "agent", "start", "--detached")
	cmd.Env = []string{
		"OPLOAD_TEST_HELPER=" + agentStartHelperMode,
		"OPLOAD_RUNTIME_DIR=" + runDir,
		"OPLOAD_AUDIT_LOG=" + filepath.Join(dir, "audit"),
		"OPLOAD_PROFILE=" + filepath.Join(dir, "profile.env"),
		"OPLOAD_CLEAR_ON=off",
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "cfg"),
		"XDG_STATE_HOME=" + filepath.Join(dir, "state"),
		"HOME=" + dir,
		"PATH=/usr/bin:/bin",
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := 0
	gone := func() bool { return pid != 0 && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
	t.Cleanup(func() { // for a test that failed half-way
		if !gone() {
			agentCall(agentRequest{Op: agentOpStop}, false) //nolint:errcheck // best effort
		}
	})

	var out, errOut []byte
	var readers sync.WaitGroup
	readers.Go(func() { out, _ = io.ReadAll(stdout) })    //nolint:errcheck // judged by its content
	readers.Go(func() { errOut, _ = io.ReadAll(stderr) }) //nolint:errcheck // judged by its content
	ended := make(chan struct{})
	go func() { readers.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill() //nolint:errcheck // it may have exited
		t.Fatal("a pipe is still open after 5s: the agent inherited it")
	}
	t.Logf("both pipes ended after %v", time.Since(began))
	if err := cmd.Wait(); err != nil {
		t.Errorf("exit: %v, stdout %q, stderr %q", err, out, errOut)
	}
	if len(errOut) != 0 {
		t.Errorf("stderr = %q", errOut)
	}
	res := agentStartDecode(t, string(out))
	if !res.OK || res.Method != "direct" || res.PID <= 0 || res.PID == cmd.Process.Pid {
		t.Fatalf("stdout = %s", out)
	}
	pid = res.PID
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the agent does not run: %v", err)
	}

	if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !gone(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("agent %d still runs after stop", pid)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Error(err)
	}
}

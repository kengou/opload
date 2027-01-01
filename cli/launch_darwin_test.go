package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const launchdHelperMode = "launchd-noisy-launchctl"

func init() {
	// No test may reach the real launchd by a missed stub. The guarded real run
	// uses a binary of its own.
	runLaunchctl = func(...string) error { return errors.New("test: launchctl is not stubbed") }

	// `opload` with the program of OPLOAD_TEST_NOISY in the place of launchctl.
	testHelperModes[launchdHelperMode] = func() int {
		os.Unsetenv("OPLOAD_TEST_HELPER") // it would select the direct start
		noisy := os.Getenv("OPLOAD_TEST_NOISY")
		os.Unsetenv("OPLOAD_TEST_NOISY")
		runLaunchctl = func(args ...string) error { return runBounded(noisy, args...) }
		spawnAgentFn = func(startConfig) error { return errors.New("stub: spawn refused") }
		return exitCodeOf(run(os.Args[1:], os.Stdout, os.Stderr))
	}
}

// launchdClosedEnv gives the test a runtime directory and an environment that a
// launchd job may carry: every other variable an agent may have is empty.
func launchdClosedEnv(t *testing.T) string {
	t.Helper()
	dir := agentStartRuntimeDir(t)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); agentEnvAllowed(name) && !slices.Contains(launchdEnvNames, name) {
			t.Setenv(name, "")
		}
	}
	return dir
}

// launchdStub records the launchctl calls. The nth bootout calls bootout(n) and
// fails, as it does for an absent label.
func launchdStub(t *testing.T, bootstrap func() error, bootout func(n int)) *[][]string {
	t.Helper()
	calls := new([][]string)
	boots := 0
	old := runLaunchctl
	runLaunchctl = func(args ...string) error {
		*calls = append(*calls, args)
		switch args[0] {
		case "bootstrap":
			return bootstrap()
		case "bootout":
			boots++
			if bootout != nil {
				bootout(boots)
			}
			return errors.New("exit status 3")
		}
		t.Errorf("unexpected launchctl %q", args)
		return errors.New("unexpected")
	}
	t.Cleanup(func() { runLaunchctl = old })
	return calls
}

// launchdDaemon returns a function that runs the daemon in this process, as a
// bootstrap would in another. The daemon ends with the test.
func launchdDaemon(t *testing.T) (start func()) {
	t.Helper()
	var running sync.WaitGroup
	started := false
	t.Cleanup(func() {
		if !started {
			return
		}
		if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
		running.Wait()
	})
	return func() {
		started = true
		running.Go(func() {
			if err := runAgentDaemon(io.Discard); err != nil {
				t.Errorf("daemon: %v", err)
			}
		})
	}
}

func launchdWantCalls(t *testing.T, dir string, calls [][]string, verbs ...string) {
	t.Helper()
	domain := "gui/" + strconv.Itoa(os.Getuid())
	var want [][]string
	for _, verb := range verbs {
		if verb == "bootstrap" {
			want = append(want, []string{verb, domain, filepath.Join(dir, "agent.plist")})
		} else {
			want = append(want, []string{verb, domain + "/" + launchdJobLabel(dir)})
		}
	}
	if !slices.EqualFunc(calls, want, slices.Equal) {
		t.Errorf("launchctl calls = %q, want %q", calls, want)
	}
}

type launchdJSON struct {
	Label                string
	ProgramArguments     []string
	RunAtLoad            bool
	StandardOutPath      string
	StandardErrorPath    string
	WorkingDirectory     string
	EnvironmentVariables map[string]string
}

// launchdReadPlist has the system's own parser read the file. A key that
// launchdJSON does not know, KeepAlive for one, is an error.
func launchdReadPlist(t *testing.T, path string) launchdJSON {
	t.Helper()
	out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		t.Fatalf("plutil: %v", err)
	}
	var job launchdJSON
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&job); err != nil {
		t.Fatalf("plist: %v", err)
	}
	return job
}

// launchdWantNoCanary requires that no file below dir contains leakMarker.
func launchdWantNoCanary(t *testing.T, dir string) {
	t.Helper()
	files := os.DirFS(dir)
	err := fs.WalkDir(files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := fs.ReadFile(files, path)
		if bytes.Contains(data, []byte(leakMarker)) {
			t.Errorf("%s contains the canary", path)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}

func launchdLog(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, agentLogName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Error(err)
	}
	return string(data)
}

func launchdWantFallbackLine(t *testing.T, dir string) {
	t.Helper()
	log := launchdLog(t, dir)
	if strings.Count(log, "\n") != 1 || !strings.Contains(log, "launchd") || !strings.Contains(log, "direct") {
		t.Errorf("agent log = %q, want one line about launchd and the direct start", log)
	}
}

func TestLaunchd_Label(t *testing.T) {
	a, b := launchdJobLabel("/tmp/a"), launchdJobLabel("/tmp/b")
	if !regexp.MustCompile(`^com\.opload\.agent\.[0-9a-f]{12}$`).MatchString(a) || a == b || a != launchdJobLabel("/tmp/a") {
		t.Errorf("labels %q and %q", a, b)
	}
}

func TestLaunchd_StartsThroughBootstrap(t *testing.T) {
	dir := launchdClosedEnv(t)
	t.Setenv("OP_FOO", leakMarker)
	t.Setenv("AWS_SECRET_ACCESS_KEY", leakMarker)
	t.Setenv("OP_ACCOUNT", "my.example")
	t.Setenv("OP_CONFIG_DIR", "")
	audit := os.Getenv("OPLOAD_AUDIT_LOG")
	spawns := stubSpawn(t)
	start := launchdDaemon(t)
	var job launchdJSON
	calls := launchdStub(t, func() error {
		for _, name := range []string{"agent.plist", agentLogName} {
			if info, err := os.Lstat(filepath.Join(dir, name)); err != nil || info.Mode() != 0600 {
				t.Errorf("%s: %v, %v; want a file of mode 0600", name, info, err)
			}
		}
		job = launchdReadPlist(t, filepath.Join(dir, "agent.plist"))
		start()
		return nil
	}, nil)

	want := startResult{OK: true, PID: os.Getpid(), Method: "launchd", Proto: protoVersion}
	if res, out, exit := agentStartRun(t); exit != 0 || res != want {
		t.Fatalf("exit %d, %s; want exit 0 and %+v", exit, out, want)
	}
	launchdWantCalls(t, dir, *calls, "bootout", "bootstrap")

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, agentLogName)
	if job.Label != launchdJobLabel(dir) || !slices.Equal(job.ProgramArguments, []string{self, "agent", "run"}) ||
		!job.RunAtLoad || job.StandardOutPath != log || job.StandardErrorPath != log || job.WorkingDirectory != "/" {
		t.Errorf("job %s, program %q, RunAtLoad %v, output %q and %q, directory %q",
			job.Label, job.ProgramArguments, job.RunAtLoad, job.StandardOutPath, job.StandardErrorPath, job.WorkingDirectory)
	}
	env := job.EnvironmentVariables
	for name, want := range map[string]string{
		"OPLOAD_RUNTIME_DIR": dir, "OPLOAD_AUDIT_LOG": audit, "OP_ACCOUNT": "my.example",
	} {
		if env[name] != want {
			t.Errorf("%s in the plist is not the expected value", name)
		}
	}
	if _, ok := env["OPLOAD_ACCOUNT"]; ok {
		t.Error("an empty variable is in the plist")
	}
	for name := range env {
		if !slices.Contains(launchdEnvNames, name) {
			t.Errorf("%s is in the plist", name)
		}
	}
	launchdWantNoCanary(t, dir)
	if log := launchdLog(t, dir); log != "" {
		t.Errorf("agent log = %q", log)
	}

	// A running agent is left alone.
	want.Method = "already_running"
	if res, out, exit := agentStartRun(t); exit != 0 || res != want {
		t.Errorf("exit %d, %s; want exit 0 and %+v", exit, out, want)
	}
	if len(*calls) != 2 || *spawns != 0 {
		t.Errorf("%d launchctl calls, want the 2 of the first start; %d direct spawns, want 0", len(*calls), *spawns)
	}
}

// Only characters the plist may hold. plutil accepts more than launchd's own
// reader, which needs cgo to call: what protects the values is the list of
// refused characters, see TestLaunchd_ValueXMLCannotHold.
func TestLaunchd_PlistRoundTrip(t *testing.T) {
	const odd = `/tmp/a & b/<c>/"d" 'e'/ü/<true></true>`
	data, err := launchdPlist("label", odd+"/opload", odd+"/agent.log", map[string]string{"PATH": odd, "HOME": odd + "\t\x7f"})
	if err != nil {
		t.Fatal(err)
	}
	// launchd's own parser is stricter than plutil and refuses <true></true>.
	if !bytes.Contains(data, []byte("<key>RunAtLoad</key><true/>")) {
		t.Errorf("RunAtLoad is not <true/> in %s", data) // only values of this test
	}
	path := filepath.Join(t.TempDir(), "p.plist")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	job := launchdReadPlist(t, path)
	if job.ProgramArguments[0] != odd+"/opload" || job.StandardOutPath != odd+"/agent.log" ||
		job.EnvironmentVariables["PATH"] != odd || job.EnvironmentVariables["HOME"] != odd+"\t\x7f" {
		t.Errorf("job = %+v", job) // only values of this test
	}
}

// The list decides what may be written to a file: spelled out here, so that a
// longer one is a decision.
func TestLaunchd_ClosedList(t *testing.T) {
	want := []string{
		"OPLOAD_CACHE_TTL", "OPLOAD_CLEAR_ON", "OPLOAD_AUDIT_LOG", "OPLOAD_RUNTIME_DIR",
		"OPLOAD_ACCOUNT", "OP_ACCOUNT", "HOME", "USER", "LOGNAME", "PATH", "TMPDIR",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	}
	got := slices.Clone(launchdEnvNames)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("closed list = %q, want %q", got, want)
	}
}

// The value of such a variable can end up in a file, so no secret may be in one:
// a shell that has it hands it to the agent it starts.
func TestLaunchd_NoSecretUnderANameOfTheList(t *testing.T) {
	for _, name := range launchdEnvNames {
		if !deniedEnvName(name) || !deniedEnvName(strings.ToLower(name)) {
			t.Errorf("a profile entry can export %s", name)
		}
	}
}

func TestLaunchd_ChoiceByVariable(t *testing.T) {
	old := agentEnvNames
	agentEnvNames = append(slices.Clone(old), "OP_ADDED_LATER")
	t.Cleanup(func() { agentEnvNames = old })

	ignored := []string{"PWD", "OPLOAD_OP_BIN"}
	direct := map[string]bool{}
	for _, name := range append(slices.Clone(agentEnvNames), "OPLOAD_ACCOUNT", "OPLOAD_OP_BIN", "OPLOAD_PROFILE") {
		t.Run(name, func(t *testing.T) {
			dir := launchdClosedEnv(t)
			canary := "/" + leakMarker
			t.Setenv(name, canary)
			spawns := 0
			oldSpawn := spawnAgentFn
			spawnAgentFn = func(startConfig) error { spawns++; return nil }
			t.Cleanup(func() { spawnAgentFn = oldSpawn })
			calls := launchdStub(t, func() error { return errors.New("exit status 5") }, nil)

			method, err := launchAgent(startConfig{}, dir)
			if err != nil || method != "direct" || spawns != 1 {
				t.Errorf("method %q, %v, %d spawns", method, err, spawns)
			}
			closed := slices.Contains(launchdEnvNames, name)
			if !closed && !slices.Contains(ignored, name) {
				direct[name] = true
				launchdWantNoCanary(t, dir)
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || len(*calls) != 0 {
					t.Errorf("directory holds %v (%v), %d launchctl calls; want nothing", entries, err, len(*calls))
				}
				return
			}
			launchdWantCalls(t, dir, *calls, "bootout", "bootstrap", "bootout")
			value, ok := launchdReadPlist(t, filepath.Join(dir, "agent.plist")).EnvironmentVariables[name]
			if ok != closed || (closed && value != canary) {
				t.Errorf("in the plist: %v, want %v", ok, closed)
			}
			if !closed {
				launchdWantNoCanary(t, dir)
			}
		})
	}
	for _, name := range []string{"OPLOAD_PROFILE", "OP_ADDED_LATER"} {
		if !direct[name] {
			t.Errorf("%s does not select the direct start", name)
		}
	}
}

// Shells often have these, and the agent has no use for them: they must not cost
// the prompt its name. The address of a proxy can hold a password.
func TestLaunchd_ProxyAndCertificatesAreLeftOut(t *testing.T) {
	dir := launchdClosedEnv(t)
	for _, name := range []string{"HTTPS_PROXY", "http_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Setenv(name, leakMarker)
	}
	spawns := stubSpawn(t)
	start := launchdDaemon(t)
	launchdStub(t, func() error { start(); return nil }, nil)
	if res, out, exit := agentStartRun(t); exit != 0 || res.Method != "launchd" {
		t.Errorf("exit %d, %s", exit, out)
	}
	if *spawns != 0 {
		t.Errorf("%d spawns, want 0", *spawns)
	}
	launchdWantNoCanary(t, dir)
}

// launchd would silently read another value than the one written.
func TestLaunchd_ValueXMLCannotHold(t *testing.T) {
	refused := []string{"\xff", "\uFFFE", "\uFFFF"}
	for c := byte(1); c < ' '; c++ { // the system allows no NUL in a variable or path
		if c != '\t' {
			refused = append(refused, string(rune(c)))
		}
	}
	for _, char := range refused {
		value := "/" + leakMarker + char + "b"
		for _, place := range []string{"variable", "runtime directory"} {
			t.Run(fmt.Sprintf("%+q in %s", char, place), func(t *testing.T) {
				dir := launchdClosedEnv(t)
				switch place {
				case "variable":
					t.Setenv("PATH", value)
				default:
					dir += value
					// APFS itself refuses some of these names.
					if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, syscall.EILSEQ) {
						t.Fatal(err)
					}
				}
				spawns := stubSpawn(t)
				calls := launchdStub(t, func() error { return nil }, nil)
				method, _ := launchAgent(startConfig{}, dir) //nolint:errcheck // the stub refuses the spawn
				if method != "direct" || *spawns != 1 || len(*calls) != 0 {
					t.Errorf("method %q, %d spawns, %d launchctl calls; want the direct start", method, *spawns, len(*calls))
				}
				if entries, err := os.ReadDir(dir); len(entries) != 0 || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
					t.Errorf("directory holds %v (%v), want nothing", entries, err)
				}
			})
		}
		if _, err := launchdPlist("label", value, "/log", nil); err == nil {
			t.Errorf("%+q accepted in the path of the binary", char)
		}
		if _, err := launchdPlist("label", "/opload", value, nil); err == nil {
			t.Errorf("%+q accepted in the path of the log", char)
		}
	}
}

func TestLaunchd_Program(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "program")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got, ok := launchdProgram(link); !ok || got != bin {
		t.Errorf("program of a link = %q, %v; want %q", got, ok, bin)
	}
	for _, path := range []string{"", "op", dir, plain, filepath.Join(dir, "absent")} {
		if got, ok := launchdProgram(path); ok {
			t.Errorf("%q accepted as %q", path, got)
		}
	}
}

func TestLaunchd_FallsBackToDirect(t *testing.T) {
	for name, bootstrapErr := range map[string]error{"no socket": nil, "bootstrap fails": errors.New("exit status 5")} {
		t.Run(name, func(t *testing.T) {
			dir := launchdClosedEnv(t)
			agentStartShorten(t, &launchdWait, 100*time.Millisecond)
			spawns := agentStartDaemons(t, nil)
			calls := launchdStub(t, func() error { return bootstrapErr }, nil)
			if res, out, exit := agentStartRun(t); exit != 0 || !res.OK || res.Method != "direct" {
				t.Errorf("exit %d, %s", exit, out)
			}
			launchdWantCalls(t, dir, *calls, "bootout", "bootstrap", "bootout")
			if n := spawns.Load(); n != 1 {
				t.Errorf("%d spawns, want 1", n)
			}
			launchdWantFallbackLine(t, dir)
		})
	}
}

// bootout only asks the job to end. An agent that finds the lock held exits, so
// the direct one must not be spawned before the job is gone.
func TestLaunchd_SlowJobHoldsLock(t *testing.T) {
	dir := launchdClosedEnv(t)
	agentStartShorten(t, &launchdWait, 100*time.Millisecond)
	spawns := agentStartDaemons(t, func() {
		f, err := lockWithin(filepath.Join(dir, agentLockName), 0)
		if err != nil {
			t.Errorf("spawned while the job holds the lock: %v", err)
			return
		}
		f.Close()
	})
	var job *os.File
	var released sync.WaitGroup
	launchdStub(t, func() error {
		job = agentStartHoldLock(t, dir, agentLockName)
		return nil
	}, func(int) {
		if job != nil {
			released.Go(func() { time.Sleep(300 * time.Millisecond); job.Close() })
		}
	})
	res, out, exit := agentStartRun(t)
	released.Wait()
	if exit != 0 || !res.OK || res.Method != "direct" {
		t.Errorf("exit %d, %s", exit, out)
	}
	if n := spawns.Load(); n != 1 {
		t.Errorf("%d spawns, want 1", n)
	}
	launchdWantFallbackLine(t, dir)
}

func TestLaunchd_JobNeverEnds(t *testing.T) {
	dir := launchdClosedEnv(t)
	agentStartShorten(t, &launchdWait, 100*time.Millisecond)
	agentStartShorten(t, &launchdLockWait, 200*time.Millisecond)
	spawns := stubSpawn(t)
	launchdStub(t, func() error { agentStartHoldLock(t, dir, agentLockName); return nil }, nil)
	begun := time.Now()
	agentStartWantFailure(t, dir, "start_failed", agentLockName)
	if d := time.Since(begun); d < 300*time.Millisecond || d > 5*time.Second {
		t.Errorf("took %v, want the bounds of 100ms and 200ms", d)
	}
	if *spawns != 0 {
		t.Errorf("%d spawns, want 0", *spawns)
	}
}

// A shell's own start takes no start lock and may win against the job.
func TestLaunchd_OtherAgentWins(t *testing.T) {
	launchdClosedEnv(t)
	spawns := stubSpawn(t)
	start := launchdDaemon(t)
	launchdStub(t, func() error {
		start()
		if _, err := awaitAgent(5 * time.Second); err != nil {
			t.Error(err)
		}
		return errors.New("exit status 5")
	}, nil)
	if res, out, exit := agentStartRun(t); exit != 0 || res.Method != "already_running" {
		t.Errorf("exit %d, %s", exit, out)
	}
	if *spawns != 0 {
		t.Errorf("%d spawns, want 0", *spawns)
	}
}

func launchdScript(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "script")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLaunchd_CommandIsBounded(t *testing.T) {
	agentStartShorten(t, &launchctlWait, 200*time.Millisecond)
	begun := time.Now()
	if err := runBounded(launchdScript(t, t.TempDir(), "exec sleep 20\n")); err == nil {
		t.Error("a command that hangs counts as a success")
	}
	if d := time.Since(begun); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

// What launchctl prints must not mix with the line of JSON, and what it leaves
// behind must not keep the pipes of the app open.
func TestLaunchd_NoisyLaunchctl(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "oplt") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "agent", "start", "--detached")
	cmd.Env = []string{
		"OPLOAD_TEST_HELPER=" + launchdHelperMode,
		"OPLOAD_RUNTIME_DIR=" + filepath.Join(dir, "rt"),
		"OPLOAD_TEST_NOISY=" + launchdScript(t, dir, "echo called >> '"+dir+"/calls'\necho noise\necho noise >&2\nsleep 4 &\nexit 5\n"),
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "cfg"),
		"HOME=" + dir,
		"PATH=/usr/bin:/bin",
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	begun := time.Now()
	err = cmd.Run() // returns once both pipes are closed
	if d := time.Since(begun); d > 3*time.Second {
		t.Errorf("the pipes stayed open for %v", d)
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != exitFailure {
		t.Errorf("exit: %v", err)
	}
	if res := agentStartDecode(t, stdout.String()); res.ErrorCode != "start_failed" || !strings.Contains(res.Error, "spawn refused") {
		t.Errorf("stdout = %s", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q", stderr.String())
	}
	if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || strings.Count(string(calls), "called") != 3 {
		t.Errorf("launchctl calls: %q, %v; want 3", calls, err)
	}
}

// TestLaunchdReal starts a real job in the user's own domain. Its label comes
// from a runtime directory of its own, so it cannot be the user's agent. It asks
// for no secret: the built binary would ask the real 1Password.
func TestLaunchdReal(t *testing.T) {
	if os.Getenv("OPLOAD_TEST_LAUNCHD") != "1" {
		t.Skip("set OPLOAD_TEST_LAUNCHD=1 to start a real launchd job")
	}
	dir, err := os.MkdirTemp("/tmp", "oplr") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	runDir := filepath.Join(dir, "rt")
	for _, name := range []string{"rt", "home", "tmp", "cfg"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "opload")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	env := []string{ // names of the closed list only
		"OPLOAD_RUNTIME_DIR=" + runDir,
		"OPLOAD_AUDIT_LOG=" + filepath.Join(dir, "audit"), "OPLOAD_CLEAR_ON=off",
		"HOME=" + filepath.Join(dir, "home"),
		"TMPDIR=" + filepath.Join(dir, "tmp"), "PATH=/usr/bin:/bin",
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "cfg"), "XDG_STATE_HOME=" + filepath.Join(dir, "state"),
	}
	opload := func(extra []string, args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(slices.Clone(env), extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	target := "gui/" + strconv.Itoa(os.Getuid()) + "/" + launchdJobLabel(runDir)
	var pids []int
	t.Cleanup(func() { // before the first bootstrap
		opload(nil, "agent", "stop") //nolint:errcheck // it may be stopped already
		if err := runBounded("/bin/launchctl", "bootout", target); err != nil {
			t.Errorf("bootout: %v", err)
		}
		if exec.Command("/bin/launchctl", "print", target).Run() == nil {
			t.Error("the label is still loaded")
		}
		for _, pid := range pids {
			launchdWaitGone(t, pid)
		}
		t.Logf("label %s booted out, agents %v gone", launchdJobLabel(runDir), pids)
	})

	for i := range 2 {
		out, err := opload(nil, "agent", "start", "--detached")
		if err != nil {
			t.Fatalf("start: %v, %s, log %q", err, out, launchdLog(t, runDir))
		}
		t.Logf("start %d: %s", i+1, strings.TrimSpace(out))
		res := agentStartDecode(t, out)
		pids = append(pids, res.PID)
		if !res.OK || res.Method != "launchd" {
			t.Fatalf("log %q", launchdLog(t, runDir))
		}
		if i == 1 {
			break
		}
		if out, err := opload(nil, "agent", "stop"); err != nil {
			t.Fatalf("stop: %v, %s", err, out)
		}
	}
	if pids[0] == pids[1] {
		t.Errorf("both starts gave pid %d", pids[0])
	}
	if info, err := os.Stat(filepath.Join(runDir, agentLogName)); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("agent log: %v, %v; want mode 0600", info, err)
	}
}

func launchdWaitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Errorf("agent %d still runs", pid)
			return
		}
	}
}

// Neither launchd nor the direct start gets a log that would block it.
func TestLaunchd_LogIsFIFO(t *testing.T) {
	dir := launchdClosedEnv(t)
	spawns := stubSpawn(t)
	calls := launchdStub(t, func() error { return nil }, nil)
	path := filepath.Join(dir, agentLogName)
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	withinASecond(t, path, func() {
		agentStartWantFailure(t, dir, "start_failed", "open agent log: "+path+" is not a regular file")
	})
	launchdWantCalls(t, dir, *calls, "bootout")
	if *spawns != 0 {
		t.Errorf("%d spawns, want 0", *spawns)
	}
}

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"opload/responsible"
)

// traceCaller is traceToken for a process known by its pid alone.
func traceCaller(pid int) callerInfo {
	links := walkParents(pid, readProc, responsible.PID)
	classifyLinks(links)
	return decideCaller(links, launchdLabel)
}

func init() { testHelperModes["who"] = callerTestWho }

// callerTestWho prints the label of its own process as actor|via|context|trace,
// to the file named in OPLOAD_TEST_WHO_OUT when set, else to stdout.
func callerTestWho() int {
	c := traceCaller(os.Getpid())
	line := strings.Join([]string{c.Actor, c.Via, c.Context, c.Trace}, "|") + "\n"
	if out := os.Getenv("OPLOAD_TEST_WHO_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(line), 0600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	fmt.Print(line)
	return 0
}

// callerTestStart starts a program that waits on its standard input, and
// returns once it runs under its own name.
func callerTestStart(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed", name)
	}
	cmd := exec.Command(path, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		callerTestEnd(t, cmd)
	})
	return cmd
}

// callerTestEnd kills a child and reaps it; one that has ended is no error.
func callerTestEnd(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("kill: %v", err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); err != nil && !errors.As(err, &exit) {
		t.Errorf("wait: %v", err)
	}
}

func callerTestWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// The parent dies between reading the client and reading the parent.
func TestCallerParentExitsMidWalk(t *testing.T) {
	parent := exec.Command("/bin/sh", "-c", "sleep 30 >/dev/null & echo $!; read x")
	stdin, err := parent.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	var client int
	if _, err := fmt.Fscan(stdout, &client); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if p, err := os.FindProcess(client); err == nil {
			p.Kill() //nolint:errcheck // the sleep may have ended
		}
	}()

	links := walkParents(client, func(pid int) (proc, error) {
		p, err := readProc(pid)
		if pid == client {
			callerTestEnd(t, parent)
		}
		return p, err
	}, responsible.PID)
	if len(links) == 0 || links[0].pid != client {
		t.Fatalf("walk did not start at the client: %d links", len(links))
	}
	for _, l := range links[1:] {
		if l.pid == parent.Process.Pid {
			t.Error("the dead parent is in the chain")
		}
	}
	classifyLinks(links)
	got := decideCaller(links, launchdLabel)
	if got.Trace == traceTraced || got.Actor == actorYou {
		t.Errorf("a chain with a dead parent gave %+v", got)
	}
}

// Everything above a daemon has ended. macOS still knows the process it belongs
// to, and the walk goes on there.
func TestCallerResumesAtTheResponsibleProcess(t *testing.T) {
	const claude, daemon, client, tmux = 50, 200, 300, 250
	process := func(pid, ppid, sid int, start int64, path string) proc {
		return proc{pid: pid, ppid: ppid, sid: sid, startUS: start, path: path, tty: noTTY}
	}
	start := []proc{
		{pid: 1, sid: 1, version: 7},
		{pid: claude, ppid: 1, sid: claude, startUS: 10, path: "/opt/claude", tty: noTTY, bornOf: 7},
		process(daemon, 1, 190, 20, "/opt/daemon"), // its session leader has ended too
		process(client, daemon, 190, 30, "/opt/opload"),
	}
	for _, tc := range []struct {
		name    string
		answer  int // of macOS, for the daemon
		replace proc
		want    []int
	}{
		{"alive", claude, proc{}, []int{client, daemon, claude, 1}},
		{"itself: the responsible one has ended", daemon, proc{}, []int{client, daemon}},
		{"no answer", -1, proc{}, []int{client, daemon}},
		{"launchd", 1, proc{}, []int{client, daemon}},
		{"ended since", 60, proc{}, []int{client, daemon}},
		{"the number belongs to a younger process", claude, process(claude, 1, claude, 25, "/opt/other"), []int{client, daemon}},
		// It outlives whoever started it, and says nothing about who uses it.
		{"a session server", claude, process(daemon, 1, daemon, 20, "/opt/tmux"), []int{client, daemon}},
		{"above a session server", claude, process(daemon, tmux, 190, 20, "/opt/bash"), []int{client, daemon, tmux}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			all := map[int]proc{tmux: process(tmux, 1, tmux, 15, "/opt/tmux")}
			for _, p := range append(slices.Clone(start), tc.replace) {
				all[p.pid] = p
			}
			links := walkParents(client, func(pid int) (proc, error) {
				if p, ok := all[pid]; ok && pid > 0 {
					return p, nil
				}
				return proc{}, errProcessGone
			}, func(pid int) int {
				if pid != daemon && pid != tmux {
					t.Errorf("asked for %d, whose parent is known", pid)
				}
				return tc.answer
			})
			var got []int
			for _, l := range links {
				got = append(got, l.pid)
				if want := l.pid == claude; want != (l.reached == reachedResponsible) {
					t.Errorf("%d was reached by %q", l.pid, l.reached)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCallerClientGone(t *testing.T) {
	want := callerInfo{Actor: actorUnknown, Trace: traceUntraceable}

	gone := exec.Command("/usr/bin/true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	if got := traceCaller(gone.Process.Pid); got != want {
		t.Errorf("client gone: %+v", got)
	}

	// A zombie: it has exited, and nobody has waited for it.
	zombie := exec.Command("/usr/bin/true")
	stdout, err := zombie.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := zombie.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, stdout); err != nil { // ends when it exits
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	got := traceCaller(zombie.Process.Pid)
	for got != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		got = traceCaller(zombie.Process.Pid)
	}
	if got != want {
		t.Errorf("zombie client: %+v", got)
	}
	if err := zombie.Wait(); err != nil {
		t.Error(err)
	}
}

// A self-updating tool: the executable is called 1.2.3 and is deleted while it
// runs.
func TestCallerDeletedVersionedBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sometool", "versions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "1.2.3")
	if out, err := exec.Command("/bin/cp", "/bin/cat", bin).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v: %s", err, out)
	}
	// A copied system binary does not run until it is signed again.
	if out, err := exec.Command("/usr/bin/codesign", "-s", "-", "-f", bin).CombinedOutput(); err != nil {
		t.Skipf("codesign: %v: %s", err, out)
	}
	cmd := callerTestStart(t, bin)
	name := func() string {
		p, err := readProc(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		links := []procLink{{pid: 999999}, {proc: p, reached: reachedParent}}
		classifyLinks(links)
		return links[1].name
	}
	if got := name(); got != "sometool" {
		t.Errorf("name = %q, want sometool", got)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if got := name(); got != "sometool" {
		t.Errorf("name after the file was deleted = %q, want sometool", got)
	}
}

func TestCallerScriptNeverLeaksArguments(t *testing.T) {
	dir := t.TempDir()
	py, sh := filepath.Join(dir, "s.py"), filepath.Join(dir, "s.sh")
	callerTestWrite(t, py, "input()")
	callerTestWrite(t, sh, "read x; true")
	for _, tc := range []struct {
		interpreter, want string
		argv              []string
	}{
		{"python", "s.py", []string{"python3", py, "--token", "hunter2"}},
		{"python", "s.py", []string{"python3", "-X", "utf8", "-u", py}},
		{"python", "", []string{"python3", "-c", "input('hunter2')", py}},
		{"python", "", []string{"python3", "-Bc", "input('hunter2')", py}},
		{"python", "", []string{"python3", "-m", "code"}},
		{"shell", "s.sh", []string{"bash", "-e", "-o", "pipefail", sh, "hunter2"}},
		{"shell", "", []string{"bash", "-ec", "read hunter2; true", sh}},
		{"shell", "", []string{"bash", "-s", sh, "hunter2"}},
		{"perl", "", []string{"perl", "-e", "my $s = 'hunter2'; <STDIN>", sh}},
	} {
		cmd := callerTestStart(t, tc.argv[0], tc.argv[1:]...)
		script, title := scriptOf(cmd.Process.Pid, tc.interpreter)
		if script != tc.want || title != "" {
			t.Errorf("%q: script %q, title %q, want script %q", tc.argv, script, title, tc.want)
		}
		if got := fmt.Sprintf("%+v", traceCaller(cmd.Process.Pid)); strings.Contains(got, "hunter2") {
			t.Errorf("%q: an argument leaked: %s", tc.argv, got)
		}
	}
}

// A relative script path belongs to the directory of the process that runs it.
func TestCallerRelativeScript(t *testing.T) {
	dir := t.TempDir()
	callerTestWrite(t, filepath.Join(dir, "rel.sh"), "read x; true")
	t.Chdir(dir)
	cmd := callerTestStart(t, "bash", "rel.sh")
	t.Chdir(t.TempDir()) // the file does not exist from here
	if script, _ := scriptOf(cmd.Process.Pid, shellOptions); script != "rel.sh" {
		t.Errorf("script = %q, want rel.sh", script)
	}
}

// Reads jobs that every login session has; launchctl prints one job in another
// form than the list that launchdLabel parses.
func TestCallerLaunchdLabel(t *testing.T) {
	if got := launchdLabel(1); got != "" {
		t.Errorf("label of launchd itself = %q, want none", got)
	}
	jobPID := regexp.MustCompile(`"PID" = (\d+);`)
	for _, job := range []string{"com.apple.Dock.agent", "com.apple.Finder", "com.apple.trustd.agent"} {
		out, err := exec.Command("/bin/launchctl", "list", job).Output()
		m := jobPID.FindSubmatch(out)
		if err != nil || m == nil {
			continue // not running in this session
		}
		pid, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		if got := launchdLabel(pid); got != job {
			t.Errorf("label of pid %d = %q, want %q", pid, got, job)
		}
		return
	}
	t.Skip("no known launchd job runs in this session")
}

// Interpreters with a secret in their arguments start the client themselves.
func TestCallerLabelNeverHoldsArguments(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Under another path: links with the client's own executable are skipped.
	who := filepath.Join(t.TempDir(), "who")
	if out, err := exec.Command("/bin/cp", exe, who).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v: %s", err, out)
	}
	script := filepath.Join(t.TempDir(), "release.sh")
	callerTestWrite(t, script, `"$WHO" "$@"; true`)
	for _, tc := range []struct {
		via  string
		argv []string
	}{
		{"release.sh", []string{"bash", script, "--token", "hunter2"}},
		{"perl", []string{"perl", "-e", `my $s = "hunter2"; system($ENV{WHO}, $s)`, "hunter2"}},
		{"python", []string{"python3", "-c", `s = "hunter2"; import os, subprocess; subprocess.run([os.environ["WHO"], s])`, "hunter2"}},
	} {
		path, err := exec.LookPath(tc.argv[0])
		if err != nil {
			t.Logf("%s is not installed", tc.argv[0])
			continue
		}
		cmd := exec.Command(path, tc.argv[1:]...)
		cmd.Env = append(os.Environ(), "OPLOAD_TEST_HELPER=who", "WHO="+who)
		out, err := cmd.Output()
		if err != nil {
			t.Errorf("%s: %v", tc.argv[0], err)
			continue
		}
		fields := strings.Split(strings.TrimSpace(string(out)), "|")
		if len(fields) != 4 {
			t.Errorf("%s: want actor|via|context|trace, got %q", tc.argv[0], out)
			continue
		}
		if strings.Contains(string(out), "hunter2") {
			t.Errorf("%s: an argument leaked: %q", tc.argv[0], out)
		}
		// The script is the actor instead when nothing else started the tests.
		if fields[1] != tc.via && fields[0] != tc.via {
			t.Errorf("%s: label %q does not name %q", tc.argv[0], out, tc.via)
		}
	}
}

func TestCallerNames(t *testing.T) {
	for in, want := range map[string]string{
		"/x/claude/versions/2.1.3": "claude",
		"/usr/bin/make":            "make",
		"/x/tool/1.2.3/bin/1.2.3":  "tool",
	} {
		if got := exeName(in); got != want {
			t.Errorf("exeName(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"/Applications/V S.app/Contents/Frameworks/V Helper.app/Contents/MacOS/V Helper": "/Applications/V S.app",
		"/Applications/Xcode.app/Contents/Developer/usr/bin/make":                        "",
	} {
		if got := appBundle(in); got != want {
			t.Errorf("appBundle(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Python": "python", "python3.14": "python", "perl5.34": "perl", "node": "node", "luatex": "", "make": "",
	} {
		if got := interpreterOf(in); got != want {
			t.Errorf("interpreterOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The app asks by itself only through its main executable, started by launchd.
func TestCallerAppAsClient(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Bundle.app")
	bin := filepath.Join(bundle, "Contents", "MacOS")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	callerTestWrite(t, filepath.Join(bundle, "Contents", "Info.plist"), `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>Main</string>
<key>CFBundleName</key><string>Opload</string>
</dict></plist>`)
	launchd := procLink{pid: 1, tty: noTTY, comm: "launchd", reached: reachedParent}
	shell := procLink{pid: 50, tty: noTTY, comm: "dash", reached: reachedParent}
	for _, tc := range []struct {
		exe   string
		above []procLink
		want  linkKind
	}{
		{"Main", []procLink{launchd}, linkApp},
		{"opload", []procLink{launchd}, linkClient},
		{"Main", []procLink{shell, launchd}, linkProgram},
	} {
		client := procLink{pid: 100, tty: noTTY, path: filepath.Join(bin, tc.exe), reached: reachedParent}
		links := append([]procLink{client}, tc.above...)
		classifyLinks(links)
		if links[0].kind != tc.want {
			t.Errorf("%s below %d links: kind %q, want %q", tc.exe, len(tc.above), links[0].kind, tc.want)
		}
		if tc.want == linkApp && links[0].name != "Opload" {
			t.Errorf("app name = %q, want Opload", links[0].name)
		}
	}
}

func TestCallerPeerOfUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "oplc") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	server, client := callerTestConn(t, "unix", filepath.Join(dir, "s"))

	got := tracePeer(server)
	if got.PID != os.Getpid() || got.PPID != os.Getppid() || got.Actor == "" {
		t.Errorf("peer = %+v, want pid %d, ppid %d and an actor", got, os.Getpid(), os.Getppid())
	}

	unixConn, ok := client.(*net.UnixConn)
	if !ok {
		t.Fatalf("client is a %T", client)
	}
	token, err := readPeerToken(unixConn)
	if err != nil {
		t.Fatal(err)
	}
	token[7]++ // the pid now belongs to another process
	if got := traceToken(token); got != (callerInfo{Trace: traceUntraceable}) {
		t.Errorf("another pidversion: %+v, want only untraceable", got)
	}
}

func TestCallerPeerThatIsNoUnixSocket(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	tcp, _ := callerTestConn(t, "tcp", "127.0.0.1:0")
	for name, conn := range map[string]net.Conn{"pipe": a, "tcp": tcp} {
		if got := tracePeer(conn); got != (callerInfo{Trace: traceUntraceable}) {
			t.Errorf("%s: %+v, want only untraceable", name, got)
		}
	}
}

// callerTestConn returns both ends of a connection of this process to itself.
func callerTestConn(t *testing.T, network, addr string) (server, client net.Conn) {
	t.Helper()
	l, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err = net.Dial(network, l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	server, err = l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return server, client
}

// A coding agent that runs on the same interpreter binary as the process it
// started, which opened the socket itself.
func TestCallerAgentOnTheSameInterpreter(t *testing.T) {
	dir := t.TempDir()
	agent, child := filepath.Join(dir, "codex"), filepath.Join(dir, "child.sh")
	callerTestWrite(t, agent, `/bin/bash "$1"; true`)
	callerTestWrite(t, child, "echo $$; read x; true")
	cmd := exec.Command("/bin/bash", agent, child)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer callerTestEnd(t, cmd)
	defer stdin.Close()
	var pid int
	if _, err := fmt.Fscan(stdout, &pid); err != nil {
		t.Fatal(err)
	}
	links := walkParents(pid, readProc, responsible.PID)
	if len(links) < 2 || links[1].pid != cmd.Process.Pid {
		t.Fatalf("the agent is not the parent: %d links", len(links))
	}
	links = links[:2] // the tests may run under an agent of their own
	classifyLinks(links)
	if got := decideCaller(links, launchdLabel); got.Actor != "codex" || got.Via != "child.sh" {
		t.Errorf("caller = %+v, want codex via child.sh", got)
	}
}

// Any program can sit in a bundle whose Info.plist is not a plain file.
func TestCallerAppNameNeverBlocks(t *testing.T) {
	for name, create := range map[string]func(path string) error{
		"FIFO":      func(path string) error { return syscall.Mkfifo(path, 0600) },
		"directory": func(path string) error { return os.Mkdir(path, 0700) },
		"too large": func(path string) error {
			return os.WriteFile(path, []byte("<dict><key>CFBundleName</key><string>Other</string>"+strings.Repeat(" ", 1<<20)+"</dict>"), 0600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			bundle := filepath.Join(t.TempDir(), "Bundle.app")
			if err := os.MkdirAll(filepath.Join(bundle, "Contents"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := create(filepath.Join(bundle, "Contents", "Info.plist")); err != nil {
				t.Fatal(err)
			}
			got := make(chan string, 1)
			go func() { got <- appName(bundle) }()
			select {
			case name := <-got:
				if name != "Bundle" {
					t.Errorf("name = %q, want Bundle", name)
				}
			case <-time.After(time.Second):
				t.Fatal("still waiting after a second")
			}
		})
	}
}

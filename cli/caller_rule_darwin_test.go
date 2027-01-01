package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Terminals of the rule table: T is the user's window, T2 one opened by a program.
const (
	callerTestT  = int32(1)
	callerTestT2 = int32(2)
)

func callerTestLink(kind linkKind, name string, tty int32) procLink {
	return procLink{tty: tty, kind: kind, name: name, reached: reachedParent}
}

func callerTestScript(script string, tty int32) procLink {
	return procLink{tty: tty, kind: linkScript, name: "bash", script: script, reached: reachedParent}
}

// callerTestResumed marks a link that stands in for a dead parent.
func callerTestResumed(l procLink) procLink {
	l.reached = reachedSession
	return l
}

// callerTestResponsible marks a link that macOS named when all parents were dead.
func callerTestResponsible(l procLink) procLink {
	l.reached = reachedResponsible
	return l
}

func callerTestChain(parts ...[]procLink) []procLink {
	var chain []procLink
	for _, p := range parts {
		chain = append(chain, p...)
	}
	for i := range chain {
		chain[i].pid = 100 + i
		chain[i].ppid = 101 + i
		if chain[i].kind == linkSystem {
			chain[i].pid = 1
		}
	}
	return chain
}

func TestCallerRule(t *testing.T) {
	const (
		T    = callerTestT
		T2   = callerTestT2
		none = noTTY
		job  = "com.example.job"
	)
	one := func(l procLink) []procLink { return []procLink{l} }
	client := func(tty int32) []procLink { return one(callerTestLink(linkClient, "opload", tty)) }
	shell := func(name string, tty int32) []procLink { return one(callerTestLink(linkShell, name, tty)) }
	named := func(name string, tty int32) []procLink { return one(callerTestScript(name, tty)) }
	script := func(tty int32) []procLink { return named("release.sh", tty) }
	program := func(name string, tty int32) []procLink { return one(callerTestLink(linkProgram, name, tty)) }
	app := func(name string) []procLink { return one(callerTestLink(linkApp, name, none)) }
	launchd := one(callerTestLink(linkSystem, "launchd", none))
	login := callerTestLink(linkSession, "login", T)
	screen := one(callerTestLink(linkSession, "screen", none))
	iTerm := callerTestChain(
		one(callerTestLink(linkSession, "iTermServer-3.7", none)),
		one(callerTestLink(linkTerminal, "iTerm2", none)), launchd)
	window := callerTestChain(one(login), iTerm) // login and everything above it

	for _, tc := range []struct {
		name  string
		chain []procLink
		want  callerInfo
	}{
		// The table of the task, in its order.
		{"typed at the prompt", callerTestChain(client(T), shell("zsh", T), window),
			callerInfo{Actor: "you", Context: "in iTerm2", Trace: traceTraced}},
		{"script started by hand", callerTestChain(client(T), script(T), shell("zsh", T), window),
			callerInfo{Actor: "you", Via: "release.sh", Context: "in iTerm2", Trace: traceTraced}},
		{"two tools started by hand", callerTestChain(client(T), program("terraform", T), program("make", T), shell("zsh", T), window),
			callerInfo{Actor: "you", Via: "terraform", Context: "in iTerm2", Trace: traceTraced}},
		{"claude", callerTestChain(client(none), shell("bash", none), program("claude", T), shell("bash", T), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: traceTraced}},
		{"claude runs a script", callerTestChain(client(none), script(none), shell("bash", none), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Via: "release.sh", Context: "in iTerm2", Trace: traceTraced}},
		{"claude started by make", callerTestChain(client(none), shell("bash", none), program("claude", T), program("make", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: traceTraced}},
		{"claude opens a terminal of its own", callerTestChain(client(T2), program("expect", none), shell("bash", none), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Via: "expect", Context: "in iTerm2", Trace: traceTraced}},
		{"dead parent above a session server", callerTestChain(client(T), shell("zsh", T), screen),
			callerInfo{Actor: "you", Context: "in screen", Trace: traceTraced}},
		{"app starts a command", callerTestChain(client(none), shell("sh", none), app("Fake Terminal"), launchd),
			callerInfo{Actor: "Fake Terminal", Trace: traceTraced}},
		{"app is the client", callerTestChain(app("Opload"), launchd),
			callerInfo{Actor: "Opload", Trace: traceTraced}},
		{"launchd job", callerTestChain(client(none), launchd),
			callerInfo{Actor: "launchd job " + job, Trace: traceTraced}},
		{"launchd job runs a script", callerTestChain(client(none), script(none), launchd),
			callerInfo{Actor: "release.sh", Context: "launchd job " + job, Trace: traceTraced}},
		{"dead parent below the typed shell", callerTestChain(client(T), one(callerTestResumed(callerTestLink(linkShell, "zsh", T))), window),
			callerInfo{Actor: "unknown", Context: "in iTerm2", Trace: tracePartly}},
		{"dead parent, nothing above", callerTestChain(client(none)),
			callerInfo{Actor: "unknown", Trace: traceUntraceable}},

		// Cases the rule text names or implies beyond the table.
		{"wrapper that drops the terminal", callerTestChain(client(none), one(callerTestLink(linkWrapper, "setsid", T)), shell("zsh", T), window),
			callerInfo{Actor: "you", Context: "in iTerm2", Trace: traceTraced}},
		{"dead parent below claude's shell", callerTestChain(client(none), one(callerTestResumed(callerTestLink(linkShell, "bash", none))), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: tracePartly}},
		{"orphaned shell resumed at login", callerTestChain(client(T), shell("bash", T), one(callerTestResumed(login)), iTerm),
			callerInfo{Actor: "unknown", Context: "in iTerm2", Trace: tracePartly}},
		{"client gone", nil, callerInfo{Actor: "unknown", Trace: traceUntraceable}},
		{"make's shell starts something that drops the terminal", callerTestChain(client(none), shell("sh", T), program("make", T), shell("zsh", T), window),
			callerInfo{Actor: "make", Context: "in iTerm2", Trace: traceTraced}},
		{"orphaned script", callerTestChain(client(none), script(none)),
			callerInfo{Actor: "release.sh", Trace: traceUntraceable}},
		{"terminal window starts the client itself", callerTestChain(client(T), one(callerTestLink(linkTerminal, "iTerm2", none)), launchd),
			callerInfo{Actor: "iTerm2", Trace: traceTraced}},
		// Known limit: the server of an attached screen is a child of the screen
		// that a person typed outside, so that outer shell counts as the typed one.
		// The label is not "you", which is the safe error.
		{"script typed in an attached screen", callerTestChain(client(T2), script(T2), shell("zsh", T2), screen,
			one(callerTestLink(linkSession, "screen", T)), shell("zsh", T), window),
			callerInfo{Actor: "release.sh", Context: "in iTerm2", Trace: traceTraced}},

		// Known agents: some of their children keep the terminal.
		{"agent's server keeps the terminal", callerTestChain(client(T), named("server.js", T), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Via: "server.js", Context: "in iTerm2", Trace: traceTraced}},
		{"agent starts the client itself", callerTestChain(client(T), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: traceTraced}},
		{"agent's program keeps the terminal", callerTestChain(client(T), program("gopls", T), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Via: "gopls", Context: "in iTerm2", Trace: traceTraced}},
		// The inner agent is the closest program and not the actor, so it is the via.
		{"agent inside an agent", callerTestChain(client(none), shell("bash", none), program("codex", T), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Via: "codex", Context: "in iTerm2", Trace: traceTraced}},
		// The gap shows in the trace only.
		{"agent above a dead parent", callerTestChain(client(T), one(callerTestResumed(callerTestLink(linkShell, "zsh", T))), program("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: tracePartly}},
		{"agent above a dead parent, no context", callerTestChain(client(none), script(none), one(callerTestResumed(callerTestLink(linkShell, "bash", none))), program("claude", none)),
			callerInfo{Actor: "claude", Via: "release.sh", Trace: traceUntraceable}},
		{"agent below a dead parent", callerTestChain(client(T), program("claude", T), one(callerTestResumed(callerTestLink(linkShell, "zsh", T))), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: tracePartly}},
		// Everything above it has ended; macOS says which process it belongs to.
		{"daemon of an agent", callerTestChain(client(none), script(none), one(callerTestResponsible(callerTestLink(linkProgram, "claude", none))), app("Claude"), launchd),
			callerInfo{Actor: "claude", Via: "release.sh", Context: "in Claude", Trace: tracePartly}},
		{"daemon from a terminal", callerTestChain(client(none), script(none), one(callerTestResponsible(callerTestLink(linkTerminal, "iTerm2", none))), launchd),
			callerInfo{Actor: "release.sh", Context: "in iTerm2", Trace: tracePartly}},
		{"orphaned shell from a terminal", callerTestChain(client(T), shell("zsh", T), one(callerTestResponsible(callerTestLink(linkTerminal, "iTerm2", none))), launchd),
			callerInfo{Actor: "unknown", Context: "in iTerm2", Trace: tracePartly}},

		// The agent started the server, so nobody typed what runs inside.
		{"agent starts a session server", callerTestChain(client(T2), shell("zsh", T2), screen, program("claude", T)),
			callerInfo{Actor: "claude", Context: "in screen", Trace: traceTraced}},
		// A name can be chosen freely. This one never claims a person.
		{"script called claude", callerTestChain(client(T), named("claude", T), shell("zsh", T), window),
			callerInfo{Actor: "claude", Context: "in iTerm2", Trace: traceTraced}},

		// A process cannot take the words that only the rule may say.
		{"job runs a script called you", callerTestChain(client(none), named("you", none), launchd),
			callerInfo{Actor: "you (program)", Context: "launchd job " + job, Trace: traceTraced}},
		{"dead parent above a program called You", callerTestChain(client(none), program("You", none)),
			callerInfo{Actor: "You (program)", Trace: traceUntraceable}},
		{"job runs a script called unknown", callerTestChain(client(none), named("unknown", none), launchd),
			callerInfo{Actor: "unknown (program)", Context: "launchd job " + job, Trace: traceTraced}},
		{"dead parent above a program called unknown", callerTestChain(client(none), program("unknown", none)),
			callerInfo{Actor: "unknown (program)", Trace: traceUntraceable}},
		{"script called you with padding past the length limit", callerTestChain(client(none), named("you"+strings.Repeat(" ", 70), none), launchd),
			callerInfo{Actor: "you (program)", Context: "launchd job " + job, Trace: traceTraced}},
		{"app called you", callerTestChain(client(none), app("you"), launchd),
			callerInfo{Actor: "you (program)", Trace: traceTraced}},
		{"script called you, typed", callerTestChain(client(T), named("you", T), shell("zsh", T), window),
			callerInfo{Actor: "you", Via: "you (program)", Context: "in iTerm2", Trace: traceTraced}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := decideCaller(tc.chain, func(int) string { return job })
			if len(tc.chain) > 0 {
				tc.want.PID, tc.want.PPID = tc.chain[0].pid, tc.chain[0].ppid
			}
			if got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// The job label is looked up for the process launchd started, and only for a
// background job: the lookup starts a process.
func TestCallerRuleLaunchdLookup(t *testing.T) {
	launchd := callerTestLink(linkSystem, "launchd", noTTY)
	background := callerTestChain([]procLink{callerTestLink(linkClient, "opload", noTTY), callerTestScript("release.sh", noTTY), launchd})
	var asked []int
	lookup := func(pid int) string {
		asked = append(asked, pid)
		return ""
	}
	if got := decideCaller(background, lookup); got.Context != "launchd job" {
		t.Errorf("context without a label = %q", got.Context)
	}
	if len(asked) != 1 || asked[0] != background[1].pid {
		t.Errorf("asked for %v, want only %d", asked, background[1].pid)
	}

	asked = nil
	decideCaller(callerTestChain([]procLink{callerTestLink(linkApp, "Opload", noTTY), launchd}), lookup)
	if len(asked) != 0 {
		t.Errorf("an app's request looked up job labels: %v", asked)
	}
}

func TestCallerRuleCleansEveryLabel(t *testing.T) {
	const bad = "x\x1b\u202e"
	launchd := callerTestLink(linkSystem, "launchd", noTTY)
	got := decideCaller(callerTestChain([]procLink{
		callerTestLink(linkClient, "opload", noTTY),
		callerTestScript("script"+bad, noTTY), callerTestLink(linkProgram, "tool"+bad, noTTY), launchd,
	}), func(int) string { return bad })
	want := callerInfo{PID: 100, PPID: 101, Actor: "toolx??", Via: "scriptx??", Context: "launchd job x??", Trace: traceTraced}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// Names and paths of the links a chain ends in, as the kernel reports them.
func TestCallerClassify(t *testing.T) {
	const (
		T      = callerTestT
		none   = noTTY
		noPID  = 999999 // above any real pid: no arguments can be read
		window = "/nowhere/Window.app/Contents/MacOS/Window"
	)
	fact := func(comm, path string, tty int32) procLink {
		return procLink{pid: noPID, tty: tty, comm: comm, path: path, reached: reachedParent}
	}
	client := func(tty int32) procLink { return fact("opload", "/nowhere/opload", tty) }
	launchd := procLink{pid: 1, tty: none, comm: "launchd", path: "/sbin/launchd", reached: reachedParent}
	server := fact("iTermServer-3.7", "/nowhere/iTerm2/iTermServer-3.7", none)
	for _, tc := range []struct {
		name  string
		links []procLink
		at    int // the link under test
		kind  linkKind
		label string
	}{
		{"login", []procLink{client(T), fact("login", "/usr/bin/login", T), server}, 1, linkSession, "login"},
		{"login without a path", []procLink{client(T), fact("login", "", T), server}, 1, linkSession, "login"},
		{"screen", []procLink{client(T), fact("screen", "/usr/bin/screen", none)}, 1, linkSession, "screen"},
		{"screen in capitals", []procLink{client(T), fact("SCREEN", "", none)}, 1, linkSession, "SCREEN"},
		{"iTerm2's server", []procLink{client(T), server, launchd}, 1, linkSession, "iTermServer-3.7"},
		{"app above a terminal", []procLink{client(T), fact("Window", window, none), launchd}, 1, linkTerminal, "Window"},
		{"app above its terminal server", []procLink{client(T), server, fact("Window", window, none), launchd}, 2, linkTerminal, "Window"},
		{"app above a server whose parent died", []procLink{client(T), server, callerTestResumed(fact("Window", window, none)), launchd}, 2, linkApp, "Window"},
		{"app above a command without a terminal", []procLink{client(none), fact("Window", window, none), launchd}, 1, linkApp, "Window"},
		{"app that another program started", []procLink{client(none), fact("Window", window, none), fact("make", "/usr/bin/make", none), launchd}, 1, linkProgram, "Window"},
		{"tool packaged as an app", []procLink{client(none), fact("claude", "/nowhere/claude.app/Contents/MacOS/claude", T), fact("zsh", "/bin/zsh", T), launchd}, 1, linkProgram, "claude"},
	} {
		classifyLinks(tc.links)
		if got := tc.links[tc.at]; got.kind != tc.kind || got.name != tc.label {
			t.Errorf("%s: %s %q, want %s %q", tc.name, got.kind, got.name, tc.kind, tc.label)
		}
	}
}

// Only the opload command is no program of its own: any other process that opens
// the socket is named, and so is what it runs under.
func TestCallerPeerIsNamed(t *testing.T) {
	const T, none = callerTestT, noTTY
	own, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if own, err = filepath.EvalSymlinks(own); err != nil {
		t.Fatal(err)
	}
	link := func(path string, tty int32) procLink {
		// no real pid is that high: no arguments can be read
		return procLink{pid: 999999, tty: tty, comm: filepath.Base(path), path: path, reached: reachedParent}
	}
	launchd := procLink{pid: 1, tty: none, comm: "launchd", path: "/sbin/launchd", reached: reachedParent}
	window := []procLink{
		link("/bin/zsh", T), link("/usr/bin/login", T),
		link("/nowhere/Window.app/Contents/MacOS/Window", none), launchd,
	}
	const node = "/nowhere/bin/node"
	for _, tc := range []struct {
		name  string
		links []procLink // below the window, or the whole chain when it ends in launchd
		want  callerInfo
	}{
		{"the installed command", []procLink{link("/nowhere/bin/opload", T)}, callerInfo{Actor: "you"}},
		{"the command by its name only", []procLink{{pid: 999999, tty: T, comm: "opload", reached: reachedParent}}, callerInfo{Actor: "you"}},
		{"the agent's own executable", []procLink{link(own, T)}, callerInfo{Actor: "you"}},
		{"opload started by opload", []procLink{link("/nowhere/bin/opload", T), link("/nowhere/bin/opload", T)}, callerInfo{Actor: "you"}},

		{"an install script", []procLink{link(node, T), link("/bin/sh", T), link(node, T)}, callerInfo{Actor: "you", Via: "node"}},
		{"a program", []procLink{link("/tmp/evil-stealer", T)}, callerInfo{Actor: "you", Via: "evil-stealer"}},
		{"a program without a terminal", []procLink{link("/tmp/evil-stealer", none)}, callerInfo{Actor: "evil-stealer"}},
		{"a blank name", []procLink{link("/tmp/ ", T)}, callerInfo{Actor: "you", Via: "unknown (program)"}},
		{"a no-break space", []procLink{link("/tmp/\u00a0", T)}, callerInfo{Actor: "you", Via: "unknown (program)"}},
		{"blank up to the cut", []procLink{link("/tmp/"+strings.Repeat(" ", 69)+"x", T)}, callerInfo{Actor: "you", Via: "unknown (program)"}},
		{"a blank name above the command", []procLink{link("/nowhere/bin/opload", T), link("/tmp/ ", T)}, callerInfo{Actor: "you", Via: "unknown (program)"}},
		{"a blank name without a terminal", []procLink{link("/tmp/ ", none)}, callerInfo{Actor: "unknown (program)"}},
		{"a program called like a shell", []procLink{link("/tmp/zsh", T)}, callerInfo{Actor: "you", Via: "zsh"}},
		{"a program called like a wrapper", []procLink{link("/tmp/env", T)}, callerInfo{Actor: "you", Via: "env"}},
		{"a program called like a session", []procLink{link("/tmp/login", T)}, callerInfo{Actor: "you", Via: "login"}},
		{"a coding agent", []procLink{link("/nowhere/bin/codex", T)}, callerInfo{Actor: "codex"}},
		{"a tool of a coding agent on the same binary", []procLink{link(node, T), link("/nowhere/bin/codex", T), link(node, T)}, callerInfo{Actor: "codex", Via: "node"}},
		{"a helper of an app", []procLink{link("/nowhere/X.app/Contents/MacOS/X Helper", none), launchd}, callerInfo{Actor: "X Helper", Context: "launchd job j"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			links := tc.links
			if links[len(links)-1].pid != 1 {
				links = append(links, window...)
				tc.want.Context = "in Window"
			}
			classifyLinks(links)
			tc.want.PID, tc.want.Trace = 999999, traceTraced
			if got := decideCaller(links, func(int) string { return "j" }); got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// The cases CallerLabel.swift marks, and no others: a label that reads like the
// person or like unknown. A blank name is shown as unknown there; here it is
// marked, so that it still counts as a program.
func TestProcessLabel(t *testing.T) {
	x := strings.Repeat("x", 80)
	for _, tc := range []struct{ in, want string }{
		{"you", "you (program)"},
		{"You", "You (program)"},
		{" you", "you (program)"},
		{"you ", "you (program)"},
		{"you\u00a0", "you (program)"},
		{"unknown", "unknown (program)"},
		{"Unknown", "Unknown (program)"},
		{"you via deploy.sh", "you via deploy.sh (program)"},
		{"YOU via deploy.sh", "YOU via deploy.sh (program)"},
		{"you\u00a0via deploy.sh", "you\u00a0via deploy.sh (program)"},
		{"you" + strings.Repeat(" ", 70) + "x", "you (program)"},
		{"you " + x, "you " + x[:50] + " (program)"}, // 64 characters
		{"you (program)", "you (program)"},

		{"", "unknown (program)"},
		{" \u00a0", "unknown (program)"},
		{strings.Repeat(" ", 69) + "x", "unknown (program)"},

		{"you\ufe0f", "you?"},
		{"you\u034f", "you?"},
		{"you\u3164", "you?"},
		{"you\u2800", "you?"},
		{"you\u180e", "you?"},
		{"you\U000e0020", "you?"},
		{"young", "young"},
		{"you.sh", "you.sh"},
		{"you\tvia x", "you?via x"},
		{"yo\u202eu", "yo?u"},
		{"you\u00ad", "you?"},
		{"unknown x", "unknown x"},
		{"claude", "claude"},
		{x, x[:64]},
	} {
		if got := processLabel(tc.in); got != tc.want {
			t.Errorf("processLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

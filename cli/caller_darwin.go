package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"opload/responsible"
)

type linkKind string

const (
	linkClient      linkKind = "client"
	linkShell       linkKind = "shell"
	linkWrapper     linkKind = "wrapper"
	linkScript      linkKind = "script"      // a shell or interpreter running a script file
	linkInterpreter linkKind = "interpreter" // inline code, a module, stdin or a prompt
	linkProgram     linkKind = "program"
	linkTerminal    linkKind = "terminal" // an app that owns the terminal below it
	linkApp         linkKind = "app"      // an app that started a process without a terminal
	linkSession     linkKind = "session"  // login, a tmux or screen server, sshd
	linkSystem      linkKind = "system"   // launchd
)

// reached says how a link was found from the one before it.
type reached string

const (
	reachedParent  reached = "parent"
	reachedSession reached = "session" // the parent is dead; its session leader stands in
	// The session leader is dead too; the process macOS holds responsible stands in.
	reachedResponsible reached = "responsible"
)

// procLink is one process between the client and launchd. A chain whose last
// link is not launchd ends at a dead parent.
type procLink struct {
	proc
	kind    linkKind
	name    string
	script  string
	reached reached
}

func (l procLink) label() string {
	if l.script != "" {
		return processLabel(l.script)
	}
	return processLabel(l.name)
}

const programMark = " (program)"

// processLabel cleans the name of a process and marks one that reads like a
// word only decideCaller may say, also as in "you via x", so that no file name
// can claim to be a person. CallerLabel.swift marks the same names. A blank name
// becomes a marked "unknown": an empty label would count as no program.
func processLabel(name string) string {
	// Trim after the cut to 64 characters, so that padding cannot push the
	// mark out of the label.
	if name = strings.TrimSpace(cleanLabel(name)); name == "" {
		name = actorUnknown
	}
	lower := strings.ToLower(name)
	afterYou, startsWithYou := strings.CutPrefix(lower, actorYou)
	next, _ := utf8.DecodeRuneInString(afterYou)
	claims := lower == actorYou || lower == actorUnknown || startsWithYou && unicode.IsSpace(next)
	if !claims || strings.HasSuffix(name, programMark) {
		return name
	}
	if runes := []rune(name); len(runes) > maxLabelLen-len(programMark) {
		name = strings.TrimSpace(string(runes[:maxLabelLen-len(programMark)]))
	}
	return name + programMark
}

// isServer: the link owns the terminal below it. Such a process normally
// detaches from whoever started it.
func (l procLink) isServer() bool {
	return l.kind == linkTerminal || (l.kind == linkSession && l.name != loginName)
}

func (l procLink) isProgram() bool {
	return l.kind == linkProgram || l.kind == linkScript || l.kind == linkInterpreter
}

// tracePeer says who is behind the peer of a unix socket. Call it before
// answering: the client is then still blocked, and so alive.
func tracePeer(conn net.Conn) callerInfo {
	if unixConn, ok := conn.(*net.UnixConn); ok {
		if token, err := readPeerToken(unixConn); err == nil {
			return traceToken(token)
		}
	}
	return callerInfo{Trace: traceUntraceable}
}

func traceToken(token peerToken) callerInfo {
	links := walkParents(token.pid(), readProc, responsible.PID)
	// Another pidversion: the peer is gone and its pid belongs to someone else.
	if len(links) == 0 || links[0].version != token.version() {
		return callerInfo{Trace: traceUntraceable}
	}
	classifyLinks(links)
	return decideCaller(links, launchdLabel)
}

const maxLinks = 64

// walkParents follows the parents of pid up to launchd, client first. Where a
// parent is dead it resumes at the session leader, or where that is dead too at the
// process that responsibleFor names, and stops if there is none.
func walkParents(pid int, read func(int) (proc, error), responsibleFor func(pid int) int) []procLink {
	p, err := read(pid)
	if err != nil {
		return nil
	}
	launchd, launchdErr := read(1)
	links := []procLink{{proc: p, reached: reachedParent}}
	inServer := ownsSessions(p)
	for p.pid > 1 && len(links) < maxLinks {
		next, how, ok := proc{}, reachedParent, false
		if p.ppid > 1 {
			// A parent that started after its child reused the number. Its
			// pidversion cannot tell: that also changes when the parent execs.
			next, err = read(p.ppid)
			ok = err == nil && next.startUS <= p.startUS
		} else if launchdErr == nil && p.bornOf == launchd.version {
			next, ok = launchd, true // started by launchd, not adopted by it
		}
		if !ok && p.sid > 1 && p.sid != p.pid {
			// Every member of a session descends from its leader, and a pid is
			// not reused while it is a session id.
			how = reachedSession
			next, err = read(p.sid)
			ok = err == nil && next.sid == next.pid && next.startUS <= p.startUS
		}
		// Not past a session server: it outlives whoever started it, and that says
		// nothing about who uses it now.
		if !ok && !inServer {
			if r := responsibleFor(p.pid); r > 1 && r != p.pid {
				how = reachedResponsible
				next, err = read(r)
				ok = err == nil && next.startUS < p.startUS
			}
		}
		if !ok {
			break
		}
		p = next
		links = append(links, procLink{proc: p, reached: how})
		inServer = inServer || ownsSessions(p)
	}
	return links
}

// ownsSessions reports a tmux, screen or similar server.
func ownsSessions(p proc) bool {
	name := p.comm
	if p.path != "" {
		name = exeName(p.path)
	}
	return name != loginName && isSessionName(name)
}

func isSessionName(name string) bool {
	return sessionNames[strings.ToLower(name)] || strings.HasPrefix(name, iTermServerPrefix)
}

// ownExecutable is the path of this program as the kernel reports it, or "".
var ownExecutable = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved
	}
	return exe
})

// isOpload reports whether a process runs opload: the agent's own executable, or
// one called opload, because the installed command and the one inside the menu
// bar app are different files.
func isOpload(name, path string) bool {
	return name == "opload" || path != "" && path == ownExecutable()
}

// classifyLinks fills in kind, name and script of every link. Only opload is the
// client; any other peer opened the socket itself and is named.
func classifyLinks(links []procLink) {
	for i := range links {
		l := &links[i]
		l.name = l.comm
		if l.path != "" {
			l.name = exeName(l.path)
		}
		name := strings.TrimPrefix(l.name, "-") // a login shell
		bundle := appBundle(l.path)
		switch interpreter := interpreterOf(name); {
		case l.pid == 1:
			l.kind = linkSystem
		case i == 0 && bundle != "" && startedByLaunchd(links) && isMainExecutable(bundle, l.path):
			l.kind, l.name = linkApp, appName(bundle)
		case isOpload(name, l.path) && (i == 0 || (l.path != "" && l.path == links[0].path)):
			l.kind = linkClient
		case shellNames[name]:
			l.kind = linkShell
			if l.script, _ = scriptOf(l.pid, shellOptions); l.script != "" {
				l.kind = linkScript
			}
		case interpreter != "": // before the bundle test: Homebrew's python is a Python.app
			l.kind, l.name = linkInterpreter, strings.ToLower(l.name)
			var title string
			if l.script, title = scriptOf(l.pid, interpreter); l.script != "" {
				l.kind = linkScript
			} else if title != "" {
				l.name = title
			}
		case wrapperNames[name]:
			l.kind = linkWrapper
		case isSessionName(name):
			l.kind = linkSession
		case i > 0 && bundle != "" && l.tty == noTTY && topOfApp(links, i):
			// The same app has two roles: with a terminal below it, it is a
			// terminal window; without one, the app itself started the command.
			l.kind, l.name = linkApp, appName(bundle)
			below := links[i-1] //nolint:gosec // G602 false positive: i > 0
			if below.tty != noTTY || (below.isServer() && l.reached == reachedParent) {
				l.kind = linkTerminal
			}
		default:
			l.kind = linkProgram
		}
		if i == 0 && (l.kind == linkShell || l.kind == linkWrapper || l.kind == linkSession) {
			l.kind = linkProgram // it is the peer, so not just something in between
		}
	}
}

func startedByLaunchd(links []procLink) bool {
	return len(links) > 1 && links[1].pid == 1
}

// topOfApp: only links of the same bundle lie between links[i] and launchd. This
// separates an app from a command-line tool packaged as one, which is how
// Claude Code ships (claude.app/Contents/MacOS/claude).
func topOfApp(links []procLink, i int) bool {
	bundle := appBundle(links[i].path)
	for _, l := range links[i+1:] {
		if l.pid == 1 {
			return true
		}
		if appBundle(l.path) != bundle {
			return false
		}
	}
	return false
}

const (
	actorYou     = "you"
	actorUnknown = "unknown"
)

// decideCaller names who started the work that led to links[0]. launchdLabel is
// asked for the job label of a background process only.
func decideCaller(links []procLink, launchdLabel func(pid int) string) callerInfo {
	if len(links) == 0 {
		return callerInfo{Actor: actorUnknown, Trace: traceUntraceable}
	}
	info := callerInfo{PID: links[0].pid, PPID: links[0].ppid, Trace: traceTraced}
	where, app := surroundings(links)
	job := ""
	if n := len(links); where == "" && n > 1 && links[n-1].kind == linkSystem {
		job = strings.TrimSpace("launchd job " + launchdLabel(links[n-2].pid))
		where = job
	}

	closest, furthest := "", ""
	for _, l := range links {
		if l.isProgram() {
			if closest == "" {
				closest = l.label()
			}
			furthest = l.label()
		}
	}

	typed := typedShell(links)
	gap := unexplainedGap(links)
	if gap {
		info.Trace = tracePartly
	}
	if typed > 0 { // only a gap below the shell hides who used it
		gap = resumedWithin(links[1 : typed+1])
	}

	if gap {
		info.Trace = tracePartly
		if where == "" {
			info.Trace = traceUntraceable
		}
	}

	agent := outermostAgent(links)
	switch {
	case agent != "": // before "you": some children of an agent keep its terminal
		info.Actor = agent
	case gap: // never "you": the dead process may have been a program
		info.Actor = furthest
		if furthest == "" {
			info.Actor = actorUnknown
		}
	case typed > 0 && (links[0].tty == links[typed].tty || furthest == ""):
		info.Actor = actorYou
	case typed > 0:
		info.Actor = furthest
		if l := detachingProgram(links[:typed+1]); l != "" {
			info.Actor = l
		}
	case furthest != "":
		info.Actor = furthest
	case app != "":
		info.Actor, where = processLabel(app), ""
	case job != "":
		info.Actor, where = job, ""
	default:
		info.Actor, info.Trace = actorUnknown, traceUntraceable
	}

	if closest != info.Actor {
		info.Via = cleanLabel(closest)
	}
	info.Actor, info.Context = cleanLabel(info.Actor), cleanLabel(where)
	return info
}

// outermostAgent returns the label of the furthest known agent below the
// terminal window, app or launchd, or "". It looks past a dead parent, because a
// process descends from its session leader and belongs to the responsible process
// that it inherited, and past a session server, because
// one that still has an agent above it was started by that agent.
func outermostAgent(links []procLink) string {
	agent := ""
	for _, l := range links {
		if l.kind == linkTerminal || l.kind == linkApp || l.kind == linkSystem {
			break
		}
		if l.isProgram() && knownAgents[l.label()] {
			agent = l.label()
		}
	}
	return agent
}

// typedShell returns the index of the shell a person types into: the outermost
// one that has a terminal, runs no script, and was started directly by a
// terminal or session. It returns -1 if there is none.
func typedShell(links []procLink) int {
	for i := len(links) - 2; i > 0; i-- {
		outer := links[i+1]
		if links[i].kind == linkShell && links[i].tty != noTTY && outer.reached == reachedParent &&
			(outer.kind == linkSession || outer.kind == linkTerminal) {
			return i
		}
	}
	return -1
}

// detachingProgram returns the furthest program that does not share the typed
// shell's terminal (the last link's) with what it started: it runs commands by
// itself. A tool like make passes the terminal on.
func detachingProgram(links []procLink) string {
	tty := links[len(links)-1].tty
	for i := len(links) - 2; i > 0; i-- {
		if links[i].isProgram() && links[i-1].tty != tty {
			return links[i].label()
		}
	}
	return ""
}

func resumedWithin(links []procLink) bool {
	for _, l := range links {
		if l.reached != reachedParent {
			return true
		}
	}
	return false
}

// unexplainedGap reports a dead parent, unless a terminal or session server lies
// below it: a server normally outlives whoever started it.
func unexplainedGap(links []procLink) bool {
	for _, l := range links {
		if l.reached != reachedParent {
			return true
		}
		if l.isServer() {
			return false
		}
	}
	return links[len(links)-1].kind != linkSystem
}

// surroundings returns the terminal, session or app the chain runs in as a
// phrase, and the name of the app at its top. Both can be "".
func surroundings(links []procLink) (where, app string) {
	terminal, session := "", ""
	for _, l := range links {
		switch {
		case l.kind == linkTerminal:
			terminal, app = l.name, l.name
		case l.kind == linkApp:
			app = l.name
		case l.kind != linkSession || l.name == loginName:
		case strings.HasPrefix(l.name, iTermServerPrefix):
			session = "iTerm2" // the server stays when iTerm2 crashed or was updated
		default:
			session = strings.ToLower(l.name)
		}
	}
	switch {
	case terminal != "":
		where = "in " + terminal
	case strings.HasPrefix(session, "sshd"):
		where = "over ssh"
	case session != "":
		where = "in " + session
	case app != "":
		where = "in " + app
	}
	return where, app
}

// launchdLabel maps a pid to the label of its launchd job, or "". The label is
// also in the job's environment, which is never read here.
func launchdLabel(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/launchctl", "list").Output()
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == strconv.Itoa(pid) {
			return f[2]
		}
	}
	return ""
}

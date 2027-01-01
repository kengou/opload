// launch_darwin.go — starting the agent for `agent start --detached` through
// launchd. macOS holds an agent that a program spawned responsible to that
// program, and 1Password then asks for approval in the program's name. A job of
// launchd is responsible for itself, so the prompt names opload.
//
// The environment of a job is a file, and `launchctl print` lists it. Only names
// from a closed list go there; an environment that needs more takes the direct
// start.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	startMethodLaunchd = "launchd" // the agent runs as a launchd job
	launchdPlistName   = "agent.plist"
	keyRuntimeDir      = "OPLOAD_RUNTIME_DIR"
)

// Bounds of a start through launchd, variables so tests can shorten them. They
// are part of the 60 s the app gives the command; see startLockWait.
var (
	launchctlWait   = 3 * time.Second // for one launchctl call
	launchdWait     = 3 * time.Second // for the job's agent to answer
	launchdLockWait = 5 * time.Second // for a job that was booted out to end
)

var (
	// launchdEnvNames are the only variables that may be in the plist. None of
	// them holds a credential, and none that may hold one belongs here.
	launchdEnvNames = []string{
		keyCacheTTL, keyClearOn, "OPLOAD_AUDIT_LOG", keyRuntimeDir,
		keyAccount, envAccount,
		"HOME", "USER", "LOGNAME", "PATH", "TMPDIR",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	}
	// launchdIgnoredNames mean nothing to a job on macOS and are left out.
	launchdIgnoredNames = []string{"PWD", "OPLOAD_OP_BIN"} // a shell may still export the latter
)

// runLaunchctl is a package var so tests never reach the real launchd.
var runLaunchctl = func(args ...string) error { return runBounded("/bin/launchctl", args...) }

// runBounded runs a command to its end, for at most launchctlWait. The command
// gets /dev/null for all three streams: stdout of this process carries one line
// of JSON, and nothing may keep its pipes open.
func runBounded(path string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), launchctlWait)
	defer cancel()
	return exec.CommandContext(ctx, path, args...).Run()
}

// launchAgent starts the agent and returns how. The caller holds start.lock and
// has found agent.lock free. When launchd does not bring an agent up, the job is
// removed and the agent spawned directly.
func launchAgent(cfg startConfig, dir string) (method string, err error) {
	plist, ok := launchdJob(dir)
	if !ok {
		return startMethodDirect, spawnAgentFn(cfg)
	}
	if startLaunchdJob(dir, plist) == nil {
		return startMethodLaunchd, nil
	}

	bootoutLaunchdJob(dir)
	// bootout only asks the job to end, and an agent that finds the lock held
	// exits at once.
	running, err := waitAgentLockFree(dir, launchdLockWait)
	if err != nil {
		return "", fmt.Errorf("the agent that launchd started has not ended: %w", err)
	}
	if running != nil {
		return startMethodRunning, nil
	}
	if err := logLaunchdFallback(dir); err != nil {
		return "", err
	}
	return startMethodDirect, spawnAgentFn(cfg)
}

// launchdJob returns the plist of the job, or false when the agent has
// to be started directly.
func launchdJob(dir string) ([]byte, bool) {
	env, ok := launchdEnv(dir)
	if !ok {
		return nil, false
	}
	self, err := os.Executable()
	if err != nil {
		return nil, false
	}
	program, ok := launchdProgram(self)
	if !ok {
		return nil, false
	}
	plist, err := launchdPlist(launchdJobLabel(dir), program, filepath.Join(dir, agentLogName), env)
	return plist, err == nil
}

// launchdEnv returns the variables of the job, or false when this process has
// one that an agent may have and that must not go into a file. That is decided
// from the agent's own list, so a name added there is never lost silently.
func launchdEnv(dir string) (map[string]string, bool) {
	env := make(map[string]string)
	for _, kv := range agentEnv(os.Environ()) {
		name, value, _ := strings.Cut(kv, "=")
		switch {
		case value == "" || slices.Contains(launchdIgnoredNames, name):
		case slices.Contains(launchdEnvNames, name):
			env[name] = value
		default:
			return nil, false
		}
	}
	env[keyRuntimeDir] = dir
	return env, true
}

// launchdProgram resolves the path of the binary the job runs. launchd needs an
// absolute path of an executable file.
func launchdProgram(path string) (string, bool) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(path) {
		return "", false
	}
	info, err := os.Stat(path)
	return path, err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

// launchdJobLabel names the job of the agent in dir. Agents in different
// runtime directories must not evict each other.
func launchdJobLabel(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return "com.opload.agent." + hex.EncodeToString(sum[:6])
}

func launchdDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

// startLaunchdJob replaces the job of dir and waits until its agent answers. A
// label stays known after its agent has stopped, with the old binary and
// environment, and cannot be bootstrapped again: hence always a bootout first.
func startLaunchdJob(dir string, plist []byte) error {
	// launchd would create the log readable for everyone.
	log, err := openAgentLog(dir)
	if err != nil {
		return err
	}
	log.Close()
	path := filepath.Join(dir, launchdPlistName)
	if err := writeFileAtomic(path, plist, 0600); err != nil {
		return err
	}
	bootoutLaunchdJob(dir)
	if err := runLaunchctl("bootstrap", launchdDomain(), path); err != nil {
		return err
	}
	_, err = awaitAgent(launchdWait)
	return err
}

// bootoutLaunchdJob removes the job of dir. It fails when there is none, and
// whether an agent is left is for agent.lock to say, not for launchctl.
func bootoutLaunchdJob(dir string) {
	runLaunchctl("bootout", launchdDomain()+"/"+launchdJobLabel(dir)) //nolint:errcheck // see above
}

func logLaunchdFallback(dir string) error {
	log, err := openAgentLog(dir)
	if err != nil {
		return fmt.Errorf("open agent log: %w", err)
	}
	defer log.Close()
	_, err = fmt.Fprintln(log, "warn: launchd did not bring the agent up; using the direct start")
	return err
}

// launchdPlist is the job description. There is no KeepAlive: it would undo
// `opload agent stop`.
func launchdPlist(label, program, logPath string, env map[string]string) ([]byte, error) {
	var vars plistDict
	for _, name := range slices.Sorted(maps.Keys(env)) {
		vars = append(vars, plistEntry{name, env[name]})
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	err := xml.NewEncoder(&buf).Encode(struct {
		XMLName xml.Name  `xml:"plist"`
		Version string    `xml:"version,attr"`
		Dict    plistDict `xml:"dict"`
	}{Version: "1.0", Dict: plistDict{
		{"Label", label},
		{"ProgramArguments", []string{program, cmdAgent, "run"}},
		{"EnvironmentVariables", vars},
		{"RunAtLoad", true},
		{"WorkingDirectory", "/"},
		{"StandardOutPath", logPath},
		{"StandardErrorPath", logPath},
	}})
	// encoding/xml has no short form for an empty element, and launchd's parser
	// takes no other for a true. Text cannot match: its < is escaped.
	return bytes.ReplaceAll(buf.Bytes(), []byte("<true></true>"), []byte("<true/>")), err
}

// plistDict is a <dict> in its written order. Values are a string, a true, a
// []string or a plistDict.
type (
	plistDict  []plistEntry
	plistEntry struct {
		key   string
		value any
	}
)

var errPlistText = errors.New("text that a plist cannot hold for launchd")

func (d plistDict) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	if err := e.EncodeToken(start); err != nil {
		return err
	}
	for _, entry := range d {
		if err := encodePlistText(e, "key", entry.key); err != nil {
			return err
		}
		var err error
		switch v := entry.value.(type) {
		case string:
			err = encodePlistText(e, "string", v)
		case []string:
			err = encodePlistArray(e, v)
		case plistDict:
			err = e.EncodeElement(v, plistElement("dict"))
		case bool:
			err = encodePlistText(e, strconv.FormatBool(v), "")
		default:
			err = fmt.Errorf("plist: no form for a %T", v)
		}
		if err != nil {
			return err
		}
	}
	return e.EncodeToken(start.End())
}

func plistElement(name string) xml.StartElement {
	return xml.StartElement{Name: xml.Name{Local: name}}
}

func encodePlistArray(e *xml.Encoder, items []string) error {
	start := plistElement("array")
	if err := e.EncodeToken(start); err != nil {
		return err
	}
	for _, item := range items {
		if err := encodePlistText(e, "string", item); err != nil {
			return err
		}
	}
	return e.EncodeToken(start.End())
}

// encodePlistText refuses text that the job would get changed, which selects the
// direct start. Refused are invalid UTF-8, U+FFFE, U+FFFF and every control
// character below the space except the tab. encoding/xml writes U+FFFD for all
// of these but the newline and the carriage return. Those two it writes as
// character references, and launchd's reader (libxpc) ends the text at the one
// and turns the other into another character; plutil reads both correctly. That
// reader was compared on macOS 27 with the text written: it keeps the tab, DEL,
// the C1 controls, markup characters and other Unicode.
func encodePlistText(e *xml.Encoder, element, text string) error {
	if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool {
		return r < ' ' && r != '\t' || r == '\uFFFE' || r == '\uFFFF'
	}) {
		return errPlistText
	}
	return e.EncodeElement(text, plistElement(element))
}

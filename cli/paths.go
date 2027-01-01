// paths.go — where opload keeps its own files. The rules live here once; the
// menu bar app asks `opload paths --json` for the result.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// resolvedPaths is the output of `opload paths --json`. The app decodes it:
// every field is always present.
type resolvedPaths struct {
	RuntimeDir string `json:"runtime_dir"`
	Socket     string `json:"socket"`
	AgentLog   string `json:"agent_log"`
	Profile    string `json:"profile"`
	Settings   string `json:"settings"`
	AuditDir   string `json:"audit_dir"`
}

// xdgDirNames are the XDG directory variables opload reads.
var xdgDirNames = []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"}

// envTmpDir names the variable the default runtime directory hangs on.
const envTmpDir = "TMPDIR"

// pathEnvNames are the variables that move opload's files. `doctor` lists them,
// and so does docs/reference.md under "Settings" and "Files".
var pathEnvNames = []string{"OPLOAD_RUNTIME_DIR", "OPLOAD_PROFILE", "OPLOAD_AUDIT_LOG",
	"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", envTmpDir}

// xdgDir returns the XDG directory variable name, or "" when it is unset or
// relative: by the XDG specification a relative path is invalid. Every read of
// one goes through here, so the client, the agent and `doctor` agree.
func xdgDir(getenv func(string) string, name string) string {
	if v := getenv(name); filepath.IsAbs(v) {
		return v
	}
	return ""
}

// resolvePaths returns the locations a process with the environment getenv
// uses, all absolute, and touches nothing on disk. The home directory is always
// this process's.
func resolvePaths(getenv func(string) string) (resolvedPaths, error) {
	dir := runtimeDirPath(getenv)
	if !filepath.IsAbs(dir) {
		return resolvedPaths{}, errRelativeRuntimeDir(dir)
	}
	profile, err := profilePathFrom(getenv)
	if err != nil {
		return resolvedPaths{}, err
	}
	settings, err := settingsPathFrom(getenv)
	if err != nil {
		return resolvedPaths{}, err
	}
	audit, err := auditLogDirFrom(getenv)
	if err != nil {
		return resolvedPaths{}, err
	}
	// A relative file is one in the working directory, as the client passes it
	// to the agent.
	for _, p := range []*string{&dir, &profile, &settings, &audit} {
		if *p, err = filepath.Abs(*p); err != nil {
			return resolvedPaths{}, err
		}
	}
	return resolvedPaths{
		RuntimeDir: dir,
		Socket:     filepath.Join(dir, agentSockName),
		AgentLog:   filepath.Join(dir, agentLogName),
		Profile:    profile,
		Settings:   settings,
		AuditDir:   audit,
	}, nil
}

// defaultGetenv is the environment of a program that no shell started, as far
// as the locations go: tmpdir as TMPDIR and none of the variables that move a
// file.
func defaultGetenv(tmpdir string) func(string) string {
	return func(name string) string {
		switch {
		case name == envTmpDir:
			return tmpdir
		case slices.Contains(pathEnvNames, name):
			return ""
		}
		return os.Getenv(name)
	}
}

// userTempDir returns the TMPDIR macOS gives the user's programs, whatever this
// shell has made of it. It is a variable so tests can stub it.
var userTempDir = func() (string, error) {
	out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return "", fmt.Errorf("getconf DARWIN_USER_TEMP_DIR: %w", err)
	}
	dir := strings.TrimRight(string(out), "\n")
	if dir == "" {
		return "", errors.New("getconf DARWIN_USER_TEMP_DIR: no output")
	}
	return dir, nil
}

const pathsUsage = `opload paths --json — print where the agent and its files are

Prints one JSON object: runtime_dir, socket, agent_log, profile, settings and
audit_dir, as this environment resolves them. Creates nothing.

Flags:
`

func runPaths(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("paths", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON (required)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), pathsUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return silentError{exit: exitHelp}
		}
		return silentError{exit: exitUsage}
	}
	if !*asJSON || fs.NArg() > 0 {
		fs.Usage()
		return silentError{exit: exitUsage}
	}
	paths, err := resolvePaths(os.Getenv)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(paths)
}

// runtimeDir returns the per-user directory holding the agent socket, lock,
// and log: $OPLOAD_RUNTIME_DIR, else $XDG_RUNTIME_DIR/opload (Linux), else
// <tmp>/opload-<uid>. A missing directory is created 0700; an existing one is
// verified to be a directory owned by the current user with no group/other
// access (and is never chmod'ed), so socket reachability is gated the same way
// ssh-agent's is.
func runtimeDir() (string, error) {
	dir := runtimeDirPath(os.Getenv)
	// Refuse before creating anything.
	if !filepath.IsAbs(dir) {
		return "", errRelativeRuntimeDir(dir)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("create runtime dir: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("stat runtime dir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("runtime dir %s is not a directory", dir)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return "", fmt.Errorf("runtime dir %s is owned by uid %d, not you (uid %d)", dir, stat.Uid, os.Getuid())
	}
	// Never repair a loose directory: it may be one the user shares, and
	// someone else could have planted its contents. Say how to fix it instead.
	if perm := info.Mode().Perm(); perm&0077 != 0 {
		return "", fmt.Errorf("runtime dir %s has mode %o, so other users could reach the agent socket; "+
			"if you trust its contents, fix it with: chmod 700 %s", dir, perm, dir)
	}
	return dir, nil
}

// runtimeDirPath is the rule of runtimeDir. TMPDIR is read with the fallback of
// os.TempDir.
func runtimeDirPath(getenv func(string) string) string {
	if dir := getenv("OPLOAD_RUNTIME_DIR"); dir != "" {
		return dir
	}
	if d := xdgDir(getenv, "XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "opload")
	}
	tmp := getenv(envTmpDir)
	if tmp == "" {
		tmp = "/tmp"
	}
	return filepath.Join(tmp, fmt.Sprintf("opload-%d", os.Getuid()))
}

// errRelativeRuntimeDir: the agent runs from "/", so a relative path would
// resolve there, not in the shell that set it.
func errRelativeRuntimeDir(dir string) error {
	return fmt.Errorf("runtime dir %q is not an absolute path — set OPLOAD_RUNTIME_DIR to an absolute path", dir)
}

// auditLogDir is $OPLOAD_AUDIT_LOG, else $XDG_STATE_HOME/opload, else
// ~/.local/state/opload. Not a cache directory: what is in one may be deleted at
// any time, and nothing brings a log back.
func auditLogDir() (string, error) {
	return auditLogDirFrom(os.Getenv)
}

func auditLogDirFrom(getenv func(string) string) (string, error) {
	if d := getenv("OPLOAD_AUDIT_LOG"); d != "" {
		return d, nil
	}
	if d := xdgDir(getenv, "XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "opload"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("audit log dir: %w", err)
	}
	return filepath.Join(home, ".local", "state", "opload"), nil
}

// agentclient.go — client side of the agent protocol: connect to the socket,
// transparently spawning the agent when it isn't running, send one JSON
// request line, read one response line.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// errAgentNotRunning is returned by no-spawn calls (status/stop) when nothing
// listens on the socket.
var errAgentNotRunning = errors.New("opload agent is not running")

// agentNotRunning reports whether a dial error means no agent is listening:
// the socket file is absent (ENOENT) or nothing accepts on it (ECONNREFUSED).
// Anything else (EACCES, an unusable runtime dir, a too-long socket path) may
// hide a live agent and is reported as-is.
func agentNotRunning(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

// agentSpawnWait bounds how long a client waits for a just-spawned agent's
// socket to appear. Startup is fast (nothing asks 1Password until a resolve), so
// this is generous; a variable so tests can shorten it.
var agentSpawnWait = 5 * time.Second

// dialAgent is a package var so tests can point clients at an in-process server.
var dialAgent = defaultDialAgent

func defaultDialAgent() (net.Conn, error) {
	sock, err := agentSocketPath()
	if err != nil {
		return nil, err
	}
	return net.DialTimeout("unix", sock, time.Second)
}

// spawnAgentFn is a package var so tests never re-execute the test binary.
var spawnAgentFn = spawnAgent

// spawnAgent starts `opload agent run` as a detached session leader with its
// output appended to the agent log. The child re-checks the single-instance
// flock, so concurrent spawns from several shells are harmless.
func spawnAgent(startConfig) error {
	dir, err := runtimeDir()
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate own binary: %w", err)
	}
	logFile, err := openAgentLog(dir)
	if err != nil {
		return fmt.Errorf("open agent log: %w", err)
	}
	defer logFile.Close()

	cmd := newAgentCmd(self, logFile)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn agent: %w", err)
	}
	// Reap the child when it exits (e.g. lost the single-instance race)
	// without ever blocking this process.
	go cmd.Wait() //nolint:errcheck // detached daemon; exit status is uninteresting
	return nil
}

// openAgentLog opens the agent log in dir for appending; a new one is private.
func openAgentLog(dir string) (*os.File, error) {
	f, _, err := openRegularFile(filepath.Join(dir, agentLogName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	// The agent inherits it as stdout and stderr, which should block.
	if err := syscall.SetNonblock(int(f.Fd()), false); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// newAgentCmd builds (without starting) the command that runs the agent. It
// runs from "/": the agent lives as long as the user's session and must not
// pin whatever directory the spawning shell happened to be in.
func newAgentCmd(self string, log io.Writer) *exec.Cmd {
	cmd := exec.Command(self, cmdAgent, "run")
	cmd.Stdin = nil
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Dir = "/"
	// cmd.Environ, not os.Environ: it already carries PWD=/ for cmd.Dir.
	cmd.Env = agentEnv(cmd.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // survive the shell, own session
	return cmd
}

// The variables an agent may have, by whole name and by prefix. Everything else
// in a shell, other tools' credentials included, is none of its business. Proxy
// and certificate variables are not here: the 1Password app uses the network, the
// agent only talks to that app. There is no OP_ prefix: a profile entry may be
// called OP_<anything>, and its exported secret must not reach the agent. All
// that is here is reserved: deniedEnvName lets no profile entry export it.
var (
	agentEnvPrefixes = []string{"OPLOAD_"}
	agentEnvNames    = []string{
		// for the SDK
		envAccount,
		// user, directories and session
		"HOME", "USER", "LOGNAME", "PATH", "PWD", "TMPDIR", "XDG_CONFIG_HOME",
		"XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	}
)

// agentEnvAllowed reports whether an agent may have the variable name.
func agentEnvAllowed(name string) bool {
	return slices.Contains(agentEnvNames, name) ||
		slices.ContainsFunc(agentEnvPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// dropRefusedEnv unsets every variable of this process that agentEnvAllowed
// refuses. An agent that was not spawned by a client (launchd, `agent run` by
// hand) did not get its environment from agentEnv. Only the agent may call it:
// `opload shell` hands its own environment to a subshell.
func dropRefusedEnv() {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !agentEnvAllowed(name) {
			os.Unsetenv(name) // fails only for an empty name
		}
	}
}

// agentEnv returns the entries of env an agent may have. The agent runs from
// "/", so relative paths in opload's own variables are made absolute against
// this process's working directory. A relative XDG directory is left out, as
// the client ignores it too (see xdgDir).
func agentEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if !agentEnvAllowed(name) {
			continue
		}
		switch {
		// A relative XDG directory is ignored by this client (see xdgDir), so
		// the agent must not get one in any form.
		case slices.Contains(xdgDirNames, name):
			if value != "" && !filepath.IsAbs(value) {
				continue
			}
		case name == "OPLOAD_AUDIT_LOG":
			if value == "" || filepath.IsAbs(value) {
				break
			}
			if abs, err := filepath.Abs(value); err == nil {
				kv = name + "=" + abs
			}
		}
		out = append(out, kv)
	}
	return out
}

// agentCall sends one request and returns the response. With spawn=true a
// dead agent is started transparently — callers doing secret work want that;
// status/stop callers don't.
func agentCall(req agentRequest, spawn bool) (*agentResponse, error) {
	if req.needsCaller() {
		req.ClientPID = os.Getpid()
		req.ClientPPID = os.Getppid()
		req.ClientPName = cachedParentProcessName()
	}

	switch req.Op {
	case agentOpGet, agentOpWarm, agentOpExport, agentOpStatus, agentOpRefresh, agentOpVaults, agentOpItems, agentOpFields, agentOpDoctor,
		agentOpUseProfile, agentOpInit:
		// The agent outlives the shell that spawned it, so the profile is
		// resolved here, per invocation, and made absolute for the agent's cwd.
		if req.Profile == "" {
			path, err := profilePath()
			if err != nil {
				return nil, err
			}
			if req.Profile, err = filepath.Abs(path); err != nil {
				return nil, fmt.Errorf("profile path: %w", err)
			}
		}
	}

	conn, err := dialAgent()
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			return nil, fmt.Errorf("connect to agent: %w — this program runs its commands in a sandbox that keeps them "+
				"from Opload; allow it to run this command outside its sandbox", err)
		}
		if !agentNotRunning(err) {
			return nil, fmt.Errorf("connect to agent: %w", err)
		}
		if !spawn {
			return nil, errAgentNotRunning
		}
		// The agent makes the same checks when it starts. Make them here first so
		// a problem is reported on this terminal, not as "agent did not start".
		cfg, err := validateAgentStart()
		if err != nil {
			return nil, err
		}
		if err := spawnAgentFn(cfg); err != nil {
			return nil, err
		}
		conn, err = redialAgent()
		if err != nil {
			return nil, err
		}
	}
	defer conn.Close()

	resp, err := exchange(conn, req, 5*time.Minute) // resolves can wait on a biometric prompt
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		if resp.Error == "" {
			resp.Error = "agent returned an unspecified error"
		}
		// An op this client knows but the agent does not: the agent is still
		// running another build (it keeps its binary until it is stopped).
		// A version-1 agent sends no code, only the text.
		if resp.ErrorCode == codeUnknownOp ||
			(resp.Proto < protoVersion && strings.HasPrefix(resp.Error, "unknown op ")) {
			resp.Error += " — the running agent is from another opload version; run `opload agent stop`"
		}
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// maxReplySize is the most the client reads of a reply, without its newline. The
// app has the same limit (maxReplyBytes in AgentClient.swift).
const maxReplySize = 16 << 20

// exchange sends req on conn and reads the reply, whether or not it is a
// failure, within wait.
func exchange(conn net.Conn, req agentRequest, wait time.Duration) (*agentResponse, error) {
	conn.SetDeadline(time.Now().Add(wait)) //nolint:errcheck // best-effort guard against a wedged agent
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if _, err := conn.Write(data); err != nil {
		return nil, fmt.Errorf("send to agent: %w", err)
	}
	line, err := bufio.NewReader(io.LimitReader(conn, maxReplySize+1)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, fmt.Errorf("read agent response: %w", err)
	}
	if len(bytes.TrimSuffix(line, []byte("\n"))) > maxReplySize {
		return nil, fmt.Errorf("the agent's answer is larger than %d MB", maxReplySize>>20)
	}
	var resp agentResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, fmt.Errorf("parse agent response: %w", err)
	}
	return &resp, nil
}

// redialAgent polls the socket until the just-spawned agent listens.
func redialAgent() (net.Conn, error) {
	deadline := time.Now().Add(agentSpawnWait)
	for {
		conn, err := dialAgent()
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) {
			logHint := ""
			if dir, dirErr := runtimeDir(); dirErr == nil {
				logHint = " (see " + filepath.Join(dir, agentLogName) + ")"
			}
			return nil, fmt.Errorf("agent did not start within %s: %w%s", agentSpawnWait, err, logHint)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

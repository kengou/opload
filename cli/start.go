// start.go — `opload agent start --detached`, the command the menu bar app runs
// to start an agent. It prints one line of JSON and nothing else on stdout. It
// waits for an agent that is still shutting down, and of several starts at once
// one spawns.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const startLockName = "start.lock"

// The values of `method`.
const (
	startMethodDirect  = "direct"          // spawned by this command
	startMethodRunning = "already_running" // nothing was started
)

// Codes of a startError that only this command returns.
const (
	startCodeFailed = "start_failed" // every cause without a code of its own
)

// Bounds of the waits, variables so tests can shorten them. The app gives this
// command 60 s. The longest way to an agent takes 53 s: 12 for start.lock, 3 for
// the first probe (1 to connect, 2 for the answer), 10 for agent.lock, then on
// macOS 3+3 for launchctl, 3+3 for the job's agent, 3 for launchctl and 5 for
// agent.lock again, and 5+3 for the agent that was spawned directly.
var (
	startLockWait = 12 * time.Second // for other starts
	agentLockWait = 10 * time.Second // for an agent that is shutting down
)

const (
	// agentProbeWait bounds one `status` request. A running agent answers at once.
	agentProbeWait = 2 * time.Second
	// agentLockProbe is how often a wait for agent.lock looks for an agent that
	// can be used.
	agentLockProbe = 250 * time.Millisecond
)

// errOlderAgent is a complete answer of an agent that speaks an older protocol.
// It says nothing about whether that agent goes on running: such an agent also
// answers while it shuts down.
var errOlderAgent = errors.New("an older opload agent is still running; stop it with `opload agent stop`")

// startResult is the output of the command.
type startResult struct {
	OK        bool   `json:"ok"`
	PID       int    `json:"pid,omitempty"`
	Method    string `json:"method,omitempty"`
	Proto     int    `json:"proto,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
	Log       string `json:"log,omitempty"` // the agent log, on failure
}

// runAgentStart is `opload agent start`. Without --detached it is a usage error:
// `opload agent run` is the one that stays in the foreground.
func runAgentStart(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), agentUsage) }
	detached := fs.Bool("detached", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return silentError{exit: exitHelp}
		}
		return silentError{exit: exitUsage}
	}
	if !*detached || fs.NArg() > 0 {
		fs.Usage()
		return silentError{exit: exitUsage}
	}
	res := startAgentDetached()
	if err := json.NewEncoder(stdout).Encode(res); err != nil {
		return fmt.Errorf("write the result: %w", err)
	}
	if !res.OK {
		return silentError{exit: exitFailure}
	}
	return nil
}

// startAgentDetached makes sure that an agent of this protocol runs. agent.lock
// decides whether another agent is in the way; its socket only tells whether
// that agent can be used.
func startAgentDetached() startResult {
	dir, err := runtimeDir()
	if err != nil {
		return startFailure("", err)
	}
	startLock, err := lockWithin(filepath.Join(dir, startLockName), startLockWait)
	if err != nil {
		return startFailure(dir, fmt.Errorf("wait for another start: %w", err))
	}
	defer startLock.Close() // releases the flock

	running, probeErr := probeAgent(agentProbeWait)
	if probeErr == nil {
		return startSuccess(running, startMethodRunning)
	}

	cfg, err := validateAgentStart()
	if err != nil {
		return startFailure(dir, err)
	}

	running, err = waitAgentLockFree(dir, agentLockWait)
	switch {
	case err == nil && running != nil:
		return startSuccess(running, startMethodRunning)
	case err != nil && (errors.Is(probeErr, errOlderAgent) || errors.Is(err, errOlderAgent)):
		return startFailure(dir, errOlderAgent)
	case err != nil:
		return startFailure(dir, fmt.Errorf("the previous agent has not ended: %w", err))
	}

	method, err := launchAgent(cfg, dir)
	if err != nil {
		return startFailure(dir, err)
	}
	running, err = awaitAgent(agentSpawnWait)
	if err != nil {
		return startFailure(dir, err)
	}
	return startSuccess(running, method)
}

func startSuccess(running *agentResponse, method string) startResult {
	return startResult{OK: true, PID: running.Status.PID, Method: method, Proto: running.Proto}
}

// startFailure is the result for err. dir is the runtime directory, "" when
// there is none and so no log either.
func startFailure(dir string, err error) startResult {
	res := startResult{ErrorCode: startCodeFailed, Error: err.Error()}
	if dir != "" {
		res.Log = filepath.Join(dir, agentLogName)
	}
	if start, ok := errors.AsType[*startError](err); ok {
		res.ErrorCode, res.Error = start.code, startErrorText(start)
	}
	return res
}

// startErrorText is the text of err without the value of any setting, which the
// text for a terminal repeats in one case.
func startErrorText(err *startError) string {
	if err.code == startCodeLockWatch {
		if cannot := errors.Unwrap(err.err); cannot != nil {
			text := fmt.Sprintf("opload cannot %v, which %s asks for; to do without, run `opload config set %s off`",
				cannot, keyClearOn, keyClearOn)
			if os.Getenv(keyClearOn) != "" { // it wins over the file
				text += " and unset " + keyClearOn + " in the environment"
			}
			return text
		}
	}
	return err.Error()
}

// probeAgent asks for the status of an agent that speaks this protocol. An agent
// that has answered a `stop` closes the connection without a reply, which is an
// error here like no agent at all; one of an older protocol is errOlderAgent.
func probeAgent(wait time.Duration) (*agentResponse, error) {
	conn, err := dialAgent()
	if err != nil {
		return nil, fmt.Errorf("connect to agent: %w", err)
	}
	defer conn.Close()
	resp, err := exchange(conn, agentRequest{Op: agentOpStatus}, wait)
	switch {
	case err != nil:
		return nil, err
	case !resp.OK || resp.Status == nil:
		return nil, errors.New("the agent answered without a status")
	case resp.Proto < protoVersion:
		return nil, errOlderAgent
	}
	return resp, nil
}

// awaitAgent probes until an agent answers, for at most about wait.
func awaitAgent(wait time.Duration) (*agentResponse, error) {
	deadline := time.Now().Add(wait)
	for {
		resp, err := probeAgent(agentProbeWait)
		if err == nil {
			return resp, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the agent did not answer within %s: %w", wait, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitAgentLockFree waits, for at most about wait, until no agent holds
// agent.lock in dir. The new agent takes the lock itself; one that finds it held
// exits at once. A shell may start an agent meanwhile: once one answers that can
// be used, it is returned and the wait ends.
func waitAgentLockFree(dir string, wait time.Duration) (running *agentResponse, err error) {
	path := filepath.Join(dir, agentLockName)
	deadline := time.Now().Add(wait)
	for {
		f, err := lockWithin(path, min(agentLockProbe, time.Until(deadline)))
		if err == nil {
			return nil, f.Close() // releases the flock
		}
		if !errors.Is(err, errLockHeld) {
			return nil, err
		}
		running, err := probeAgent(agentProbeWait)
		if err == nil {
			return running, nil
		}
		if time.Now().After(deadline) {
			if errors.Is(err, errOlderAgent) {
				return nil, err
			}
			return nil, fmt.Errorf("%s is %w after %s", path, errLockHeld, wait)
		}
	}
}

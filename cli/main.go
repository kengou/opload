// opload — pull 1Password secrets into your shell as env vars, with a
// long-lived agent so 1Password sees one process instead of one per
// resolve, and no secret value is written to disk. macOS only.
//
// Usage:
//
//	opload init                    # pick vault + items, write the profile
//	eval "$(opload env)"           # define lazy functions (shell profile line)
//	opload get NAME                # print one secret (via the agent)
//	opload warm                    # fetch everything into the agent now
//	opload reload                  # refetch every secret (secret rotated)
//	opload shell                   # subshell with all profile secrets set
//	opload agent status|stop|run   # inspect / stop / run the agent
//	opload agent start --detached  # start it for a program, answer in JSON
//	opload config set KEY VALUE    # edit the settings the agent starts with
//	opload audit --since 7d        # query the activity log
//	opload check $(opload-list)    # how this program gets the secrets
//	opload doctor                  # diagnose the setup
//	opload paths --json            # where the agent and its files are
//
// File layout (all package main): config.go is the profile (NAME=op://...),
// settings.go and configcmd.go the agent settings file (agent.env),
// agent.go/agentclient.go the in-memory secret agent and its socket protocol,
// onepassword.go and sdkcall.go the calls to 1Password, initcmd.go the profile
// builder, secretlist.go the list the agent keeps in memory, ui.go the
// interactive pickers, shellemit.go the (injection-sensitive) shell code
// generation, paths.go the file locations, and audit.go the activity log. This
// file owns dispatch.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/mattn/go-isatty"
)

// silentError suppresses error printing in main(); the exit code is honored.
type silentError struct{ exit int }

func (e silentError) Error() string { return "" }

// Exit codes carried by silentError. Plain (non-silent) errors exit 1.
// Documented in docs/reference.md under "Exit codes".
const (
	exitHelp    = 0   // --help requested
	exitFailure = 1   // runtime failure reported before returning
	exitUsage   = 2   // flag misuse or nothing selected
	exitAborted = 130 // 128+SIGINT: selection cancelled in the TUI
)

// Subcommand names referenced from more than one place.
const (
	cmdGet   = "get"
	cmdAgent = "agent"
)

func usageText() string {
	return `opload — pull 1Password secrets into your shell as env vars

One long-lived agent reads the secrets from 1Password and keeps them in agent
MEMORY only; no secret value is written to disk.

Setup:
  opload init                       # pick vault + items, write the profile
  eval "$(opload env)"              # in .zshrc/.bash_profile: lazy functions

Daily use:
  jira_pat                          # first use resolves via the agent + exports $JIRA_PAT
  opload-warm                       # export everything now (helper from opload env)
  opload reload                     # secret changed in 1Password? refetch all

Commands:
  init      pick vault/items and write profile entries (see: opload init -h)
  env       emit lazy shell stubs; --export prints export lines with values
  get NAME  print one secret value (for $() capture; refuses a TTY)
  warm      fetch every stale or missing profile secret into the agent
  reload    refetch every profile secret now — picks up rotated secrets
  shell     spawn a subshell with every profile secret exported
  agent     run | status | stop the background agent; start --detached for programs
  config    get | set | unset | path of the agent settings file (see: opload config -h)
  audit     query the agent's activity log (see: opload audit -h)
  check     show how the program it runs in gets the secrets (see: opload check -h)
  doctor    diagnose 1Password/profile/agent setup
  paths     print where the agent and its files are (--json; for programs)

Profile (` + "`~/.config/opload/profile.env`" + `, op run --env-file compatible):
  JIRA_PAT=op://Work/abcdefghijklmnopqrstuv2345/credential

Env:
  OPLOAD_PROFILE        profile path override
  OPLOAD_VAULT          default vault for opload init
  OPLOAD_ACCOUNT        1Password account: the name at the top of its sidebar, or its id (else OP_ACCOUNT)
  OPLOAD_CACHE_TTL      how long the agent keeps a secret in memory (default 24h); read when the agent starts
  OPLOAD_CLEAR_ON       forget on lock or sleep: off (default), lock, sleep or lock,sleep; read when the agent starts
  OPLOAD_RUNTIME_DIR    agent socket/log directory override
  OPLOAD_AUDIT_LOG      audit log directory override
  NO_COLOR              force plain prompts (no TUI)

The agent signs in with the 1Password app. Service accounts are not supported.
`
}

func runEnv(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	exportMode := fs.Bool("export", false, "print `export NAME='value'` lines (values resolved now via the agent)")
	force := fs.Bool("force", false, "with --export: allow printing secrets to a TTY (default: refused)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `opload env — emit shell code for the profile

Default: lazy function stubs (no secret values, no call to 1Password, zero prompts
at shell startup). With --export: export lines with the actual values,
resolved through the agent.

  eval "$(opload env)"            # in your shell profile
  eval "$(opload env --export)"   # eager one-shot load

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return silentError{exit: exitHelp}
		}
		return silentError{exit: exitUsage}
	}

	if !*exportMode {
		entries, err := loadProfile()
		if err != nil {
			return err
		}
		return emitEnvStubs(stdout, stderr, entries)
	}

	// Refuse to print secret values to a TTY (avoids scrollback leaks).
	// `eval "$(opload env --export)"` makes stdout a pipe, so the intended use passes.
	if !*force && isatty.IsTerminal(os.Stdout.Fd()) {
		return errors.New("stdout is a TTY — secrets would be visible in scrollback.\n" +
			"Options:\n" +
			"  - eval \"$(opload env --export)\"   secrets go straight to env vars\n" +
			"  - opload shell                     subshell with secrets set\n" +
			"  - opload env                       lazy stubs; no secret values in output\n" +
			"  - opload env --export --force      override (secrets land in scrollback)")
	}
	exports, _, err := fetchAllExports(agentOpExport, stderr)
	if err != nil {
		return err
	}
	return printExports(stdout, stderr, exports)
}

// fetchAllExports asks the agent for every secret on its list, returned in
// profile order (the agent's map is unordered). Entries the agent could not
// resolve are skipped with a warning on stderr and their names returned as
// failed; it fails only when nothing resolved. Which secrets there are is for the
// agent to say: the file gives only the order, and may have been changed.
func fetchAllExports(op string, stderr io.Writer) (exports []exportPair, failed []string, err error) {
	entries, profileErr := loadProfile()
	// Without a profile there is nothing to start an agent for.
	resp, err := agentCall(agentRequest{Op: op}, profileErr == nil)
	if errors.Is(err, errAgentNotRunning) {
		return nil, nil, profileErr
	}
	if err != nil {
		return nil, nil, err
	}
	// They become shell code and the names of variables.
	isNone := func(name string) bool { return !envNameRe.MatchString(name) }
	if slices.ContainsFunc(slices.Collect(maps.Keys(resp.Values)), isNone) || slices.ContainsFunc(slices.Collect(maps.Keys(resp.Errors)), isNone) {
		return nil, nil, errors.New("the agent answered with a name that no variable can have, so nothing was exported")
	}
	names := make([]string, 0, len(resp.Values)+len(resp.Errors))
	for _, e := range entries {
		_, resolved := resp.Values[e.Name]
		if _, bad := resp.Errors[e.Name]; resolved || bad {
			names = append(names, e.Name)
		} else {
			fmt.Fprintf(stderr, "opload: %s not exported: it is not on the agent's list; use the changed profile "+
				"in the Opload app, or run `opload agent stop`\n", e.Name)
		}
	}
	for _, answered := range [][]string{slices.Sorted(maps.Keys(resp.Values)), slices.Sorted(maps.Keys(resp.Errors))} {
		for _, name := range answered {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	exports = make([]exportPair, 0, len(names))
	for _, name := range names {
		// A failed entry is left out of Values and listed in Errors; the
		// agent only fails the whole call when nothing resolved.
		if msg, bad := resp.Errors[name]; bad {
			fmt.Fprintf(stderr, "opload: %s not exported: %s\n", name, msg)
			failed = append(failed, name)
			continue
		}
		exports = append(exports, exportPair{Name: name, Value: resp.Values[name]})
	}
	if len(exports) == 0 {
		return nil, nil, errors.New("no secrets resolved")
	}
	return exports, failed, nil
}

func runGet(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet(cmdGet, flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "allow printing the secret to a TTY (default: refused)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `opload get NAME — print one profile secret's value

Resolves via the agent (which batch-fetches the whole profile on its first
resolve). Meant for $() capture:

  curl -H "Authorization: Bearer $(opload get JIRA_PAT)" ...

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return silentError{exit: exitHelp}
		}
		return silentError{exit: exitUsage}
	}
	if fs.NArg() != 1 {
		return usageError(stderr, "usage: opload get NAME")
	}
	name := fs.Arg(0)
	if !envNameRe.MatchString(name) {
		return usageError(stderr, fmt.Sprintf("invalid env var name %q", name))
	}
	if !*force && isatty.IsTerminal(os.Stdout.Fd()) {
		return ttyRefusal(name)
	}
	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: name}, true)
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, resp.Value)
	return nil
}

// usageError prints msg on stderr and returns the usage-error exit (2).
func usageError(stderr io.Writer, msg string) error {
	fmt.Fprintln(stderr, msg)
	return silentError{exit: exitUsage}
}

// ttyRefusal is the error for `get` when stdout is a terminal. Go's flag
// parsing stops at the first non-flag, so --force only works before NAME.
func ttyRefusal(name string) error {
	return errors.New("stdout is a TTY — the secret would be visible in scrollback\n" +
		"(use it inline: \"$(opload get " + name + ")\", or `opload get --force " + name + "` to override)")
}

// parseNoArgs parses the flags of a subcommand that takes no flags or
// arguments, so `-h`/`--help` prints help instead of doing the work and a
// stray argument is a usage error. A nil return means: proceed.
func parseNoArgs(name, help string, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), help) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return silentError{exit: exitHelp}
		}
		return silentError{exit: exitUsage}
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "opload %s takes no arguments (got %q)\n", name, fs.Arg(0))
		fs.Usage()
		return silentError{exit: exitUsage}
	}
	return nil
}

// runWarm fetches every stale profile entry into the agent. The agent replies
// with an error only when nothing is usable (no entry warmed or still fresh);
// a partial failure is reported on stderr but exits 0: the entries that did
// resolve are usable.
func runWarm(stderr io.Writer) error {
	resp, err := agentCall(agentRequest{Op: agentOpWarm}, true)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "agent warm: %d fetched, %d failed, rest already fresh\n", resp.Warmed, resp.Failed)
	if resp.Failed > 0 {
		logHint := "the agent log"
		if dir, dirErr := runtimeDir(); dirErr == nil {
			logHint = filepath.Join(dir, agentLogName)
		}
		fmt.Fprintf(stderr, "warn: %d of the profile's entries could not be fetched; the rest are usable (per-entry errors: %s)\n",
			resp.Failed, logHint)
	}
	return nil
}

// runReload rereads every profile entry in the agent. Entries that fail keep
// their old cached value, so a partial failure is reported and exits 1, while
// a reply that refreshed nothing comes back as the agent's error.
func runReload(stderr io.Writer) error {
	resp, err := agentCall(agentRequest{Op: agentOpRefresh}, true)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "agent reload: %d refreshed, %d failed\n", resp.Warmed, resp.Failed)
	if resp.Failed > 0 {
		logHint := "the agent log"
		if dir, dirErr := runtimeDir(); dirErr == nil {
			logHint = filepath.Join(dir, agentLogName)
		}
		fmt.Fprintf(stderr, "warn: %d of the profile's entries could not be refreshed; any previously cached value is kept (per-entry errors: %s)\n",
			resp.Failed, logHint)
	}
	fmt.Fprintln(stderr, "note: shells that already exported values keep the old ones;")
	fmt.Fprintln(stderr, "run `opload-warm` there (or `unset NAME; name`) to re-export.")
	if resp.Failed > 0 {
		return silentError{exit: exitFailure}
	}
	return nil
}

func runShell(stderr io.Writer) error {
	exports, failed, err := fetchAllExports(agentOpExport, stderr)
	if err != nil {
		return err
	}
	return execSubshell(stderr, exports, failed)
}

const agentUsage = "usage: opload agent run|status|stop\n" +
	"       opload agent start --detached   (prints one line of JSON)\n"

func runAgentCmd(args []string, stdout, stderr io.Writer) error {
	sub, rest := "", []string(nil)
	if len(args) > 0 {
		sub, rest = args[0], args[1:]
	}
	switch sub {
	case "-h", "--help":
		fmt.Fprint(stderr, agentUsage)
		return silentError{exit: exitHelp}
	case "run", "status", "stop":
		// Parse first: -h must not stop the agent, and a stray argument must
		// not be silently ignored.
		if err := parseNoArgs("agent "+sub, agentUsage, rest, stderr); err != nil {
			return err
		}
	}
	switch sub {
	case "run":
		return runAgentDaemon(stderr)
	case "start":
		return runAgentStart(rest, stdout, stderr)
	case "status":
		return runAgentStatus(stdout)
	case "stop":
		_, err := agentCall(agentRequest{Op: agentOpStop}, false)
		if errors.Is(err, errAgentNotRunning) {
			fmt.Fprintln(stderr, "agent is not running")
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Fprintln(stderr, "agent stopped")
		return nil
	default:
		fmt.Fprint(stderr, agentUsage)
		return silentError{exit: exitUsage}
	}
}

func runAgentStatus(stdout io.Writer) error {
	resp, err := agentCall(agentRequest{Op: agentOpStatus}, false)
	if errors.Is(err, errAgentNotRunning) {
		fmt.Fprintln(stdout, "agent: not running (starts on demand)")
		return nil
	}
	if err != nil {
		return err
	}
	st := resp.Status
	if st == nil {
		return errors.New("agent returned no status")
	}
	fmt.Fprintf(stdout, "agent: running (pid %d, since %s)\n", st.PID, st.StartedAt)
	fmt.Fprintf(stdout, "profile: %s\n", st.Profile)
	if st.ProfileChange != nil {
		fmt.Fprintf(stdout, "changed outside opload, not used: %s\n", st.ProfileChange)
	}
	if st.TTLSeconds == 0 {
		// An agent from a build that predates the TTL in status reports none.
		fmt.Fprintln(stdout, "ttl: unknown (the agent is from another opload version — run `opload agent stop`)")
	} else {
		fmt.Fprintf(stdout, "ttl: %s\n", time.Duration(st.TTLSeconds)*time.Second)
	}
	if st.ClearOn != "" && st.ClearOn != clearPolicyOff { // "" from an older agent
		fmt.Fprintf(stdout, "clear on: %s\n", st.ClearOn)
	}
	if p, err := parseClearPolicy(st.ClearOn); err == nil && p.lock && st.LockWatch == lockWatchInactive {
		fmt.Fprintln(stdout, "lock watch: inactive, no values are served (run `opload agent stop`; the next request starts a fresh agent)")
	}
	if len(st.Entries) == 0 {
		reason := st.ProfileError
		if reason == "" {
			reason = "profile missing or empty" // an older agent does not say
		}
		fmt.Fprintf(stdout, "entries: none (%s)\n", reason)
		return nil
	}
	sort.Slice(st.Entries, func(i, j int) bool { return st.Entries[i].Name < st.Entries[j].Name })
	for _, e := range st.Entries {
		state := "not cached"
		switch {
		case e.Fresh:
			state = "fresh (cached " + e.CachedAt + ")"
		case e.CachedAt != "":
			state = "stale (cached " + e.CachedAt + ")"
		}
		fmt.Fprintf(stdout, "  %-24s %s\n", e.Name, state)
	}
	return nil
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		// Bare `opload` goes to stderr: shells eval this tool's stdout
		// (`eval "$(opload env)"`), so usage text must never reach stdout.
		fmt.Fprint(stderr, usageText())
		return silentError{exit: exitUsage}
	}
	sub, rest := args[0], args[1:] //nolint:gosec // G602 false positive: len(args) == 0 returned above
	switch sub {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText())
		return nil
	case "init":
		return runInit(rest, stdout, stderr)
	case "env":
		return runEnv(rest, stdout, stderr)
	case cmdGet:
		return runGet(rest, stdout, stderr)
	case "warm":
		if err := parseNoArgs(sub, "opload warm — fetch every stale or missing profile secret into the agent\n", rest, stderr); err != nil {
			return err
		}
		return runWarm(stderr)
	case "reload":
		if err := parseNoArgs(sub, "opload reload — refetch every profile secret; entries that fail keep their old value\n", rest, stderr); err != nil {
			return err
		}
		return runReload(stderr)
	case "shell":
		if err := parseNoArgs(sub, "opload shell — spawn $SHELL with every profile secret exported\n", rest, stderr); err != nil {
			return err
		}
		return runShell(stderr)
	case cmdAgent:
		return runAgentCmd(rest, stdout, stderr)
	case "config":
		return runConfig(rest, stdout, stderr)
	case "audit":
		return runAudit(rest, stdout, stderr)
	case "check":
		return runCheck(rest, stdout, stderr)
	case "doctor":
		return runDoctor(rest, stdout, stderr)
	case "paths":
		return runPaths(rest, stdout, stderr)
	}
	return usageError(stderr, fmt.Sprintf("unknown command %q (run `opload help`)", sub))
}

func main() {
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err == nil {
		return
	}
	if sil, ok := errors.AsType[silentError](err); ok {
		os.Exit(sil.exit)
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

// nowFunc is swappable in tests; audit and doctor use it for timestamps.
var nowFunc = time.Now

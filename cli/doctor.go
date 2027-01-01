// doctor.go — the `opload doctor` subcommand: one-shot diagnosis of the
// local setup (1Password app, account, session, entitlement, agent settings,
// profile, agent, audit log, code signing), so a broken setup is a command
// instead of a support thread. The checks of 1Password are the agent's: it is
// started for them. Otherwise read-only, except that it creates the agent
// runtime directory when it is missing and writes (then removes) a probe file
// in the audit log directory when that exists. The agent runs a part of the
// checks for the menu bar app; see doctor_agent.go.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"
)

// Check statuses: a FAIL makes doctor exit non-zero; a warn does not.
const (
	statusOK   = "ok"
	statusWarn = "warn"
	statusFail = "FAIL"
)

type checkFunc func(ctx context.Context) (status, detail string)

// doctorProbe describes one check.
type doctorProbe struct {
	id   string // in the agent's reply, "" for a check of the terminal command only
	name string // on the terminal, "" for a check of the agent only
	asks bool   // it asks 1Password
	// agentOnly marks a check of the agent that the terminal command shows from
	// the agent's reply instead of running it.
	agentOnly bool
	fn        checkFunc
}

// doctorProbes lists every check in the order of both outputs. profile returns
// the path of the profile to check; srv is the agent that asks, nil in the
// terminal command.
func doctorProbes(profile func() (string, error), srv *agentServer) []doctorProbe {
	local := func(fn func() (status, detail string)) checkFunc {
		return func(context.Context) (string, string) { return fn() }
	}
	parseText := error.Error
	if srv != nil {
		parseText = profileParseText
	}
	return []doctorProbe{
		{id: "app_library", name: "1Password app", agentOnly: true, fn: local(checkAppLibrary)},
		{id: "account", name: "account", agentOnly: true, fn: local(checkAccount)},
		{id: "op_session", name: "1Password session", agentOnly: true, asks: true}, // see runDoctorChecks
		{id: "entitlement", name: "entitlement", agentOnly: true, fn: checkEntitlement},
		{id: "settings", name: "settings", fn: local(checkSettings)},
		{id: "profile", name: "profile", fn: local(func() (string, string) {
			path, err := profile()
			if err != nil {
				return statusFail, err.Error()
			}
			status, detail := checkProfile(path, parseText)
			if srv != nil {
				if c, _ := srv.profileChanged(); c != nil {
					return statusWarn, path + profileChangedText + c.String()
				}
			}
			return status, detail
		})},
		{id: "runtime_dir", name: "runtime dir", fn: local(checkRuntimeDir)},
		{name: "app paths", fn: local(checkPaths)},
		{name: cmdAgent, fn: local(checkAgent)},
		{id: "audit_dir", name: "audit log", fn: local(checkAuditDir)},
		{id: "audit_write", fn: local(checkAuditWrite)},
		{id: "lock_watch", fn: local(func() (string, string) { return checkLockWatch(srv) })},
		{id: "code_signing", name: "code signing", fn: checkCodeSigning},
	}
}

// agentChecks asks the agent, starting one, for its checks and returns those of
// 1Password by id. Only the agent talks to 1Password: a second process would
// mean a second prompt.
func agentChecks() (map[string]doctorCheck, error) {
	resp, err := agentCall(agentRequest{Op: agentOpDoctor}, true)
	if err != nil {
		return nil, err
	}
	if resp.Checks == nil {
		return nil, errors.New("the agent answered without checks")
	}
	checks := make(map[string]doctorCheck, len(*resp.Checks))
	for _, c := range *resp.Checks {
		checks[c.ID] = c
	}
	return checks, nil
}

func runDoctor(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `opload doctor — check the local opload/1Password setup

Verifies that the 1Password app is installed, the account setting, the sign-in
to 1Password, the entitlement, the agent's settings file, the profile, the agent
runtime directory and socket, the audit log and the code-signing identity. The
checks of 1Password are made by the agent, which is started for them. Compares
this shell with the running agent and with the menu bar app. Exits 1 if any
check fails; warnings do not fail.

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

	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "opload doctor takes no arguments (got %q)\n", fs.Arg(0))
		fs.Usage()
		return silentError{exit: exitUsage}
	}

	fmt.Fprintln(stderr, "checking 1Password session — this may trigger an approval prompt...")

	w := tabwriter.NewWriter(stdout, 2, 8, 2, ' ', 0)
	failed := 0
	fromAgent, agentErr := agentChecks()
	for _, c := range doctorProbes(profilePath, nil) {
		if c.name == "" {
			continue
		}
		var status, detail string
		switch {
		case !c.agentOnly:
			status, detail = c.fn(context.Background())
		case agentErr != nil:
			status, detail = statusFail, "the agent could not check: "+printable(agentErr.Error())
		default:
			got, ok := fromAgent[c.id]
			if !ok {
				status, detail = statusFail, "the running agent has no such check; run `opload agent stop`"
				break
			}
			// The wire has ok, warn and fail.
			status, detail = got.Status, printable(got.Detail)
			if strings.EqualFold(status, statusFail) {
				status = statusFail
			}
		}
		fmt.Fprintf(w, "[%s]\t%s\t%s\n", status, c.name, detail)
		if status == statusFail {
			failed++
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if failed > 0 {
		fmt.Fprintf(stdout, "\n%d check(s) failed\n", failed)
		return silentError{exit: exitFailure}
	}
	fmt.Fprintln(stdout, "\nall checks passed")
	return nil
}

// libraryPaths are where the SDK looks for 1Password's library. A variable so
// that tests can point the check elsewhere.
var libraryPaths = func() []string {
	const rest = "Applications/1Password.app/Contents/Frameworks/libop_sdk_ipc_client.dylib"
	paths := []string{"/" + rest}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, rest))
	}
	return paths
}

// checkAppLibrary looks whether the 1Password app and its library are there. It
// opens nothing.
func checkAppLibrary() (status, detail string) {
	for _, path := range libraryPaths() {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return statusOK, "installed (" + path + ")"
		}
	}
	return statusFail, errAppMissing.Error()
}

// checkAccount never shows the account: it can be an address.
func checkAccount() (status, detail string) {
	if accountName(os.Getenv) != "" {
		return statusOK, "an account is set"
	}
	return statusFail, errNoAccount.Error()
}

// checkSettings checks agent.env, which the agent reads when it starts.
func checkSettings() (status, detail string) {
	settings, err := loadAgentSettings()
	if err != nil {
		return statusFail, err.Error()
	}
	if len(settings.unknown) > 0 {
		return statusWarn, settings.path + " has settings this version does not use and ignores: " +
			strings.Join(settings.unknown, ", ")
	}
	if _, err := os.Stat(settings.path); errors.Is(err, os.ErrNotExist) {
		return statusOK, settings.path + " (not created, the defaults apply)"
	}
	return statusOK, settings.path
}

// checkProfile checks the profile at path. parseText is the text of an error in
// its content.
func checkProfile(path string, parseText func(error) string) (status, detail string) {
	data, err := readProfileAt(path)
	if errors.Is(err, errNoProfile) {
		return statusWarn, path + " missing — run `opload init`"
	}
	if err != nil {
		return statusFail, err.Error()
	}
	entries, err := parseProfile(string(data))
	if err != nil {
		return statusFail, path + ": " + parseText(err)
	}
	return statusOK, fmt.Sprintf("%s (%d entries)", path, len(entries))
}

// profileChangedText follows the path of the profile, or the state of the agent.
const profileChangedText = " was changed outside opload; the agent keeps its own list (put the file back " +
	"or use it in the Opload app, or run `opload agent stop` to start over with it): "

func checkRuntimeDir() (status, detail string) {
	dir, err := runtimeDir()
	if err != nil {
		return statusFail, err.Error()
	}
	return statusOK, dir + " (0700)"
}

func checkAgent() (status, detail string) {
	resp, err := agentCall(agentRequest{Op: agentOpStatus}, false)
	if errors.Is(err, errAgentNotRunning) {
		return statusOK, "not running (starts on demand)"
	}
	if err != nil {
		return statusFail, err.Error()
	}
	st := resp.Status
	if st == nil {
		return statusFail, "agent responded without status"
	}
	fresh := 0
	for _, e := range st.Entries {
		if e.Fresh {
			fresh++
		}
	}
	detail = fmt.Sprintf("running (pid %d, %d/%d secrets fresh in memory)", st.PID, fresh, len(st.Entries))

	// `status` still answers when the lock watch is dead; every request for a
	// value is refused then.
	status = statusOK
	if p, err := parseClearPolicy(st.ClearOn); err == nil && p.lock && st.LockWatch == lockWatchInactive {
		status = statusWarn
		detail += " — the agent no longer notices the screen lock and refuses requests; " +
			"run `opload agent stop` to fix it (the next request starts a new one)"
	}

	if st.ProfileChange != nil {
		status = statusWarn
		detail += " — " + st.Profile + profileChangedText + st.ProfileChange.String()
	}

	// The agent keeps the environment of the shell that spawned it, so compare
	// it with this shell's: a fix exported here does not reach a running agent.
	// Both take from agent.env what their environment does not set.
	settings, err := loadAgentSettings()
	if err != nil {
		return statusWarn, detail + " — cannot compare its environment with this shell's: " +
			"the agent settings are bad (see the settings check)"
	}
	var differs []string
	// The account is never shown: it can be an address.
	switch account := accountName(settings.lookup); {
	case st.OpAccount == account:
	case st.OpAccount != "" && account != "":
		differs = append(differs, "account (agent and shell name different accounts)")
	default:
		differs = append(differs, fmt.Sprintf("account (agent: %s, shell: %s)", setWord(st.OpAccount != ""), setWord(account != "")))
	}
	if len(differs) == 0 {
		return status, detail
	}
	return statusWarn, detail + " — started with a different " + strings.Join(differs, ", ") +
		" than this shell; run `opload agent stop` to pick up the change"
}

// checkPaths compares this shell's locations with the menu bar app's, which has
// none of the shell's environment. It is for the terminal only.
func checkPaths() (status, detail string) {
	const cannot = "cannot compare this shell's locations with the menu bar app's (see the other checks)"
	shell, err := resolvePaths(os.Getenv)
	if err != nil {
		return statusWarn, cannot
	}
	tmp, tmpErr := userTempDir()
	app, err := resolvePaths(defaultGetenv(tmp))
	if err != nil {
		return statusWarn, cannot
	}
	var parts, differs []string
	if tmpErr != nil {
		app.RuntimeDir = shell.RuntimeDir // unknown: compare the others
		parts = append(parts, "the runtime directory could not be compared: "+tmpErr.Error())
	}
	for _, l := range []struct{ name, shell, app string }{
		{"runtime directory", shell.RuntimeDir, app.RuntimeDir},
		{"profile", shell.Profile, app.Profile},
		{"settings file", shell.Settings, app.Settings},
		{"audit directory", shell.AuditDir, app.AuditDir},
	} {
		// Another spelling is the same place: /var is a symlink on macOS.
		if followLinks(l.shell) != followLinks(l.app) {
			differs = append(differs, fmt.Sprintf("%s (shell: %s, app: %s)", l.name, printable(l.shell), printable(l.app)))
		}
	}
	if len(differs) > 0 {
		parts = append(parts, "the menu bar app uses the default locations; this shell differs in "+
			strings.Join(differs, ", ")+" — check "+strings.Join(pathEnvNames, ", ")+" in your shell profile")
	}
	if len(parts) == 0 {
		return statusOK, "same locations as the menu bar app"
	}
	return statusWarn, strings.Join(parts, "; ")
}

// followLinks resolves the symlinks of the deepest part of path that exists and
// appends the rest, which opload has not created yet.
func followLinks(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if target, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(target, rest)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

func setWord(set bool) string {
	if set {
		return "set"
	}
	return "unset"
}

func checkAuditDir() (status, detail string) {
	dir, err := auditLogDir()
	if err != nil {
		return statusFail, err.Error()
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return statusOK, dir + " (will be created on first use)"
	}
	if err := probeWritable(dir); err != nil {
		return statusFail, dir + " is not writable: " + err.Error()
	}
	today := fmt.Sprintf("access-%s.log", nowFunc().UTC().Format(time.DateOnly))
	detail = dir + " (writable)"
	data, err := readAuditFile(filepath.Join(dir, today))
	if errors.Is(err, errNotRegular) {
		return statusFail, err.Error() // no entry can be written
	}
	if err == nil {
		detail = fmt.Sprintf("%s (writable, %d entries today)", dir, strings.Count(string(data), "\n"))
	}
	return statusOK, detail
}

// probeWritable creates and removes a temp file to prove the dir is writable.
func probeWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	probe.Close()
	return os.Remove(probe.Name())
}

const codesignTimeout = 10 * time.Second

const signedInText = "signed in"

// libraryEntitlement lets the hardened runtime load 1Password's library, which
// is another team's. The library constraint of the signature narrows it again.
const libraryEntitlement = "com.apple.security.cs.disable-library-validation"

// checkEntitlement looks at the signature of the running binary.
func checkEntitlement(ctx context.Context) (status, detail string) {
	info, ok := codesignOutput(ctx, "-dvv")
	entitlements, ok2 := codesignOutput(ctx, "-d", "--entitlements", "-", "--xml")
	if !ok || !ok2 {
		return statusWarn, "cannot read the signature of this binary"
	}
	return entitlementStatus(info, entitlements)
}

// entitlementStatus judges what codesign prints about a binary.
func entitlementStatus(info, entitlements string) (status, detail string) {
	switch {
	case strings.Contains(entitlements, libraryEntitlement):
		return statusOK, "the binary may load 1Password's library"
	case hardenedRe.MatchString(info):
		return statusFail, "the hardened runtime refuses 1Password's library without the entitlement; build with `make install`"
	}
	return statusWarn, "not signed as `make install` signs it; a hardened binary like that could not load 1Password's library"
}

var hardenedRe = regexp.MustCompile(`(?m)^CodeDirectory .*flags=0x[0-9a-f]+\([^)]*runtime`)

// codesignOutput runs codesign on this binary.
func codesignOutput(ctx context.Context, args ...string) (string, bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, codesignTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/codesign", append(args, exe)...) //nolint:gosec // G204: the arguments are this file's
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// checkCodeSigning matters because 1Password appears to tie an approval to the
// calling binary's signing identity: an ad-hoc signature changes on every
// rebuild, and 1Password may then ask for approval again.
func checkCodeSigning(ctx context.Context) (status, detail string) {
	codesign, err := exec.LookPath("codesign")
	if err != nil {
		return statusWarn, "codesign not found; cannot verify"
	}
	exe, err := os.Executable()
	if err != nil {
		return statusWarn, "cannot locate own binary: " + err.Error()
	}
	ctx, cancel := context.WithTimeout(ctx, codesignTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, codesign, "-dvv", exe)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	info := string(out)
	const rebuildAdvice = " — without a stable signing identity each rebuild changes it, and 1Password may ask for approval again; build with `make install`"
	switch {
	case ctx.Err() != nil:
		return statusWarn, "codesign check failed: timed out"
	case err != nil && strings.Contains(info, "not signed"):
		return statusWarn, "binary is unsigned" + rebuildAdvice
	case err != nil:
		return statusWarn, "codesign check failed: " + strings.TrimSpace(info)
	case strings.Contains(info, "Signature=adhoc"):
		return statusWarn, "ad-hoc signature" + rebuildAdvice
	}
	team := "unknown team"
	for line := range strings.SplitSeq(info, "\n") {
		if t, ok := strings.CutPrefix(line, "TeamIdentifier="); ok && t != "not set" {
			team = "team " + t
		}
	}
	return statusOK, "stable identity (" + team + ")"
}

// shellemit.go — shell code generation. Everything in this file writes text
// that the user's shell will eval, so it is injection-sensitive: every
// interpolated value must go through shellQuote, sanitizeEnvName, or
// sanitizeComment. Review changes here accordingly.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/mattn/go-isatty"
	"golang.org/x/text/unicode/norm"
)

const defaultShell = "/bin/sh"

// envInvalid matches anything that isn't a valid env-var character.
var envInvalid = regexp.MustCompile(`[^A-Z0-9_]`)

// execFunc wraps syscall.Exec so tests can intercept the subshell launch.
var execFunc = syscall.Exec

// shellBuiltins is the set of bash and zsh reserved words and builtins that a
// lazy function name must never take: a reserved word as a function name is
// a syntax error (or worse) when the stubs are eval'd, and a builtin would be
// shadowed. It also covers function names the shell calls by itself (zsh hook
// functions, the command-not-found handlers). Collisions are prefixed with
// "op_" (see stubFuncName).
var shellBuiltins = map[string]bool{
	// Reserved words (bash `compgen -k`, zsh `${(k)reswords}`).
	"if": true, "then": true, "else": true, "elif": true, "fi": true,
	"case": true, "esac": true, "for": true, "select": true, "while": true,
	"until": true, "do": true, "done": true, "in": true, "function": true,
	"time": true, "coproc": true, "foreach": true, "repeat": true, "end": true,
	"nocorrect": true, "declare": true, "export": true, "float": true,
	"integer": true, "local": true, "readonly": true, "typeset": true,
	// Builtins common to bash and zsh, plus the shell-specific ones a user is
	// likely to type.
	"alias": true, "autoload": true, "bg": true, "bind": true, "bindkey": true,
	"break": true, "builtin": true, "caller": true, "cd": true, "command": true,
	"compgen": true, "complete": true, "continue": true, "dirs": true,
	"disable": true, "disown": true, "echo": true, "emulate": true,
	"enable": true, "eval": true, "exec": true, "exit": true, "false": true,
	"fc": true, "fg": true, "functions": true, "getopts": true, "hash": true,
	"help": true, "history": true, "jobs": true, "kill": true, "let": true,
	"limit": true, "logout": true, "mapfile": true, "noglob": true,
	"popd": true, "print": true, "printf": true, "private": true, "pushd": true,
	"pwd": true, "r": true, "read": true, "readarray": true, "rehash": true,
	"return": true, "set": true, "setopt": true, "shift": true, "shopt": true,
	"source": true, "suspend": true, "test": true, "times": true, "trap": true,
	"true": true, "type": true, "ulimit": true, "umask": true, "unalias": true,
	"unfunction": true, "unhash": true, "unset": true, "unsetopt": true,
	"wait": true, "whence": true, "where": true, "which": true,
	"zmodload": true, "zle": true, "zstyle": true,
	// Functions the shell calls by itself: zsh hooks and the command-not-found
	// handlers of zsh and bash.
	"precmd": true, "preexec": true, "chpwd": true, "periodic": true,
	"zshaddhistory": true, "zshexit": true, "zsh_directory_name": true,
	"command_not_found_handler": true, "command_not_found_handle": true,
}

// deniedEnvNames are variables opload must never export or unset: they steer
// the shell itself (search path, prompt, startup files, locale, dynamic
// linker), show on every prompt, or redirect history. Matched on the exact
// name and on its upper-case form, so zsh's lower-case tied arrays (path,
// cdpath, fpath, ...) are covered too; the lower-case-only entries are zsh
// specials and the emitted functions' own locals. Prefixes (DYLD_, LD_, LC_)
// are in deniedEnvName.
var deniedEnvNames = map[string]bool{
	"PATH": true, "HOME": true, "SHELL": true, "USER": true, "LOGNAME": true,
	"TERM": true, "PWD": true, "OLDPWD": true, "IFS": true, "PS1": true,
	"PS0": true, "PS2": true, "PS3": true, "PS4": true, "PROMPT": true, "PROMPT_COMMAND": true,
	"ZDOTDIR": true, "BASH_ENV": true, "ENV": true, "LD_PRELOAD": true,
	"LD_LIBRARY_PATH": true, "TMPDIR": true, "LANG": true, "CDPATH": true,
	"FPATH": true, "MANPATH": true, "MAILPATH": true, "MODULE_PATH": true,
	"SHLVL": true, "UID": true, "EUID": true, "PPID": true,
	"RPROMPT": true, "RPROMPT2": true, "RPS1": true, "RPS2": true,
	"PROMPT2": true, "PROMPT3": true, "PROMPT4": true, "HISTFILE": true,
	"status": true, "pipestatus": true, "argv": true,
	// Locals of the emitted functions: an entry with one of these names would
	// be unset or overwritten by the function that is meant to export it.
	"__out": true, "__rc": true, "__v": true,
}

// deniedEnvName reports whether name must never be exported or unset by the
// emitted shell code. That goes for every variable an agent takes over from the
// shell that starts it: its value can end up in the launchd job's file.
func deniedEnvName(name string) bool {
	up := strings.ToUpper(name)
	return deniedEnvNames[name] || deniedEnvNames[up] ||
		strings.HasPrefix(up, "DYLD_") || strings.HasPrefix(up, "LC_") ||
		strings.HasPrefix(up, "LD_") || agentEnvAllowed(up)
}

// steeringEnvNames are variables that make other programs run a command, load
// code or trust another server, beyond those in deniedEnvNames. The list covers common cases and is not
// complete. It has whole names only: a secret may be called GIT_TOKEN.
var steeringEnvNames = map[string]bool{
	"GIT_SSH_COMMAND": true, "GIT_PAGER": true, "GIT_EDITOR": true,
	"GIT_SEQUENCE_EDITOR": true, "GIT_EXTERNAL_DIFF": true, "GIT_PROXY_COMMAND": true,
	"GIT_ASKPASS": true, "SSH_ASKPASS": true, "SUDO_ASKPASS": true,
	"EDITOR": true, "VISUAL": true, "PAGER": true, "MANPAGER": true,
	"LESSOPEN": true, "LESSCLOSE": true, "BROWSER": true,
	"NODE_OPTIONS": true, "PYTHONPATH": true, "PYTHONSTARTUP": true,
	"PERL5LIB": true, "PERL5OPT": true, "RUBYLIB": true, "RUBYOPT": true,
	"JAVA_TOOL_OPTIONS": true, "HTTP_PROXY": true, "HTTPS_PROXY": true,
	"NO_PROXY": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
}

// opToolNames are read by 1Password's `op`, which a shell may still use although
// opload does not: a new profile entry must not steer it either.
var opToolNames = map[string]bool{
	"OP_BIOMETRIC_UNLOCK_ENABLED": true, "OP_CACHE": true, "OP_CONFIG_DIR": true, "OP_CONNECT_HOST": true,
	"OP_CONNECT_TOKEN": true, "OP_DEBUG": true, "OP_FORMAT": true, "OP_INCLUDE_ARCHIVE": true,
	"OP_INJECT_NO_WARNING": true, "OP_ISO_TIMESTAMPS": true, "OP_RUN_NO_MASKING": true, "OP_SESSION": true,
	envServiceToken: true,
}

// deniedNewName reports whether opload must not give a new profile entry this
// name: a denied one, one that steers other programs, or one that `op` reads. An entry that is already in the
// profile stays in use unless deniedEnvName refuses it.
func deniedNewName(name string) bool {
	up := strings.ToUpper(name)
	return deniedEnvName(name) || steeringEnvNames[up] || opToolNames[up] || strings.HasPrefix(up, "OP_SESSION_")
}

// skipDenied reports whether name is a denied variable, warning on errOut
// when it is, so every export path skips it with the same message.
func skipDenied(errOut io.Writer, name string) bool {
	if !deniedEnvName(name) {
		return false
	}
	fmt.Fprintf(errOut, "opload: skipping %s: opload never exports or unsets that shell variable; rename the profile entry\n", name)
	return true
}

// stubFuncName maps a profile entry name to its lazy function name: the
// lower-case form, prefixed with "op_" when that would be a reserved word or
// builtin, or would shadow a command on $PATH (`eval "$(opload env)"` runs
// opload with the shell's own PATH, so this sees what the user will type).
// Prefixing, rather than skipping, keeps the stub usable under a predictable
// name while the real command keeps working.
func stubFuncName(envName string) string {
	name := strings.ToLower(envName)
	if shellBuiltins[name] {
		return "op_" + name
	}
	if _, err := exec.LookPath(name); err == nil {
		return "op_" + name
	}
	return name
}

// germanLetters writes German's own capitals as German does without them.
var germanLetters = strings.NewReplacer("Ä", "AE", "Ö", "OE", "Ü", "UE", "ẞ", "SS", "ß", "SS")

// plainLetters returns s in capitals and without accents: SCHLUESSEL for
// "Schlüssel", CAFE for "Café". Letters of other scripts stay as they are.
func plainLetters(s string) string {
	up := germanLetters.Replace(strings.ToUpper(norm.NFC.String(s)))
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(up))
}

func sanitizeEnvName(s string) string {
	up := envInvalid.ReplaceAllString(plainLetters(s), "_")
	var b strings.Builder
	prev := byte('_')
	for i := range len(up) {
		if up[i] == '_' && prev == '_' {
			continue
		}
		b.WriteByte(up[i])
		prev = up[i]
	}
	up = strings.TrimRight(b.String(), "_")
	if up == "" {
		return "OP_SECRET"
	}
	if up[0] >= '0' && up[0] <= '9' {
		up = "_" + up
	}
	return up
}

// shellQuote wraps a value in single quotes with the canonical POSIX escape.
// Returns an error for NUL bytes, which the shell parser cannot represent.
func shellQuote(s string) (string, error) {
	if strings.ContainsRune(s, 0) {
		return "", errors.New("value contains NUL byte; cannot represent in shell")
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'", nil
}

// sanitizeComment renders untrusted metadata safe for a single-line `#` shell
// comment: newlines (which would terminate the comment and let the remainder be
// parsed as shell) and other control characters are collapsed to spaces. Used
// for item titles and categories from op JSON.
func sanitizeComment(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || (r >= 0 && r < 0x20) || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// dedupName returns base, or base_2, base_3, ... — the first candidate not
// already in seen, which holds every name taken so far (so an existing
// base_2 is skipped, not reused). The chosen name is added to seen.
func dedupName(base string, seen map[string]int) string {
	name := base
	for n := 2; seen[name] > 0; n++ {
		name = fmt.Sprintf("%s_%d", base, n)
	}
	seen[name]++
	return name
}

func printExports(out, errOut io.Writer, exports []exportPair) error {
	n := 0
	for _, e := range exports {
		if skipDenied(errOut, e.Name) {
			continue
		}
		n++
		q, err := shellQuote(e.Value)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name, err)
		}
		fmt.Fprintf(out, "export %s=%s\n", e.Name, q)
	}
	if isatty.IsTerminal(os.Stdout.Fd()) {
		fmt.Fprintf(errOut, "loaded %d secret(s). If vars aren't set, you forgot: eval \"$(opload env --export)\"\n", n)
	} else {
		fmt.Fprintf(errOut, "loaded %d secret(s).\n", n)
	}
	return nil
}

// emitEnvStubs writes one lazy shell function per profile entry. Secret
// VALUES never appear in the output — each function resolves through
// `opload get`, which asks the agent; the agent's first resolve batch-fetches
// every stale profile entry in one batch.
//
// On first call a function exports the value as its UPPER_CASE env var and
// (when stdout is not a TTY) prints it for $() capture. Subsequent calls
// short-circuit on the set env var.
func emitEnvStubs(out, errOut io.Writer, entries []profileEntry) error {
	oploadBin, err := os.Executable()
	if err != nil {
		oploadBin = "opload"
	}
	qBin, err := shellQuote(oploadBin)
	if err != nil {
		return fmt.Errorf("quote opload binary path: %w", err)
	}

	fmt.Fprintln(out, "# opload env — lazy stubs; secrets resolve via the opload agent on demand.")
	fmt.Fprintln(out, "# Call directly to resolve + cache:   jira_pat        (silent, sets $JIRA_PAT)")
	fmt.Fprintln(out, `# Or inline to capture the value:     curl -H "Auth: $(jira_pat)"`)
	fmt.Fprintln(out, "# The first resolve fetches every stale profile secret in the agent in one batch.")
	fmt.Fprintln(out, "# A set env var always wins — after changing a secret in 1Password, run")
	fmt.Fprintln(out, "# `opload reload; opload-warm` (or `unset NAME; name` for a single one).")
	fmt.Fprintln(out)

	seen := make(map[string]int, len(entries))
	names := make([]string, 0, len(entries))
	envNames := make([]string, 0, len(entries))
	for _, e := range entries {
		// e.Name is validated against envNameRe at profile parse time, so it is
		// shell-safe by construction; quote defensively anyway where it is an
		// argument. The deny-list check runs here, not at parse time, so
		// hand-edited profiles are covered and the rest of the profile loads.
		if skipDenied(errOut, e.Name) {
			continue
		}
		baseName := stubFuncName(e.Name)
		if baseName != strings.ToLower(e.Name) {
			fmt.Fprintf(errOut, "opload: %s would shadow a shell keyword, builtin, or command; defining it as %s\n", strings.ToLower(e.Name), baseName)
		}
		name := dedupName(baseName, seen)

		qName, err := shellQuote(e.Name)
		if err != nil {
			return fmt.Errorf("quote env name %q: %w", e.Name, err)
		}

		fmt.Fprintf(out, "%s() { : OPLOAD-LAZY\n", name)
		fmt.Fprintf(out, "  if [ -n \"${%s:-}\" ]; then [ -t 1 ] || printf '%%s' \"$%s\"; return; fi\n", e.Name, e.Name)
		fmt.Fprintf(out, "  local __v\n")
		// The trailing x sentinel stops $() from stripping the value's own
		// trailing newlines (PEM/SSH keys), matching `opload get` byte for byte.
		fmt.Fprintf(out, "  __v=\"$(%s get %s && printf x)\" || return $?\n", qBin, qName)
		fmt.Fprintf(out, "  __v=\"${__v%%x}\"\n")
		fmt.Fprintf(out, "  export %s=\"$__v\"\n", e.Name)
		fmt.Fprintf(out, "  [ -t 1 ] || printf '%%s' \"$__v\"\n")
		fmt.Fprintf(out, "}\n\n")
		names = append(names, name)
		envNames = append(envNames, e.Name)
	}
	if len(names) == 0 {
		return errors.New("no functions emitted")
	}

	// The names are known here. To look for them in the shell instead takes a
	// program for each of its functions: a minute and more with bash completions.
	fmt.Fprintln(out, "# opload-list — print the names of the lazy functions above.")
	fmt.Fprintf(out, "opload-list() { printf '%%s\\n' %s; }\n", strings.Join(slices.Sorted(slices.Values(names)), " "))

	// `opload-warm` re-exports every profile variable in the CURRENT shell from
	// one `opload env --export` call: the agent reads each stale or missing entry
	// once, the helper evals the printed export lines. `env --export` exits
	// non-zero only when NOTHING is usable (agent unreachable, 1Password refuses);
	// the helper then returns that status before unsetting anything, so
	// previously exported values survive. On a partial failure it exits 0 after
	// warning about the failed entries on stderr; the good entries are exported
	// and the helper returns 1 naming each name that is still empty. The
	// assignment and the `local` are separate lines because in bash and zsh
	// `local x="$(cmd)"` hides cmd's exit status. envNames are envNameRe-validated
	// ([A-Za-z0-9_]), so they are safe to join unquoted; -v: a lower-case entry's
	// function shares its variable's name, and a bare `unset` in bash removes the
	// function when no such variable is set.
	fmt.Fprintln(out, "# opload-warm — fetch every stale or missing profile secret in one call,")
	fmt.Fprintln(out, "# then (re-)export every $ENV_VAR into this shell.")
	fmt.Fprintln(out, "opload-warm() {")
	fmt.Fprintln(out, "  local __out __rc=0")
	fmt.Fprintf(out, "  __out=\"$(%s env --export)\" || return $?\n", qBin)
	fmt.Fprintf(out, "  unset -v %s\n", strings.Join(envNames, " "))
	fmt.Fprintln(out, `  eval "$__out"`)
	for _, n := range envNames {
		fmt.Fprintf(out, "  [ -n \"${%s:-}\" ] || { echo 'opload-warm: %s not exported' >&2; __rc=1; }\n", n, n)
	}
	fmt.Fprintln(out, "  return $__rc")
	fmt.Fprintln(out, "}")

	fmt.Fprintf(errOut,
		"defined %d lazy function(s): %s\n"+
			"call a function directly to resolve + cache as $ENV_VAR (e.g. `%s` → $%s).\n"+
			"run `opload-warm` to fetch AND export all of them.\n",
		len(names), strings.Join(names, " "),
		names[0], envNames[0])
	return nil
}

func resolveShell() string {
	sh := os.Getenv("SHELL")
	if sh != "" {
		info, err := os.Stat(sh)
		if err == nil && !info.IsDir() {
			return sh
		}
	}
	return defaultShell
}

// execSubshell replaces the process with a shell whose environment is the
// current one minus every profile name (resolved or failed), plus each
// resolved pair exactly once. Denied names are never removed or added, so an
// inherited PATH etc. passes through untouched.
func execSubshell(errOut io.Writer, exports []exportPair, failed []string) error {
	sh := resolveShell()
	drop := make(map[string]bool, len(exports)+len(failed))
	for _, e := range exports {
		drop[e.Name] = true
	}
	for _, n := range failed {
		drop[n] = true
	}
	env := make([]string, 0, len(os.Environ())+len(exports))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if drop[name] && !deniedEnvName(name) {
			continue
		}
		env = append(env, kv)
	}
	names := make([]string, 0, len(exports))
	for _, e := range exports {
		if skipDenied(errOut, e.Name) {
			continue
		}
		env = append(env, e.Name+"="+e.Value)
		names = append(names, e.Name)
	}
	fmt.Fprintf(errOut, "launching subshell with %d secret(s) set: %s\nexit to unset.\n",
		len(names), strings.Join(names, " "))
	if err := execFunc(sh, []string{sh}, env); err != nil {
		return fmt.Errorf("exec %s: %w", sh, err)
	}
	return nil // unreachable
}

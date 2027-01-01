package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSanitizeEnvName(t *testing.T) {
	cases := map[string]string{
		"Jira PAT":                    "JIRA_PAT",
		"my-api--key":                 "MY_API_KEY",
		"123abc":                      "_123ABC",
		"":                            "OP_SECRET",
		"___":                         "OP_SECRET",
		"token!":                      "TOKEN",
		"a b\tc":                      "A_B_C",
		"ünïcode":                     "UENICODE",
		"-!token":                     "TOKEN", // leading separator runs collapse away
		"Größe":                       "GROESSE",
		"STRAẞE":                      "STRASSE",
		"Dávid Gógl":                  "DAVID_GOGL",
		"Scho\u0308n":                 "SCHOEN", // an umlaut in two characters
		"日本 key":                      "KEY",
		"Schlüssel für Köln – Büro 🔑": "SCHLUESSEL_FUER_KOELN_BUERO",
		"GitLab (deploy)":             "GITLAB_DEPLOY",
	}
	for in, want := range cases {
		if got := sanitizeEnvName(in); got != want {
			t.Errorf("sanitizeEnvName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"simple":      "'simple'",
		"with space":  "'with space'",
		"d'oh":        `'d'\''oh'`,
		"$(rm -rf /)": "'$(rm -rf /)'",
		"`cmd`":       "'`cmd`'",
		"new\nline":   "'new\nline'",
	}
	for in, want := range cases {
		got, err := shellQuote(in)
		if err != nil {
			t.Errorf("shellQuote(%q) error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := shellQuote("nul\x00byte"); err == nil {
		t.Error("shellQuote accepted NUL byte")
	}
}

func TestDedupName(t *testing.T) {
	seen := map[string]int{}
	if got := dedupName("a", seen); got != "a" {
		t.Errorf("first = %q", got)
	}
	if got := dedupName("a", seen); got != "a_2" {
		t.Errorf("second = %q", got)
	}
	if got := dedupName("a", seen); got != "a_3" {
		t.Errorf("third = %q", got)
	}

	// A suffixed name that is already taken is skipped, not reused.
	seen = map[string]int{"FOO": 1, "FOO_2": 1}
	if got := dedupName("FOO", seen); got != "FOO_3" {
		t.Errorf("with FOO_2 taken = %q, want FOO_3", got)
	}
	if got := dedupName("FOO", seen); got != "FOO_4" {
		t.Errorf("next = %q, want FOO_4", got)
	}
}

func TestEmitEnvStubs(t *testing.T) {
	entries := []profileEntry{
		{"JIRA_PAT", "op://W/a/credential"},
		{"CD", "op://W/b/password"}, // lowercase collides with the cd builtin
	}
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	s := out.String()

	for _, want := range []string{
		"jira_pat() { : OPLOAD-LAZY",
		"op_cd() { : OPLOAD-LAZY", // builtin guarded
		`export JIRA_PAT="$__v"`,
		"opload-warm() {",
		"opload-list() {",
		"unset -v JIRA_PAT CD",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
	// No refs or secret material in the output beyond names.
	if strings.Contains(s, "op://") {
		t.Errorf("emitted output leaks op:// refs:\n%s", s)
	}
	if !strings.Contains(errOut.String(), "defined 2 lazy function(s)") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestEmitEnvStubs_Empty(t *testing.T) {
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, nil); err == nil {
		t.Error("expected error for empty entries")
	}
}

// TestEmitEnvStubs_ShellE2E evals the emitted stubs in a real POSIX shell
// with a fake `opload` binary on PATH, and proves: lazy resolve on first
// call, env var export, short-circuit on second call (resolver called once).
func TestEmitEnvStubs_ShellE2E(t *testing.T) {
	shPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()

	// Fake opload: records invocations, prints a canned secret for `get`.
	countFile := filepath.Join(dir, "calls")
	fake := "#!/bin/sh\n" +
		"echo \"$@\" >> " + countFile + "\n" +
		"case \"$1\" in\n" +
		"get) printf 'sekrit-%s' \"$2\" ;;\n" +
		"warm) exit 0 ;;\n" +
		"esac\n"
	fakePath := filepath.Join(dir, "opload")
	if err := os.WriteFile(fakePath, []byte(fake), 0755); err != nil {
		t.Fatal(err)
	}

	// Emit stubs. os.Executable() inside emitEnvStubs points at the test
	// binary, so rewrite the resolver path to the fake.
	var out, errOut strings.Builder
	entries := []profileEntry{{"JIRA_PAT", "op://W/a/credential"}}
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfQ, err := shellQuote(self)
	if err != nil {
		t.Fatal(err)
	}
	fakeQ, err := shellQuote(fakePath)
	if err != nil {
		t.Fatal(err)
	}
	stubs := strings.ReplaceAll(out.String(), selfQ, fakeQ)

	// A direct call resolves + exports in THIS shell; $() capture runs in a
	// subshell, so it must be served from the already-exported var afterwards.
	script := stubs + `
jira_pat >/dev/null || { echo "FAIL direct call"; exit 1; }
[ "$JIRA_PAT" = "sekrit-JIRA_PAT" ] || { echo "FAIL export: $JIRA_PAT"; exit 1; }
v2="$(jira_pat)"
[ "$v2" = "sekrit-JIRA_PAT" ] || { echo "FAIL capture: $v2"; exit 1; }
echo OK
`
	cmd := exec.Command(shPath, "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	outBytes, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(outBytes), "OK") {
		t.Fatalf("shell harness failed: %v\n%s", err, outBytes)
	}

	// The resolver ran exactly once: the second call was served from the env var.
	calls, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(calls), "get JIRA_PAT"); n != 1 {
		t.Errorf("resolver called %d times, want 1:\n%s", n, calls)
	}
}

func TestShellBuiltinDenylist(t *testing.T) {
	for _, b := range []string{"cd", "echo", "export", "eval", "read", "test",
		"if", "then", "else", "elif", "fi", "case", "esac", "for", "select",
		"while", "until", "do", "done", "in", "function", "time", "coproc",
		"foreach", "repeat", "end", "nocorrect", "local", "typeset"} {
		if !shellBuiltins[b] {
			t.Errorf("builtin %q missing from denylist", b)
		}
	}
}

func TestSanitizeComment(t *testing.T) {
	in := "evil\ntitle\r; rm -rf /\x01"
	got := sanitizeComment(in)
	if strings.ContainsAny(got, "\n\r\x01") {
		t.Errorf("control chars survived: %q", got)
	}
}

func TestResolveShell(t *testing.T) {
	t.Setenv("SHELL", "/definitely/not/a/shell")
	if got := resolveShell(); got != defaultShell {
		t.Errorf("bogus $SHELL: got %q, want %q", got, defaultShell)
	}
	t.Setenv("SHELL", "")
	if got := resolveShell(); got != defaultShell {
		t.Errorf("empty $SHELL: got %q, want %q", got, defaultShell)
	}
}

func TestPrintExports(t *testing.T) {
	var out, errOut strings.Builder
	err := printExports(&out, &errOut, []exportPair{
		{"A", "plain"},
		{"B", "with 'quote'"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "export A='plain'\nexport B='with '\\''quote'\\'''\n"
	if out.String() != want {
		t.Errorf("got:\n%q\nwant:\n%q", out.String(), want)
	}
}

// env --export must skip shell-critical names, like the lazy stubs do.
func TestPrintExports_SkipsDenied(t *testing.T) {
	var out, errOut strings.Builder
	if err := printExports(&out, &errOut, []exportPair{{"PATH", "x"}, {"A", "v"}, {"LD_PRELOAD", "y"}}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "export A='v'\n" {
		t.Errorf("stdout = %q", out.String())
	}
	for _, want := range []string{"skipping PATH", "skipping LD_PRELOAD", "loaded 1 secret(s)"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr missing %q: %q", want, errOut.String())
		}
	}
}

// opload shell must skip shell-critical names too.
func TestExecSubshell_SkipsDenied(t *testing.T) {
	old := execFunc
	var gotEnv []string
	execFunc = func(_ string, _ []string, env []string) error { gotEnv = env; return nil }
	t.Cleanup(func() { execFunc = old })

	var errOut strings.Builder
	if err := execSubshell(&errOut, []exportPair{{"HOME", "/evil"}, {"A", "v"}}, nil); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(gotEnv, "HOME=/evil") {
		t.Error("HOME overridden in subshell env")
	}
	if !slices.Contains(gotEnv, "A=v") {
		t.Error("A missing from subshell env")
	}
	if s := errOut.String(); !strings.Contains(s, "skipping HOME") || !strings.Contains(s, "1 secret(s) set: A\n") {
		t.Errorf("stderr = %q", s)
	}
}

// A denied name that is also a profile entry (resolved or failed) is neither
// removed from nor added to the child environment: the inherited value passes
// through unchanged, exactly once.
func TestExecSubshell_DeniedInheritedUntouched(t *testing.T) {
	t.Setenv("TMPDIR", "/inherited/tmp")
	t.Setenv("PATH", "/inherited/bin")
	t.Setenv("A", "old")
	old := execFunc
	var gotEnv []string
	execFunc = func(_ string, _ []string, env []string) error { gotEnv = env; return nil }
	t.Cleanup(func() { execFunc = old })

	var errOut strings.Builder
	err := execSubshell(&errOut, []exportPair{{"TMPDIR", "/evil"}, {"A", "new"}}, []string{"PATH"})
	if err != nil {
		t.Fatal(err)
	}
	count := func(prefix string) (n int) {
		for _, kv := range gotEnv {
			if strings.HasPrefix(kv, prefix) {
				n++
			}
		}
		return n
	}
	for _, want := range []string{"TMPDIR=/inherited/tmp", "PATH=/inherited/bin", "A=new"} {
		name, _, _ := strings.Cut(want, "=")
		if !slices.Contains(gotEnv, want) || count(name+"=") != 1 {
			t.Errorf("want exactly one %q in env, got %d %s= entries", want, count(name+"="), name)
		}
	}
	if s := errOut.String(); !strings.Contains(s, "1 secret(s) set: A\n") {
		t.Errorf("stderr = %q", s)
	}
}

func FuzzShellQuote(f *testing.F) {
	for _, seed := range []string{"", "a", "d'oh", "$(x)", "`x`", "new\nline", "back\\slash"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		q, err := shellQuote(s)
		if err != nil {
			if strings.ContainsRune(s, 0) {
				return // NUL rejection is the contract
			}
			t.Fatalf("shellQuote(%q) unexpected error: %v", s, err)
		}
		if !strings.HasPrefix(q, "'") || !strings.HasSuffix(q, "'") {
			t.Errorf("not single-quoted: %q", q)
		}
	})
}

func FuzzSanitizeEnvName(f *testing.F) {
	for _, seed := range []string{"", "abc", "123", "___", "ünïcode", "a b-c.d"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got := sanitizeEnvName(s)
		if !envNameRe.MatchString(got) {
			t.Errorf("sanitizeEnvName(%q) = %q — not a valid env name", s, got)
		}
	})
}

func TestStubFuncName(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "aws"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cases := map[string]string{
		"JIRA_PAT": "jira_pat",
		"TIME":     "op_time",
		"WHILE":    "op_while",
		"Function": "op_function",
		"LOCAL":    "op_local", // reserved word in zsh
		"CD":       "op_cd",
		"AWS":      "op_aws", // external command on $PATH
	}
	for in, want := range cases {
		if got := stubFuncName(in); got != want {
			t.Errorf("stubFuncName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeniedEnvName(t *testing.T) {
	for _, n := range []string{"PATH", "path", "HOME", "IFS", "PS1", "ZDOTDIR",
		"BASH_ENV", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "LC_ALL", "lc_ctype",
		"TMPDIR", "LANG", "status"} {
		if !deniedEnvName(n) {
			t.Errorf("deniedEnvName(%q) = false, want true", n)
		}
	}
	for _, n := range []string{"JIRA_PAT", "PATH_TOKEN", "HOMEBREW_GITHUB_API_TOKEN", "STATUS", "aws"} {
		if deniedEnvName(n) {
			t.Errorf("deniedEnvName(%q) = true, want false", n)
		}
	}
}

// testShells lists the shells the emitted stubs must work in; missing ones are
// skipped by the callers.
var testShells = []string{"/bin/bash", "/opt/homebrew/bin/bash", "/bin/zsh"}

// fakeOpload describes the fake `opload` the emitted stubs run against: `get
// NAME` runs getBody (with $2 = NAME); `env --export` prints the text of
// export (build it with exportText so it has the real printExports format),
// writes exportStderr to stderr and exits with exportRC.
type fakeOpload struct {
	getBody      string
	export       string
	exportRC     int
	exportStderr string
}

// stubRun is what runFake observed: combined shell output, the fake's
// recorded invocations (one line per call) and the run's working directory.
type stubRun struct {
	out   string
	calls string
	dir   string
	err   error
}

// exportText renders pairs exactly as `opload env --export` prints them.
func exportText(t *testing.T, pairs []exportPair) string {
	t.Helper()
	var out strings.Builder
	if err := printExports(&out, io.Discard, pairs); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// runFake emits stubs for entries, points them at a fake opload built from
// spec, then runs script after the stubs in shell. The shell runs with its
// working directory set to a fresh temp dir, so a stray command cannot touch
// the project.
func runFake(t *testing.T, shell string, entries []profileEntry, spec fakeOpload, script string) stubRun {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "export.txt"), []byte(spec.export), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "export.err"), []byte(spec.exportStderr), 0600); err != nil {
		t.Fatal(err)
	}
	getBody := spec.getBody
	if getBody == "" {
		getBody = "echo 'fake opload: unexpected get' >&2; exit 99"
	}
	fake := "#!/bin/sh\n" +
		"echo \"$@\" >> " + filepath.Join(dir, "calls") + "\n" +
		"case \"$1\" in\n" +
		"get) " + getBody + " ;;\n" +
		"env) [ \"$2\" = --export ] || exit 64\n" +
		"  cat " + filepath.Join(dir, "export.txt") + "\n" +
		"  cat " + filepath.Join(dir, "export.err") + " >&2\n" +
		"  exit " + strconv.Itoa(spec.exportRC) + " ;;\n" +
		"*) echo \"fake opload: unexpected $1\" >&2; exit 98 ;;\n" +
		"esac\n"
	fakePath := filepath.Join(dir, "opload")
	if err := os.WriteFile(fakePath, []byte(fake), 0755); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfQ, err := shellQuote(self)
	if err != nil {
		t.Fatal(err)
	}
	fakeQ, err := shellQuote(fakePath)
	if err != nil {
		t.Fatal(err)
	}
	stubs := strings.ReplaceAll(out.String(), selfQ, fakeQ)
	args := []string{"-c", stubs + "\n" + script}
	if strings.HasSuffix(shell, "zsh") {
		args = append([]string{"-f"}, args...)
	}
	// Bounded: a reserved-word slip can make zsh spin forever during eval.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "BASH_ENV=", "ENV=")
	b, runErr := cmd.CombinedOutput()
	calls, readErr := os.ReadFile(filepath.Join(dir, "calls"))
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) { // no call, no file
		t.Fatal(readErr)
	}
	return stubRun{out: string(b), calls: string(calls), dir: dir, err: runErr}
}

// runStubs runs script against a fake whose `get` runs getBody; it returns
// combined output and the run error. For tests of the lazy functions.
func runStubs(t *testing.T, shell string, entries []profileEntry, getBody, script string) (string, error) {
	t.Helper()
	r := runFake(t, shell, entries, fakeOpload{getBody: getBody}, script)
	return r.out, r.err
}

func eachShell(t *testing.T, fn func(t *testing.T, shell string)) {
	for _, sh := range testShells {
		t.Run(strings.Trim(strings.ReplaceAll(sh, "/", "_"), "_"), func(t *testing.T) {
			if _, err := os.Stat(sh); err != nil {
				t.Skipf("%s not available", sh)
			}
			fn(t, sh)
		})
	}
}

// TestEmitEnvStubs_HostileNames: profile names that are reserved words,
// builtins, commands on $PATH, or shell-critical variables must still yield a
// script that parses and defines every other stub plus both helpers, and must
// never define a reserved word as a function or unset a denied variable.
func TestEmitEnvStubs_HostileNames(t *testing.T) {
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "aws"), []byte("#!/bin/sh\necho real-aws\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	entries := []profileEntry{
		{"TIME", "op://W/a/f"}, {"WHILE", "op://W/b/f"}, {"FUNCTION", "op://W/c/f"},
		{"UNTIL", "op://W/d/f"}, {"LOCAL", "op://W/e/f"}, {"AWS", "op://W/f/f"},
		{"PATH", "op://W/g/f"}, {"HOME", "op://W/h/f"}, {"path", "op://W/i/f"},
		{"LC_ALL", "op://W/j/f"}, {"DYLD_INSERT_LIBRARIES", "op://W/k/f"},
		{"JIRA_PAT", "op://W/l/f"},
	}
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for w := range shellBuiltins {
		if strings.Contains(s, "\n"+w+"() {") {
			t.Errorf("reserved word/builtin %q defined as a function:\n%s", w, s)
		}
	}
	for _, denied := range []string{"PATH", "HOME", "LC_ALL", "DYLD_INSERT_LIBRARIES"} {
		if strings.Contains(s, " "+denied+" ") || strings.Contains(s, " "+denied+"\n") ||
			strings.Contains(s, "export "+denied+"=") {
			t.Errorf("denied variable %s appears in emitted code:\n%s", denied, s)
		}
	}
	for _, want := range []string{"skipping PATH", "skipping HOME", "skipping path",
		"skipping LC_ALL", "time would shadow", "aws would shadow"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, errOut.String())
		}
	}

	eachShell(t, func(t *testing.T, shell string) {
		// Syntax check first: a reserved word slip is a parse error here.
		dir := t.TempDir()
		f := filepath.Join(dir, "stubs.sh")
		if err := os.WriteFile(f, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if b, err := exec.CommandContext(ctx, shell, "-n", f).CombinedOutput(); err != nil {
			t.Fatalf("%s -n: %v\n%s", shell, err, b)
		}
		script := `
for f in op_time op_while op_function op_until op_local op_aws jira_pat opload-warm opload-list; do
  typeset -f "$f" >/dev/null 2>&1 || { echo "FAIL undefined $f"; exit 1; }
done
[ "$(aws)" = real-aws ] || { echo "FAIL aws shadowed"; exit 1; }
opload-warm 2>/dev/null || { echo "FAIL warm"; exit 1; }
[ "$TIME" = sekrit-TIME ] || { echo "FAIL TIME=$TIME"; exit 1; }
[ "$HOME" != sekrit-HOME ] && [ -n "$HOME" ] || { echo "FAIL HOME=$HOME"; exit 1; }
case "$PATH" in *sekrit*|"") echo "FAIL PATH=$PATH"; exit 1 ;; esac
echo OK
`
		// The export text is what the real `opload env --export` prints; it
		// leaves out the denied names, like the helper does.
		pairs := make([]exportPair, 0, len(entries))
		for _, e := range entries {
			pairs = append(pairs, exportPair{e.Name, "sekrit-" + e.Name})
		}
		r := runFake(t, shell, entries, fakeOpload{export: exportText(t, pairs)}, script)
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
	})
}

// TestEmitEnvStubs_List: opload-list gives the names only, and starts no program
// for them. A shell with completions has a thousand functions of its own, and a
// program for each of those takes longer than the app's check waits.
func TestEmitEnvStubs_List(t *testing.T) {
	entries := []profileEntry{{"JIRA_PAT", "op://W/a/f"}, {"CD", "op://W/b/f"}, {"PATH", "op://W/c/f"}, {"AZURE_KEY", "op://W/d/f"}}
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, fakeOpload{}, "other() { echo jira; }\nPATH=/nonexistent\nopload-list")
		if want := "azure_key\njira_pat\nop_cd\n"; r.err != nil || r.out != want {
			t.Errorf("opload-list: %v, printed %q, want %q", r.err, r.out, want)
		}
	})
}

// TestEmitEnvStubs_WarmLowercaseName: a lower-case profile entry's function
// shares its variable's name; opload-warm must unset only the variable
// (`unset -v`), not delete its own stub.
func TestEmitEnvStubs_WarmLowercaseName(t *testing.T) {
	entries := []profileEntry{{"jira_pat", "op://W/a/f"}, {"GITLAB_TOKEN", "op://W/b/f"}}
	spec := fakeOpload{export: exportText(t, []exportPair{{"jira_pat", "sekrit-jira_pat"}, {"GITLAB_TOKEN", "sekrit-GITLAB_TOKEN"}})}
	script := `
opload-warm 2>/dev/null || { echo "FAIL warm"; exit 1; }
[ "$jira_pat" = sekrit-jira_pat ] || { echo "FAIL jira_pat=$jira_pat"; exit 1; }
[ "$GITLAB_TOKEN" = sekrit-GITLAB_TOKEN ] || { echo "FAIL GITLAB_TOKEN"; exit 1; }
typeset -f jira_pat >/dev/null 2>&1 || { echo "FAIL stub deleted"; exit 1; }
opload-warm 2>/dev/null || { echo "FAIL second warm"; exit 1; }
[ "$jira_pat" = sekrit-jira_pat ] || { echo "FAIL second jira_pat=$jira_pat"; exit 1; }
typeset -f jira_pat >/dev/null 2>&1 || { echo "FAIL stub deleted by second warm"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, spec, script)
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
	})
}

// TestEmitEnvStubs_TrailingNewlines: a secret ending in newlines (PEM/SSH
// keys) must be exported byte-for-byte as `opload get` printed it, and a
// failing `opload get` must still propagate its exit status.
func TestEmitEnvStubs_TrailingNewlines(t *testing.T) {
	entries := []profileEntry{{"SSH_KEY", "op://W/a/f"}, {"BROKEN", "op://W/b/f"}}
	getBody := `case "$2" in SSH_KEY) printf 'key\n\n' ;; *) exit 7 ;; esac`
	script := `
ssh_key >/dev/null || { echo "FAIL call"; exit 1; }
[ "${#SSH_KEY}" -eq 5 ] || { echo "FAIL len=${#SSH_KEY}"; exit 1; }
want="$(printf 'key\n\nx')"; want="${want%x}"
[ "$SSH_KEY" = "$want" ] || { echo "FAIL bytes"; exit 1; }
broken >/dev/null; rc=$?
[ "$rc" -eq 7 ] || { echo "FAIL rc=$rc"; exit 1; }
[ -z "${BROKEN+x}" ] || { echo "FAIL BROKEN exported"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		got, err := runStubs(t, shell, entries, getBody, script)
		if err != nil || !strings.Contains(got, "OK") {
			t.Fatalf("harness failed: %v\n%s", err, got)
		}
	})
}

// wantOneEnvExport is the fake's `calls` file after exactly one opload-warm:
// one `env --export`, no `get`, no `warm`.
const wantOneEnvExport = "env --export\n"

// TestEmitEnvStubs_WarmPartialFailure: one entry missing from the export must
// not keep opload-warm from exporting the others; the helper names the failed
// one, returns 1, and makes exactly one opload call.
func TestEmitEnvStubs_WarmPartialFailure(t *testing.T) {
	entries := []profileEntry{{"GOOD_ONE", "op://W/a/f"}, {"BAD_REF", "op://W/b/f"}, {"GOOD_TWO", "op://W/c/f"}}
	spec := fakeOpload{
		export:       exportText(t, []exportPair{{"GOOD_ONE", "sekrit-GOOD_ONE"}, {"GOOD_TWO", "sekrit-GOOD_TWO"}}),
		exportStderr: "opload: BAD_REF not exported: boom\n",
	}
	script := `
opload-warm; rc=$?
[ "$rc" -eq 1 ] || { echo "FAIL rc=$rc"; exit 1; }
[ "$GOOD_ONE" = sekrit-GOOD_ONE ] || { echo "FAIL GOOD_ONE=$GOOD_ONE"; exit 1; }
[ "$GOOD_TWO" = sekrit-GOOD_TWO ] || { echo "FAIL GOOD_TWO=$GOOD_TWO"; exit 1; }
[ -z "${BAD_REF+x}" ] || { echo "FAIL BAD_REF exported"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, spec, script)
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
		if !strings.Contains(r.out, "opload-warm: BAD_REF not exported\n") {
			t.Errorf("stderr does not name BAD_REF:\n%s", r.out)
		}
		for _, n := range []string{"GOOD_ONE", "GOOD_TWO"} {
			if strings.Contains(r.out, "opload-warm: "+n+" not exported") {
				t.Errorf("stderr blames %s:\n%s", n, r.out)
			}
		}
		if r.calls != wantOneEnvExport {
			t.Errorf("opload calls = %q, want %q", r.calls, wantOneEnvExport)
		}
	})
}

// TestEmitEnvStubs_WarmTotalFailure: when `env --export` fails (agent
// unreachable, signed out) the helper returns its status before unsetting
// anything, so previously exported values survive.
func TestEmitEnvStubs_WarmTotalFailure(t *testing.T) {
	entries := []profileEntry{{"GOOD_ONE", "op://W/a/f"}, {"GOOD_TWO", "op://W/b/f"}}
	spec := fakeOpload{exportRC: 3, exportStderr: "opload: agent unreachable\n"}
	script := `
export GOOD_ONE=old
opload-warm 2>/dev/null; rc=$?
[ "$rc" -eq 3 ] || { echo "FAIL rc=$rc"; exit 1; }
[ "$GOOD_ONE" = old ] || { echo "FAIL GOOD_ONE=$GOOD_ONE"; exit 1; }
[ -z "${GOOD_TWO+x}" ] || { echo "FAIL GOOD_TWO appeared"; exit 1; }
export GOOD_TWO=old2
opload-warm 2>/dev/null; rc=$?
[ "$rc" -eq 3 ] || { echo "FAIL second rc=$rc"; exit 1; }
[ "$GOOD_ONE" = old ] && [ "$GOOD_TWO" = old2 ] || { echo "FAIL values GOOD_ONE=$GOOD_ONE GOOD_TWO=$GOOD_TWO"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, spec, script)
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
		if want := wantOneEnvExport + wantOneEnvExport; r.calls != want {
			t.Errorf("opload calls = %q, want %q", r.calls, want)
		}
	})
}

// TestCancelledLoad_ShellGetsNothing: a cancel that ends the load of a terminal
// command leaves it with the text on stderr, an empty stdout and a failure, also
// when one of the values was held. opload-warm, given exactly that, leaves the
// variables of the shell alone.
func TestCancelledLoad_ShellGetsNothing(t *testing.T) {
	srv := newTestServer(t, "GOOD_ONE=op://W/a/f", "GOOD_TWO=op://W/b/f")
	srv.logOut = io.Discard
	stubAgent(t, srv)
	var exported fakeOpload
	for _, args := range [][]string{{"get", "GOOD_TWO"}, {"env", "--export"}} {
		stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value", "op://W/b/f": "dummy-value"})
		srv.handle(agentRequest{Op: agentOpWarm})
		cancelForget(srv, "op://W/a/f")
		stubOp(t, func(...string) ([]byte, error) {
			cancelWant(t, srv, true)
			return []byte("dummy-value\n"), nil
		})
		var out, errOut strings.Builder
		err := run(args, &out, &errOut)
		if err == nil || exitCodeOf(err) == 0 {
			t.Fatalf("%v: err = %v, want a failure", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%v: %d bytes on stdout, want none", args, out.Len())
		}
		text := errOut.String() + err.Error() + "\n" // main prints the error to stderr
		if !strings.Contains(text, cancelText) || strings.Contains(text, "dummy-value") {
			t.Errorf("%v: stderr = %q", args, text)
		}
		exported = fakeOpload{exportStderr: text, exportRC: exitCodeOf(err)}
	}

	entries := []profileEntry{{"GOOD_ONE", "op://W/a/f"}, {"GOOD_TWO", "op://W/b/f"}}
	script := `
export GOOD_ONE=old
opload-warm; rc=$?
[ "$rc" -ne 0 ] || { echo "FAIL rc=$rc"; exit 1; }
[ "$GOOD_ONE" = old ] || { echo "FAIL GOOD_ONE=$GOOD_ONE"; exit 1; }
[ -z "${GOOD_TWO+x}" ] || { echo "FAIL GOOD_TWO appeared"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, exported, script)
		if r.err != nil || !strings.Contains(r.out, "OK") || !strings.Contains(r.out, cancelText) {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
	})
}

// TestEmitEnvStubs_WarmReplacesStale: a variable exported beforehand takes the
// new value; one whose entry is missing from the export is unset; a variable
// that is not a profile entry is left alone.
func TestEmitEnvStubs_WarmReplacesStale(t *testing.T) {
	entries := []profileEntry{{"A_VAL", "op://W/a/f"}, {"B_GONE", "op://W/b/f"}}
	spec := fakeOpload{export: exportText(t, []exportPair{{"A_VAL", "new"}})}
	script := `
export A_VAL=old B_GONE=old UNRELATED=keep
opload-warm 2>/dev/null; rc=$?
[ "$rc" -eq 1 ] || { echo "FAIL rc=$rc"; exit 1; }
[ "$A_VAL" = new ] || { echo "FAIL A_VAL=$A_VAL"; exit 1; }
[ -z "${B_GONE+x}" ] || { echo "FAIL B_GONE=$B_GONE"; exit 1; }
[ "$UNRELATED" = keep ] || { echo "FAIL UNRELATED=$UNRELATED"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, spec, script)
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
	})
}

// TestEmitEnvStubs_WarmHostileValues: values full of shell syntax come back
// byte for byte and nothing in them runs.
func TestEmitEnvStubs_WarmHostileValues(t *testing.T) {
	values := []string{
		"it's",
		`say "hi"`,
		"$(touch PWNED)",
		"`touch PWNED`",
		"x; touch PWNED2",
		"line1\nline2",
		"text\n\n",
		"-n",
		"-n x\n",
		" a \t b\t",
		"*?[a-z]",
		`ends with \`,
		"héllo ✓ 日本",
	}
	var entries []profileEntry
	var pairs []exportPair
	var script strings.Builder
	script.WriteString("opload-warm 2>/dev/null; rc=$?\n[ \"$rc\" -eq 0 ] || { echo \"FAIL rc=$rc\"; exit 1; }\n")
	for i, v := range values {
		name := "HOSTILE_" + strconv.Itoa(i)
		entries = append(entries, profileEntry{name, "op://W/a/f"})
		pairs = append(pairs, exportPair{name, v})
		script.WriteString("printf '%s' \"$" + name + "\" > out_" + name + "\n")
	}
	script.WriteString("echo OK\n")
	spec := fakeOpload{export: exportText(t, pairs)}
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, spec, script.String())
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
		for i, want := range values {
			got, err := os.ReadFile(filepath.Join(r.dir, "out_HOSTILE_"+strconv.Itoa(i)))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("value %d = %q, want %q", i, got, want)
			}
		}
		m, err := filepath.Glob(filepath.Join(r.dir, "PWNED*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(m) > 0 {
			t.Errorf("a value was executed: %v", m)
		}
		if r.calls != wantOneEnvExport {
			t.Errorf("opload calls = %q, want %q", r.calls, wantOneEnvExport)
		}
	})
}

// TestEmitEnvStubs_WarmTwice: a second opload-warm in the same shell works and
// costs exactly one more invocation.
func TestEmitEnvStubs_WarmTwice(t *testing.T) {
	entries := []profileEntry{{"A_VAL", "op://W/a/f"}, {"B_VAL", "op://W/b/f"}}
	spec := fakeOpload{export: exportText(t, []exportPair{{"A_VAL", "a"}, {"B_VAL", "b"}})}
	script := `
opload-warm 2>/dev/null || { echo "FAIL first"; exit 1; }
opload-warm 2>/dev/null || { echo "FAIL second"; exit 1; }
[ "$A_VAL$B_VAL" = ab ] || { echo "FAIL values"; exit 1; }
echo OK
`
	eachShell(t, func(t *testing.T, shell string) {
		r := runFake(t, shell, entries, spec, script)
		if r.err != nil || !strings.Contains(r.out, "OK") {
			t.Fatalf("harness failed: %v\n%s", r.err, r.out)
		}
		if want := wantOneEnvExport + wantOneEnvExport; r.calls != want {
			t.Errorf("opload calls = %q, want %q", r.calls, want)
		}
	})
}

// Names that steer the shell, load code into every process, or are read back
// by opload itself must never be exported from a profile entry.
func TestDeniedEnvName_ReservedNames(t *testing.T) {
	for _, n := range []string{
		"LD_AUDIT", "ld_audit", "LD_DEBUG",
		"PS0", "ps0", "RPROMPT", "RPROMPT2", "RPS1", "RPS2", "PROMPT2", "PROMPT3", "PROMPT4", "HISTFILE", "histfile",
		"OPLOAD_PROFILE", "opload_profile", "OPLOAD_CACHE_TTL", "OPLOAD_RUNTIME_DIR", "OPLOAD_OP_BIN", "OPLOAD_AUDIT_LOG",
	} {
		if !deniedEnvName(n) {
			t.Errorf("deniedEnvName(%q) = false, want true", n)
		}
	}
}

// Names that merely contain a denied string stay exportable.
func TestDeniedEnvName_SimilarNamesAllowed(t *testing.T) {
	for _, n := range []string{"LDAP_PASSWORD", "MY_LD_FLAG", "OPLOADER_TOKEN", "MY_HISTFILE", "PROMPT_TOKEN", "LD", "OPLOAD", "JIRA_PAT", "MY_OPLOAD_KEY", "NOT_LD_PRELOADED", "PS", "PS00"} {
		if deniedEnvName(n) {
			t.Errorf("deniedEnvName(%q) = true, want false", n)
		}
	}
}

// Every name denied before the reserved-name change is still denied.
func TestDeniedEnvName_PreviousDenialsKept(t *testing.T) {
	for _, n := range []string{
		"PATH", "HOME", "SHELL", "USER", "LOGNAME", "TERM", "PWD", "OLDPWD", "IFS",
		"PS1", "PS2", "PS3", "PS4", "PROMPT", "PROMPT_COMMAND", "ZDOTDIR", "BASH_ENV",
		"ENV", "LD_PRELOAD", "LD_LIBRARY_PATH", "TMPDIR", "LANG", "CDPATH", "FPATH",
		"MANPATH", "MAILPATH", "MODULE_PATH", "SHLVL", "UID", "EUID", "PPID",
		"status", "pipestatus", "argv", "path", "DYLD_INSERT_LIBRARIES", "dyld_library_path",
		"LC_ALL", "lc_ctype",
	} {
		if !deniedEnvName(n) {
			t.Errorf("deniedEnvName(%q) = false, want true", n)
		}
	}
}

var shellHookNames = []string{
	"precmd", "preexec", "chpwd", "periodic", "zshaddhistory", "zshexit",
	"command_not_found_handler", "command_not_found_handle", "zsh_directory_name",
}

// A function named after a hook the shell calls by itself would run on every
// prompt, directory change or command, so those names get the op_ prefix.
func TestStubFuncName_ShellHooks(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no command may stand in for the builtin check
	for _, h := range shellHookNames {
		if got, want := stubFuncName(strings.ToUpper(h)), "op_"+h; got != want {
			t.Errorf("stubFuncName(%q) = %q, want %q", strings.ToUpper(h), got, want)
		}
	}
}

func TestEmitEnvStubs_HookNameGetsPrefix(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, []profileEntry{{"PRECMD", "op://W/a/f"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "\nop_precmd() { : OPLOAD-LAZY") {
		t.Errorf("op_precmd not defined:\n%s", out.String())
	}
	if strings.Contains(out.String(), "\nprecmd()") {
		t.Errorf("precmd defined as a function:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "precmd would shadow a shell keyword, builtin, or command; defining it as op_precmd") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// Newly denied names are skipped with the usual warning on every export path,
// and a normal entry in the same profile is still handled.
func TestNewlyDeniedNames_SkippedOnEveryPath(t *testing.T) {
	denied := []string{"OPLOAD_RUNTIME_DIR", "LD_AUDIT"}

	t.Run("emitEnvStubs", func(t *testing.T) {
		entries := []profileEntry{{"OPLOAD_RUNTIME_DIR", "op://W/a/f"}, {"LD_AUDIT", "op://W/b/f"}, {"JIRA_PAT", "op://W/c/f"}}
		var out, errOut strings.Builder
		if err := emitEnvStubs(&out, &errOut, entries); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "\njira_pat() { : OPLOAD-LAZY") {
			t.Errorf("jira_pat not defined:\n%s", out.String())
		}
		for _, n := range denied {
			if strings.Contains(out.String(), "export "+n+"=") || strings.Contains(out.String(), strings.ToLower(n)+"() {") {
				t.Errorf("%s appears in emitted code:\n%s", n, out.String())
			}
			if !strings.Contains(errOut.String(), "opload: skipping "+n+": opload never exports or unsets that shell variable; rename the profile entry\n") {
				t.Errorf("stderr missing skip warning for %s: %q", n, errOut.String())
			}
		}
	})

	t.Run("printExports", func(t *testing.T) {
		var out, errOut strings.Builder
		err := printExports(&out, &errOut, []exportPair{{"OPLOAD_RUNTIME_DIR", "x"}, {"LD_AUDIT", "y"}, {"A", "v"}})
		if err != nil {
			t.Fatal(err)
		}
		if out.String() != "export A='v'\n" {
			t.Errorf("stdout = %q", out.String())
		}
		for _, n := range denied {
			if !strings.Contains(errOut.String(), "skipping "+n+":") {
				t.Errorf("stderr missing skip warning for %s: %q", n, errOut.String())
			}
		}
	})

	t.Run("execSubshell", func(t *testing.T) {
		old := execFunc
		var gotEnv []string
		execFunc = func(_ string, _ []string, env []string) error { gotEnv = env; return nil }
		t.Cleanup(func() { execFunc = old })
		var errOut strings.Builder
		err := execSubshell(&errOut, []exportPair{{"OPLOAD_RUNTIME_DIR", "/evil"}, {"LD_AUDIT", "/evil.so"}, {"A", "v"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(gotEnv, "OPLOAD_RUNTIME_DIR=/evil") || slices.Contains(gotEnv, "LD_AUDIT=/evil.so") {
			t.Error("denied name exported into the subshell")
		}
		if !slices.Contains(gotEnv, "A=v") {
			t.Error("A missing from subshell env")
		}
		for _, n := range denied {
			if !strings.Contains(errOut.String(), "skipping "+n+":") {
				t.Errorf("stderr missing skip warning for %s: %q", n, errOut.String())
			}
		}
		if !strings.Contains(errOut.String(), "1 secret(s) set: A\n") {
			t.Errorf("stderr = %q", errOut.String())
		}
	})
}

// emitForGolden emits stubs for entries with the opload binary path replaced by
// the placeholder 'BIN', so the text is the same on every machine.
func emitForGolden(t *testing.T, entries []profileEntry) string {
	t.Helper()
	t.Setenv("PATH", t.TempDir()) // no command on $PATH may rename a stub
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfQ, err := shellQuote(self)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(out.String(), selfQ, "'BIN'")
}

// goldenStubsBeforeWarm pins the emitted text up to the opload-warm helper:
// the header (including the `reload; opload-warm` recipe) and the stubs. It must
// stay byte-identical.
const goldenStubsBeforeWarm = "# opload env — lazy stubs; secrets resolve via the opload agent on demand.\n" +
	"# Call directly to resolve + cache:   jira_pat        (silent, sets $JIRA_PAT)\n" +
	"# Or inline to capture the value:     curl -H \"Auth: $(jira_pat)\"\n" +
	"# The first resolve fetches every stale profile secret in the agent in one batch.\n" +
	"# A set env var always wins — after changing a secret in 1Password, run\n" +
	"# `opload reload; opload-warm` (or `unset NAME; name` for a single one).\n" +
	"\n" +
	"jira_pat() { : OPLOAD-LAZY\n" +
	"  if [ -n \"${JIRA_PAT:-}\" ]; then [ -t 1 ] || printf '%s' \"$JIRA_PAT\"; return; fi\n" +
	"  local __v\n" +
	"  __v=\"$('BIN' get 'JIRA_PAT' && printf x)\" || return $?\n" +
	"  __v=\"${__v%x}\"\n" +
	"  export JIRA_PAT=\"$__v\"\n" +
	"  [ -t 1 ] || printf '%s' \"$__v\"\n" +
	"}\n" +
	"\n" +
	"jira_two() { : OPLOAD-LAZY\n" +
	"  if [ -n \"${jira_two:-}\" ]; then [ -t 1 ] || printf '%s' \"$jira_two\"; return; fi\n" +
	"  local __v\n" +
	"  __v=\"$('BIN' get 'jira_two' && printf x)\" || return $?\n" +
	"  __v=\"${__v%x}\"\n" +
	"  export jira_two=\"$__v\"\n" +
	"  [ -t 1 ] || printf '%s' \"$__v\"\n" +
	"}\n" +
	"\n" +
	"# opload-list — print the names of the lazy functions above.\n" +
	"opload-list() { printf '%s\\n' jira_pat jira_two; }\n"

func TestEmitEnvStubs_RestIsByteIdentical(t *testing.T) {
	s := emitForGolden(t, []profileEntry{{"JIRA_PAT", "op://W/a/f"}, {"jira_two", "op://W/b/f"}})
	head, _, ok := strings.Cut(s, "# opload-warm — ")
	if !ok {
		t.Fatalf("no opload-warm comment in output:\n%s", s)
	}
	if head != goldenStubsBeforeWarm {
		t.Errorf("text before opload-warm changed:\n got %q\nwant %q", head, goldenStubsBeforeWarm)
	}
	// reload exits 1 on a partial failure; && would then skip opload-warm.
	if strings.Contains(s, "reload &&") {
		t.Errorf("emitted text chains opload-warm after reload with &&:\n%s", s)
	}
}

// The helper text itself, for a two-entry profile: one `env --export` into a
// local (assignment on its own line so the status is not hidden), return before
// unsetting when it fails, unset, eval, then check every name.
func TestEmitEnvStubs_WarmHelperText(t *testing.T) {
	s := emitForGolden(t, []profileEntry{{"JIRA_PAT", "op://W/a/f"}, {"jira_two", "op://W/b/f"}})
	_, tail, ok := strings.Cut(s, "\nopload-warm() {\n")
	if !ok {
		t.Fatalf("no opload-warm function in output:\n%s", s)
	}
	want := "  local __out __rc=0\n" +
		"  __out=\"$('BIN' env --export)\" || return $?\n" +
		"  unset -v JIRA_PAT jira_two\n" +
		"  eval \"$__out\"\n" +
		"  [ -n \"${JIRA_PAT:-}\" ] || { echo 'opload-warm: JIRA_PAT not exported' >&2; __rc=1; }\n" +
		"  [ -n \"${jira_two:-}\" ] || { echo 'opload-warm: jira_two not exported' >&2; __rc=1; }\n" +
		"  return $__rc\n" +
		"}\n"
	if tail != want {
		t.Errorf("opload-warm body:\n got %q\nwant %q", tail, want)
	}
}

// The emitted functions use __v, __out and __rc as locals; a profile entry
// with one of those names must be skipped, not exported through them.
func TestDeniedEnvName_EmittedLocals(t *testing.T) {
	for _, n := range []string{"__out", "__rc", "__v"} {
		if !deniedEnvName(n) {
			t.Errorf("%s is a local of the emitted functions and must be denied", n)
		}
	}
	for _, n := range []string{"__OUT", "__other", "_v", "out", "rc"} {
		if deniedEnvName(n) {
			t.Errorf("%s must stay exportable", n)
		}
	}
	var out, errOut strings.Builder
	entries := []profileEntry{{"__out", "op://W/a/f"}, {"__rc", "op://W/b/f"}, {"TOKEN", "op://W/c/f"}}
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "unset -v __out") || strings.Contains(out.String(), "${__rc:-}") ||
		!strings.Contains(out.String(), "unset -v TOKEN\n") {
		t.Errorf("helper must list only TOKEN:\n%s", out.String())
	}
}

// The list of steering names is explicit: a secret may have a similar name.
func TestDeniedNewName_SimilarNamesAllowed(t *testing.T) {
	for _, n := range []string{"GIT_TOKEN", "GIT_PASSWORD", "GITLAB_TOKEN", "BROWSERSTACK_KEY", "PYTHON_TOKEN", "JAVA_KEYSTORE_PASSWORD", "MY_PAGER"} {
		if deniedNewName(n) {
			t.Errorf("%s must be accepted", n)
		}
	}
}

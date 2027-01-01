package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestParseProfile(t *testing.T) {
	content := `
# a comment
JIRA_PAT=op://Work/abc123/credential
export GITLAB_TOKEN=op://Work/def456/token

QUOTED="op://Work/ghi789/api key"
SINGLE='op://Work/jkl012/password'
`
	entries, err := parseProfile(content)
	if err != nil {
		t.Fatal(err)
	}
	want := []profileEntry{
		{"JIRA_PAT", "op://Work/abc123/credential"},
		{"GITLAB_TOKEN", "op://Work/def456/token"},
		{"QUOTED", "op://Work/ghi789/api key"},
		{"SINGLE", "op://Work/jkl012/password"},
	}
	if len(entries) != len(want) {
		t.Fatalf("got %d entries, want %d", len(entries), len(want))
	}
	for i, w := range want {
		if entries[i] != w {
			t.Errorf("entry %d = %+v, want %+v", i, entries[i], w)
		}
	}
}

func TestParseProfile_Errors(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{"empty", "", "no entries"},
		{"comments only", "# nothing\n", "no entries"},
		{"no equals", "JIRA_PAT op://x/y/z\n", "expected NAME=op://"},
		{"bad name", "2BAD=op://Work/a/b\n", "invalid env var name"},
		{"bad name chars", "A-B=op://Work/a/b\n", "invalid env var name"},
		{"not an op ref", "GOOD=plainvalue\n", "must start with op://"},
		{"too few components", "GOOD=op://Work/only\n", "vault/item/field"},
		{"duplicate", "A=op://W/a/b\nA=op://W/c/d\n", "duplicate entry for A"},
		{"control chars", "A=op://W/a/b\x01c\n", "control characters"},
		{"otp ref", "CODE=op://W/a/one-time password?attribute=otp\n", "one-time-password"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseProfile(tc.content)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadProfile_MissingFile(t *testing.T) {
	t.Setenv("OPLOAD_PROFILE", filepath.Join(t.TempDir(), "nope.env"))
	_, err := loadProfile()
	if err == nil || !strings.Contains(err.Error(), "opload init") {
		t.Errorf("err = %v, want init hint", err)
	}
}

// profileMergeAll writes entries to the profile at profilePath the way a caller
// that has just read it would: a name already there is replaced, any other added.
func profileMergeAll(entries []profileEntry, comments map[string]string) (path string, added, replaced int, err error) {
	path, err = profilePath()
	if err != nil {
		return "", 0, 0, err
	}
	added, replaced, err = mergeProfileEntries(path, func(current []profileEntry) ([]profileChange, error) {
		prev := make(map[string]string, len(current))
		for _, e := range current {
			prev[e.Name] = e.Ref
		}
		changes := make([]profileChange, 0, len(entries))
		for _, e := range entries {
			changes = append(changes, profileChange{Name: e.Name, Ref: e.Ref, PrevRef: prev[e.Name], Comment: comments[e.Name]})
		}
		return changes, nil
	})
	return path, added, replaced, err
}

func TestMergeProfileEntries_CreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)

	gotPath, added, replaced, err := profileMergeAll(
		[]profileEntry{{"JIRA_PAT", "op://Work/abc/credential"}},
		map[string]string{"JIRA_PAT": "Jira PAT  [api_credential]"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != path || added != 1 || replaced != 0 {
		t.Errorf("path=%q added=%d replaced=%d", gotPath, added, replaced)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, "# Jira PAT  [api_credential]\nJIRA_PAT=op://Work/abc/credential\n") {
		t.Errorf("profile content:\n%s", s)
	}
	// Round-trips through the parser.
	if _, err := loadProfile(); err != nil {
		t.Errorf("written profile does not parse: %v", err)
	}
}

func TestMergeProfileEntries_ReplacesAndPreserves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	existing := `# my precious comment
KEEP_ME=op://Work/keep/password

# old comment for jira
JIRA_PAT=op://Work/old/credential
`
	if err := os.WriteFile(path, []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}

	_, added, replaced, err := profileMergeAll(
		[]profileEntry{
			{"JIRA_PAT", "op://Work/new/credential"},
			{"FRESH", "op://Work/fresh/token"},
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 || replaced != 1 {
		t.Errorf("added=%d replaced=%d, want 1/1", added, replaced)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{
		"# my precious comment",
		"KEEP_ME=op://Work/keep/password",
		"# old comment for jira",
		"JIRA_PAT=op://Work/new/credential",
		"FRESH=op://Work/fresh/token",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "op://Work/old/credential") {
		t.Errorf("old ref survived:\n%s", s)
	}
}

func TestMergeProfileEntries_QuotesSpacedRefs(t *testing.T) {
	t.Setenv("OPLOAD_PROFILE", filepath.Join(t.TempDir(), "profile.env"))
	_, _, _, err := profileMergeAll(
		[]profileEntry{{"SPACED", "op://Work/item/api key"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	if entries[0].Ref != "op://Work/item/api key" {
		t.Errorf("ref round-trip = %q", entries[0].Ref)
	}
}

func TestParseTTL(t *testing.T) {
	if d, err := parseTTL("45m"); err != nil || d != 45*time.Minute {
		t.Errorf("45m: %v, %v", d, err)
	}
	for _, v := range []string{"-1h", "0s", "bogus", ""} {
		if _, err := parseTTL(v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

// The value can come from a file, so no TTL error repeats it.
func TestParseTTL_ErrorHidesValue(t *testing.T) {
	for _, v := range []string{"LEAK-MARKER", "-77h", "0s"} {
		if _, err := parseTTL(v); err == nil || strings.Contains(err.Error(), v) {
			t.Errorf("err = %v, want one without the value", err)
		}
	}
}

func TestProfileTitles(t *testing.T) {
	for _, tc := range []struct{ name, comment, want string }{
		{"form of init", "# GitLab deploy token  [api_credential]", "GitLab deploy token"},
		{"one character", "# x  [login]", "x"},
		{"brackets and two spaces in the title", "# a  [b] c  [login]", "a  [b] c"},
		{"80 characters", "# " + strings.Repeat("é", 80) + "  [login]", strings.Repeat("é", 80)},
		{"81 characters", "# " + strings.Repeat("é", 81) + "  [login]", ""},
		{"escape sequence", "# a\x1b[31mb  [login]", ""},
		{"tab", "# a\tb  [login]", ""},
		{"C1 control character", "# a\u009bb  [login]", ""},
		{"bidirectional override", "# a\u202eb  [login]", ""},
		{"invalid UTF-8", "# a\xffb  [login]", ""},
		{"written with a variation selector", "# \u2764\ufe0f x \ufe0f  [login]", "\u2764 x"},
		{"one space before the bracket", "# a [login]", ""},
		{"three spaces before the bracket", "# a   [login]", ""},
		{"two spaces after the #", "#  a  [login]", ""},
		{"no space after the #", "#a  [login]", ""},
		{"indented", " # a  [login]", ""},
		{"no title", "#   [login]", ""},
		{"no brackets", "# a  login", ""},
		{"empty brackets", "# a  []", ""},
		{"category init does not write", "# a  [Hunter2]", ""},
		{"text after the bracket", "# a  [login] b", ""},
		{"space after the bracket", "# a  [login] ", ""},
		{"blank line between", "# a  [login]\n", ""},
		{"other comment between", "# a  [login]\n# b", ""},
		{"above another entry", "# a  [login]\nOTHER=op://W/o/f", ""},
	} {
		for _, entry := range []string{"A=op://W/a/f", `  export A = "op://W/a/f"`} {
			if got := profileTitles(tc.comment + "\n" + entry + "\n")["A"]; got != tc.want {
				t.Errorf("%s, %s: title = %q, want %q", tc.name, entry, got, tc.want)
			}
		}
	}
}

func TestValidateSecretRef(t *testing.T) {
	valid := []string{
		"op://Work/abc123/credential",
		"op://My Vault/item id/section/field",
		"op://W/i/api key",
	}
	for _, ref := range valid {
		if err := validateSecretRef(ref); err != nil {
			t.Errorf("validateSecretRef(%q) = %v, want nil", ref, err)
		}
	}
	invalid := []string{
		"",
		"http://example.com",
		"op://Work/item",   // too few components
		"op://Work//field", // empty component
		"op://W/i/f\nx",    // control char
		"op://" + strings.Repeat("a/", 2000) + "b", // too long
	}
	for _, ref := range invalid {
		if err := validateSecretRef(ref); err == nil {
			t.Errorf("validateSecretRef(%q) = nil, want error", ref)
		}
	}
}

func TestParseProfile_OTPRefs(t *testing.T) {
	for _, q := range []string{
		"?attribute=otp", "?attr=otp", "?ATTRIBUTE=OTP", "?ssh-format=openssh&attribute=otp",
		"?attribute=%6Ftp", "?%61ttribute=otp", "?attribute= otp", "?attribute =otp",
		"?attribute=totp", "?attr=TOTP",
	} {
		_, err := parseProfile("CODE=op://W/a/one-time password" + q + "\n")
		if err == nil {
			t.Errorf("%s: accepted", q)
			continue
		}
		if !strings.Contains(err.Error(), "line 1:") || !strings.Contains(err.Error(), "one-time-password reference") {
			t.Errorf("%s: err = %v, want line 1 and the reason", q, err)
		}
	}
	for _, ref := range []string{
		"op://W/a/password?attribute=type",
		"op://W/a/private key?ssh-format=openssh",
		"op://W/a/password",
		"op://W/a/otp",
		"op://W/a/password?attribute=%zz",
	} {
		if _, err := parseProfile("CODE=" + ref + "\n"); err != nil {
			t.Errorf("%s: rejected: %v", ref, err)
		}
	}
}

func TestParseProfile_ErrorsDoNotEchoInput(t *testing.T) {
	cases := []struct{ name, content, secret, line string }{
		{"plain value", "A=MOCK_RAW_VALUE\n", "MOCK_RAW_VALUE", "line 1:"},
		{"line without equals", "# c\nMOCK_RAW_LINE_WITHOUT_EQUALS\n", "MOCK_RAW_LINE_WITHOUT_EQUALS", "line 2:"},
		{"bad name", "\n\nMOCK+RAW/NAME==\n", "MOCK", "line 3:"},
		{"empty value", "\nLEAKMARKERxyz=\n", "LEAKMARKERxyz", "line 2:"},
		{"non-ref value", "LEAKMARKERxyz=notaref\n", "LEAKMARKERxyz", "line 1:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseProfile(tc.content)
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(err.Error(), tc.line) {
				t.Errorf("err = %v, want %q", err, tc.line)
			}
			if strings.Contains(err.Error(), tc.secret) || strings.Contains(err.Error(), "MOCK") {
				t.Errorf("err = %v echoes input", err)
			}
		})
	}
}

func TestMergeProfileEntries_SymlinkedProfileStaysSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "real.env")
	if err := os.WriteFile(target, []byte("OLD=op://Work/o/credential\n"), 0640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "profile.env")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", link)

	if _, _, _, err := profileMergeAll([]profileEntry{{"NEW", "op://Work/n/credential"}}, nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("profile path is no longer a symlink: %v, %v", fi, err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "OLD=op://Work/o/credential") || !strings.Contains(string(data), "NEW=op://Work/n/credential") {
		t.Errorf("target content:\n%s", data)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0640 {
		t.Errorf("target mode = %v, want 0640", fi.Mode().Perm())
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("%s holds %v, want only the link", dir, names)
	}
	if names := dirNames(t, filepath.Dir(target)); fmt.Sprint(names) != "[.real.env.lock real.env]" {
		t.Errorf("target directory holds %v, want the profile and its lock", names)
	}
}

// profileMergeDirNames is what a write leaves in the directory of profile.env:
// the file and its lock, and no temporary file.
const profileMergeDirNames = "[.profile.env.lock profile.env]"

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestMergeProfileEntries_Modes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := os.WriteFile(path, []byte("A=op://W/a/b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil { // beat the umask
		t.Fatal(err)
	}
	if _, _, _, err := profileMergeAll([]profileEntry{{"B", "op://W/b/c"}}, nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0644 {
		t.Errorf("existing profile mode = %v, want 0644", fi.Mode().Perm())
	}

	fresh := filepath.Join(t.TempDir(), "sub", "profile.env")
	t.Setenv("OPLOAD_PROFILE", fresh)
	if _, _, _, err := profileMergeAll([]profileEntry{{"B", "op://W/b/c"}}, nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(fresh); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("new profile mode = %v, want 0600", fi.Mode().Perm())
	}
	if fi, err := os.Stat(filepath.Dir(fresh)); err != nil || fi.Mode().Perm() != 0700 {
		t.Errorf("new dir mode = %v, want 0700", fi.Mode().Perm())
	}
}

func TestMergeProfileEntries_NoTempFileLeft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	for range 2 {
		if _, _, _, err := profileMergeAll([]profileEntry{{"B", "op://W/b/c"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if names := dirNames(t, filepath.Dir(path)); fmt.Sprint(names) != profileMergeDirNames {
		t.Errorf("directory holds %v, want %s", names, profileMergeDirNames)
	}
}

func TestMergeProfileEntries_UnwritableDirLeavesOriginal(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	orig := "A=op://W/a/b\n"
	if err := os.WriteFile(path, []byte(orig), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) }) //nolint:errcheck // best-effort restore so TempDir can clean up

	_, _, _, mergeErr := profileMergeAll([]profileEntry{{"B", "op://W/b/c"}}, nil)
	if mergeErr == nil {
		t.Fatal("merge into an unwritable directory succeeded")
	}
	if strings.Contains(mergeErr.Error(), "symlink") {
		t.Errorf("err = %v; a regular profile must not be reported as a symlink", mergeErr)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != orig {
		t.Errorf("profile = %q, %v; want unchanged", got, err)
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("directory holds %v, want only the profile", names)
	}
}

func TestMergeProfileEntries_ReadErrorWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := os.Mkdir(path, 0700); err != nil { // reading a directory fails, but not with not-exist
		t.Fatal(err)
	}
	_, _, _, err := profileMergeAll([]profileEntry{{"B", "op://W/b/c"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "read profile") {
		t.Errorf("err = %v, want a read error", err)
	}
	if fi, statErr := os.Stat(path); statErr != nil || !fi.IsDir() {
		t.Errorf("path was replaced: %v, %v", fi, statErr)
	}
	if names := dirNames(t, filepath.Dir(path)); fmt.Sprint(names) != profileMergeDirNames {
		t.Errorf("directory holds %v", names)
	}
}

func TestWriteFileAtomic_FailedRenameRemovesTempFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "profile.env")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0700); err != nil { // rename over a non-empty directory fails
		t.Fatal(err)
	}
	if err := writeFileAtomic(target, []byte("x\n"), 0600); err == nil {
		t.Fatal("rename over a directory succeeded")
	}
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "profile.env" {
		t.Errorf("directory holds %v, want only profile.env", names)
	}
}

func mergeOne(t *testing.T) error {
	t.Helper()
	_, _, _, err := profileMergeAll([]profileEntry{{"B", "op://W/b/c"}}, nil)
	return err
}

func requireSymlink(t *testing.T, link string) {
	t.Helper()
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("%s is not a symlink: %v, %v", link, fi, err)
	}
}

func TestMergeProfileEntries_DanglingSymlinkCreatesTarget(t *testing.T) {
	for _, relative := range []bool{false, true} {
		name := "absolute"
		if relative {
			name = "relative"
		}
		t.Run(name, func(t *testing.T) {
			dir, tdir := t.TempDir(), t.TempDir()
			target := filepath.Join(tdir, "real.env")
			link := filepath.Join(dir, "profile.env")
			dest := target
			if relative {
				dest = "real.env"
				target = filepath.Join(dir, "real.env")
			}
			if err := os.Symlink(dest, link); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPLOAD_PROFILE", link)
			if err := mergeOne(t); err != nil {
				t.Fatal(err)
			}
			requireSymlink(t, link)
			data, err := os.ReadFile(target)
			if err != nil || !strings.Contains(string(data), "B=op://W/b/c") {
				t.Errorf("target = %q, %v", data, err)
			}
			if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0600 {
				t.Errorf("target mode: %v, %v", fi, err)
			}
		})
	}
}

func TestMergeProfileEntries_DanglingSymlinkChainCreatesFinalTarget(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"cfg", "a/b/links", "a/b/store"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "cfg", "profile.env")
	mid := filepath.Join(root, "a", "b", "links", "mid")
	final := filepath.Join(root, "a", "b", "store", "real.env")
	// Each relative hop is resolved from the directory of the link it is in.
	if err := os.Symlink("../a/b/links/mid", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../store/real.env", mid); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", link)
	if err := mergeOne(t); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, link)
	requireSymlink(t, mid)
	if data, err := os.ReadFile(link); err != nil || !strings.Contains(string(data), "B=op://W/b/c") {
		t.Errorf("ReadFile(profile) = %q, %v", data, err)
	}
	if fi, err := os.Stat(final); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("final target: %v, %v", fi, err)
	}
}

// ".." in a relative link target is resolved by the kernel from the link's real
// directory, not textually from the path the link was reached through.
func TestMergeProfileEntries_DanglingSymlinkDotDotFollowsRealDir(t *testing.T) {
	d := t.TempDir()
	realDir := filepath.Join(d, "x", "real")
	if err := os.MkdirAll(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(d, "cfglink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../real.env", filepath.Join(realDir, "profile.env")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", filepath.Join(d, "cfglink", "profile.env"))
	if err := mergeOne(t); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(d, "x", "real.env"))
	if err != nil || !strings.Contains(string(data), "B=op://W/b/c") {
		t.Errorf("x/real.env = %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(d, "real.env")); err == nil {
		t.Error("d/real.env was created")
	}
	requireSymlink(t, filepath.Join(realDir, "profile.env"))
}

// A relative link whose target runs "sub/../real.env" through a symlinked
// directory: the kernel resolves ".." from the directory sub points to, so the
// file must appear there, not at cfg/real.env as a lexical clean would give.
func TestMergeProfileEntries_DanglingSymlinkDotDotThroughSymlinkedDir(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "cfg")
	place := filepath.Join(root, "other", "place")
	for _, d := range []string{cfg, filepath.Join(place, "dir")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(place, "dir"), filepath.Join(cfg, "sub")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(cfg, "profile.env")
	if err := os.Symlink("sub/../real.env", link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", link)
	if err := mergeOne(t); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, link)
	data, err := os.ReadFile(link)
	if err != nil || !strings.Contains(string(data), "B=op://W/b/c") {
		t.Fatalf("ReadFile(profile) = %q, %v", data, err)
	}
	if fi, err := os.Stat(filepath.Join(place, "real.env")); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("other/place/real.env: %v, %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(cfg, "real.env")); err == nil {
		t.Error("cfg/real.env was created")
	}
}

// Not parallel: it changes the process umask.
func TestMergeProfileEntries_DanglingSymlinkModeIgnoresUmask(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "profile.env")
	if err := os.Symlink("real.env", link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", link)
	old := syscall.Umask(0o277)
	t.Cleanup(func() { syscall.Umask(old) })
	if err := mergeOne(t); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "real.env")); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("real.env: %v, %v", fi, err)
	}
}

func TestMergeProfileEntries_DanglingSymlinkMissingDirErrors(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "profile.env")
	if err := os.Symlink(filepath.Join(dir, "nodir", "real.env"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", link)
	if err := mergeOne(t); err == nil || !strings.Contains(err.Error(), "symlink whose target cannot be written") {
		t.Fatalf("err = %v, want symlink whose target cannot be written", err)
	}
	requireSymlink(t, link)
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("directory holds %v, want only the link", names)
	}
}

func TestMergeProfileEntries_SymlinkLoopErrors(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPLOAD_PROFILE", a)
	if err := mergeOne(t); err == nil {
		t.Fatal("merge succeeded")
	}
	requireSymlink(t, a)
	requireSymlink(t, b)
}

// init reports the path the user knows, not the file behind a symlink.
func TestRunInit_ReportsProfilePathUnresolved(t *testing.T) {
	realDir := t.TempDir()
	base := t.TempDir()
	linkDir := filepath.Join(base, "dirlink")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	fileLink := filepath.Join(base, "filelink.env")
	if err := os.Symlink(filepath.Join(realDir, "t.env"), fileLink); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(linkDir, "profile.env"), fileLink} {
		opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}}) // with a new agent
		t.Setenv("OPLOAD_PROFILE", p)
		for run := 1; run <= 2; run++ {
			var errOut strings.Builder
			if err := runInit([]string{"--vault", "Work", "--items", "c"}, io.Discard, &errOut); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(errOut.String(), "wrote "+p+": ") {
				t.Errorf("run %d: stderr = %q, want it to name %q", run, errOut.String(), p)
			}
		}
	}
}

func TestMergeProfileEntries_ReadOnlyProfileRefused(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	orig := "A=op://W/a/b\n"
	if err := os.WriteFile(path, []byte(orig), 0400); err != nil {
		t.Fatal(err)
	}
	err := mergeOne(t)
	if err == nil || !strings.Contains(err.Error(), "write profile") {
		t.Errorf("err = %v, want write profile error", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != orig {
		t.Errorf("content = %q", got)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0400 {
		t.Errorf("mode: %v, %v", fi, err)
	}
	if names := dirNames(t, dir); fmt.Sprint(names) != profileMergeDirNames {
		t.Errorf("directory holds %v", names)
	}
}

// profileMergeFile creates a profile with the given content and returns its path.
func profileMergeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.env")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// profileMergeFixed is a decide function for changes chosen before the lock was taken.
func profileMergeFixed(changes ...profileChange) func([]profileEntry) ([]profileChange, error) {
	return func([]profileEntry) ([]profileChange, error) { return changes, nil }
}

func profileMergeRequireContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("profile = %q, %v; want %q", got, err, want)
	}
}

func TestMergeProfileEntries_ConflictWritesNothing(t *testing.T) {
	const content = "# note\nA=op://W/a/x\n\nexport B='op://W/b/x'\n"
	cases := []struct {
		name    string
		changes []profileChange
		names   string // must appear in the error
	}{
		{"name taken by another reference", []profileChange{{Name: "A", Ref: "op://W/new/x"}}, "A"},
		{"name and reference already there", []profileChange{{Name: "A", Ref: "op://W/a/x"}}, "A"},
		{"reference held by another name", []profileChange{{Name: "NEW", Ref: "op://W/b/x"}}, "NEW"},
		{"entry to replace has another reference", []profileChange{{Name: "A", Ref: "op://W/new/x", PrevRef: "op://W/old/x"}}, "A"},
		{"entry to replace is gone", []profileChange{{Name: "GONE", Ref: "op://W/new/x", PrevRef: "op://W/old/x"}}, "GONE"},
		{"a valid change before the bad one", []profileChange{{Name: "OK", Ref: "op://W/ok/x"}, {Name: "A", Ref: "op://W/new/x"}}, "A"},
		{"the same new reference twice", []profileChange{{Name: "N", Ref: "op://W/n/x"}, {Name: "M", Ref: "op://W/n/x"}}, "M"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := profileMergeFile(t, content)
			added, replaced, err := mergeProfileEntries(path, profileMergeFixed(tc.changes...))
			if !errors.Is(err, errProfileConflict) || !strings.HasPrefix(err.Error(), tc.names+": ") {
				t.Errorf("err = %v, want errProfileConflict for %s", err, tc.names)
			}
			if added != 0 || replaced != 0 {
				t.Errorf("added=%d replaced=%d, want 0/0", added, replaced)
			}
			profileMergeRequireContent(t, path, content)
		})
	}
}

func TestMergeProfileEntries_ReplaceAllowedWhenAnotherNameHoldsRef(t *testing.T) {
	path := profileMergeFile(t, "A=op://W/a/x\nB=op://W/b/x\n")
	added, replaced, err := mergeProfileEntries(path, profileMergeFixed(profileChange{Name: "A", Ref: "op://W/b/x", PrevRef: "op://W/a/x"}))
	if err != nil || added != 0 || replaced != 1 {
		t.Errorf("added=%d replaced=%d err=%v, want 0/1", added, replaced, err)
	}
	profileMergeRequireContent(t, path, "A=op://W/b/x\nB=op://W/b/x\n")
}

// An entry that could not be read back must not reach the file.
func TestMergeProfileEntries_InvalidChangeRefused(t *testing.T) {
	for _, c := range []profileChange{
		{Name: "BAD NAME", Ref: "op://W/n/x"},
		{Name: "N\nEVIL", Ref: "op://W/n/x"},
		{Name: "N", Ref: "op://W/n/x\nEVIL=op://W/e/x"},
		{Name: "N", Ref: "not a reference"},
	} {
		path := profileMergeFile(t, "A=op://W/a/x\n")
		if _, _, err := mergeProfileEntries(path, profileMergeFixed(c)); err == nil || errors.Is(err, errProfileConflict) {
			t.Errorf("%+v: err = %v, want a validation error", c, err)
		}
		profileMergeRequireContent(t, path, "A=op://W/a/x\n")
	}
}

func TestMergeProfileEntries_MalformedProfileRefused(t *testing.T) {
	const content = "A=op://W/a/x\nBROKEN LINE\n"
	path := profileMergeFile(t, content)
	_, _, err := mergeProfileEntries(path, func([]profileEntry) ([]profileChange, error) {
		t.Error("decide ran on a malformed profile")
		return []profileChange{{Name: "N", Ref: "op://W/n/x"}}, nil
	})
	if !errors.Is(err, errBadProfile) || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want errBadProfile naming line 2", err)
	}
	profileMergeRequireContent(t, path, content)
}

func TestMergeProfileEntries_NoChangesWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	if _, _, err := mergeProfileEntries(path, profileMergeFixed()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("profile was created: %v", err)
	}

	const noNewline = "A=op://W/a/x" // a rewrite would add the final newline
	path = profileMergeFile(t, noNewline)
	if _, _, err := mergeProfileEntries(path, profileMergeFixed()); err != nil {
		t.Fatal(err)
	}
	profileMergeRequireContent(t, path, noNewline)
}

func TestMergeProfileEntries_DecideErrorWritesNothing(t *testing.T) {
	path := profileMergeFile(t, "A=op://W/a/x\n")
	want := errors.New("from decide")
	_, _, err := mergeProfileEntries(path, func([]profileEntry) ([]profileChange, error) {
		return []profileChange{{Name: "N", Ref: "op://W/n/x"}}, want
	})
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want the error of decide", err)
	}
	profileMergeRequireContent(t, path, "A=op://W/a/x\n")
}

func TestMergeProfileEntries_DecideSeesCurrentEntries(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"entries", "A=op://W/a/x\nexport B='op://W/b/x y'\n", "[{A op://W/a/x} {B op://W/b/x y}]"},
		{"empty file", "", "[]"},
		{"comments only", "# mine\n", "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := profileMergeFile(t, tc.content)
			added, _, err := mergeProfileEntries(path, func(current []profileEntry) ([]profileChange, error) {
				if fmt.Sprint(current) != tc.want {
					t.Errorf("current = %v, want %s", current, tc.want)
				}
				return []profileChange{{Name: "N", Ref: "op://W/n/x", Comment: "c"}}, nil
			})
			if err != nil || added != 1 {
				t.Fatalf("added=%d err=%v", added, err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !strings.HasPrefix(string(got), tc.content) || !strings.HasSuffix(string(got), "\n# c\nN=op://W/n/x\n") {
				t.Errorf("profile = %q, %v", got, err)
			}
		})
	}
}

// Every writer must keep the others' entries, also when the first of them has
// to create the file, directly or behind a dangling symlink.
func TestMergeProfileEntries_ConcurrentAddsAllSurvive(t *testing.T) {
	for _, kind := range []string{"existing", "missing", "dangling symlink"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile.env")
			want := []string{}
			switch kind {
			case "existing":
				path = profileMergeFile(t, "KEEP=op://W/keep/x\n")
				want = append(want, "KEEP")
			case "dangling symlink":
				if err := os.Symlink("real.env", path); err != nil {
					t.Fatal(err)
				}
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range 20 {
				name := fmt.Sprintf("N%02d", i)
				want = append(want, name)
				wg.Go(func() {
					<-start
					added, _, err := mergeProfileEntries(path, profileMergeFixed(profileChange{Name: name, Ref: "op://W/" + name + "/x"}))
					if err != nil || added != 1 {
						t.Errorf("%s: added=%d err=%v", name, added, err)
					}
				})
			}
			close(start)
			wg.Wait()
			entries, err := loadProfileAt(path)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(entries))
			for _, e := range entries {
				got = append(got, e.Name)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("names = %v, want %v", got, want)
			}
			if kind == "dangling symlink" {
				requireSymlink(t, path)
			}
		})
	}
}

func TestLoadProfileAt_BadProfileError(t *testing.T) {
	path := profileMergeFile(t, "BROKEN LINE\n")
	_, err := loadProfileAt(path)
	if want := path + ": line 1: expected NAME=op://VAULT/ITEM/FIELD"; !errors.Is(err, errBadProfile) || err.Error() != want {
		t.Errorf("err = %v, want errBadProfile with the text %q", err, want)
	}
	dir := t.TempDir()
	if _, err := loadProfileAt(dir); !errors.Is(err, errBadProfile) || !strings.HasPrefix(err.Error(), "read profile: ") {
		t.Errorf("unreadable: err = %v, want errBadProfile", err)
	}
	if _, err := loadProfileAt(filepath.Join(dir, "none")); !errors.Is(err, errNoProfile) || errors.Is(err, errBadProfile) {
		t.Errorf("missing: err = %v, want errNoProfile only", err)
	}
	if _, err := loadProfileAt(profileMergeFile(t, "# c\n")); !errors.Is(err, errEmptyProfile) || errors.Is(err, errBadProfile) {
		t.Errorf("empty: err = %v, want errEmptyProfile only", err)
	}
}

// A name may occur once per write. Repeating it is a caller's mistake, not a
// change of the file, so it is not errProfileConflict.
func TestMergeProfileEntries_RepeatedNameRefused(t *testing.T) {
	const content = "A=op://W/a/x\n"
	cases := []struct {
		name    string
		changes []profileChange
	}{
		{"added twice", []profileChange{{Name: "N", Ref: "op://W/n/x"}, {Name: "N", Ref: "op://W/m/x"}}},
		{"added, then replaced", []profileChange{{Name: "N", Ref: "op://W/n/x"}, {Name: "N", Ref: "op://W/m/x", PrevRef: "op://W/n/x"}}},
		{"replaced twice", []profileChange{{Name: "A", Ref: "op://W/n/x", PrevRef: "op://W/a/x"}, {Name: "A", Ref: "op://W/m/x", PrevRef: "op://W/a/x"}}},
		{"replaced twice in a chain", []profileChange{{Name: "A", Ref: "op://W/n/x", PrevRef: "op://W/a/x"}, {Name: "A", Ref: "op://W/m/x", PrevRef: "op://W/n/x"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := profileMergeFile(t, content)
			_, _, err := mergeProfileEntries(path, profileMergeFixed(tc.changes...))
			if err == nil || errors.Is(err, errProfileConflict) || !strings.Contains(err.Error(), "more than once") {
				t.Errorf("err = %v, want a repeated-name error", err)
			}
			profileMergeRequireContent(t, path, content)
		})
	}
}

// A refusal behind a dangling symlink leaves the empty target and its lock.
func TestMergeProfileEntries_RefusedThroughDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "profile.env")
	if err := os.Symlink("real.env", link); err != nil {
		t.Fatal(err)
	}
	_, _, err := mergeProfileEntries(link, profileMergeFixed(profileChange{Name: "GONE", Ref: "op://W/n/x", PrevRef: "op://W/o/x"}))
	if !errors.Is(err, errProfileConflict) {
		t.Errorf("err = %v, want errProfileConflict", err)
	}
	requireSymlink(t, link)
	profileMergeRequireContent(t, filepath.Join(dir, "real.env"), "")
	if names := dirNames(t, dir); fmt.Sprint(names) != "[.real.env.lock profile.env real.env]" {
		t.Errorf("directory holds %v", names)
	}
}

func TestMergeProfileEntries_NoChangesOnReadOnlyProfile(t *testing.T) {
	path := profileMergeFile(t, "A=op://W/a/x\n")
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mergeProfileEntries(path, profileMergeFixed()); err != nil {
		t.Errorf("err = %v, want none when nothing is to be written", err)
	}
}

// Only a regular file of a sensible size is read, whatever a request names.
func TestLoadProfileAt_RefusesWhatIsNoProfile(t *testing.T) {
	dir := t.TempDir()
	fifo, socket := filepath.Join(dir, "fifo"), filepath.Join(dir, "s")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir) // a socket path must be short
	listener, err := net.Listen("unix", "s")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatal(err)
	}
	const entry = "A=op://W/a/f\n"
	sized := func(name string, size int) string {
		path := filepath.Join(dir, name)
		content := entry + "#" + strings.Repeat("x", size-len(entry)-1)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for path, want := range map[string]string{
		fifo:                         "not a regular file",
		link:                         "not a regular file",
		socket:                       "not a regular file",
		dir:                          "not a regular file",
		"/dev/zero":                  "not a regular file",
		sized("large", 1<<20+1):      "too large to be a profile",
		sized("largest", 1<<20):      "",
		sized("small", len(entry)+1): "",
	} {
		type result struct {
			entries []profileEntry
			err     error
		}
		done := make(chan result, 1)
		go func() {
			entries, err := loadProfileAt(path)
			done <- result{entries, err}
		}()
		select {
		case got := <-done:
			if want == "" {
				if got.err != nil || len(got.entries) != 1 {
					t.Errorf("%s: %d entries, err = %v", path, len(got.entries), got.err)
				}
			} else if !errors.Is(got.err, errBadProfile) || !strings.Contains(got.err.Error(), want) || !strings.Contains(got.err.Error(), path) {
				t.Errorf("%s: err = %v, want %q", path, got.err, want)
			}
		case <-time.After(time.Second):
			t.Errorf("%s: no answer within 1s", path)
		}
	}
}

// A write reads the profile the same way.
func TestMergeProfileEntries_RefusesFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := mergeProfileEntries(fifo, func([]profileEntry) ([]profileChange, error) { return nil, nil })
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errBadProfile) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(time.Second):
		t.Error("no answer within 1s")
	}
}

// The writer opens the path again after the read. What another process has put
// there meanwhile must neither block it nor be changed.
func TestProfileWriter_RefusesWhatIsNoRegularFile(t *testing.T) {
	for name, open := range map[string]func(string) error{
		"writableFileMode":  func(path string) error { _, err := writableFileMode(path); return err },
		"createThroughLink": createThroughLink,
	} {
		for _, tc := range []struct {
			name           string
			reader, linked bool
		}{
			{name: "FIFO"},
			{name: "FIFO with a reader", reader: true}, // opening it succeeds
			{name: "symlink to a FIFO", linked: true},
			{name: "symlink to a FIFO with a reader", reader: true, linked: true},
		} {
			t.Run(name+", "+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				fifo := filepath.Join(dir, "fifo")
				if err := syscall.Mkfifo(fifo, 0640); err != nil {
					t.Fatal(err)
				}
				before, err := os.Stat(fifo)
				if err != nil {
					t.Fatal(err)
				}
				if tc.reader {
					r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
					if err != nil {
						t.Fatal(err)
					}
					defer r.Close()
				}
				path := fifo
				if tc.linked {
					path = filepath.Join(dir, "link")
					if err := os.Symlink(fifo, path); err != nil {
						t.Fatal(err)
					}
				}
				done := make(chan error, 1)
				go func() { done <- open(path) }()
				select {
				case err := <-done:
					if want := path + " is not a regular file"; err == nil || err.Error() != want {
						t.Errorf("err = %v, want %q", err, want)
					}
				case <-time.After(time.Second):
					t.Fatal("no answer within 1s")
				}
				if after, err := os.Stat(fifo); err != nil || after.Mode() != before.Mode() {
					t.Errorf("the FIFO changed: %v, err = %v", after, err)
				}
			})
		}
	}
}

// createThroughLink keeps what another writer has created meanwhile.
func TestCreateThroughLink_RegularFile(t *testing.T) {
	path := profileMergeFile(t, "A=op://W/a/x\n")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := createThroughLink(link); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, link)
	profileMergeRequireContent(t, path, "A=op://W/a/x\n")
}

// The writer never leaves a profile behind that the reader refuses.
func TestMergeProfileEntries_SizeLimit(t *testing.T) {
	const line = "A=op://W/a/x\n"
	change := profileChange{Name: "N", Ref: "op://W/n/x"}
	grown := len("\nN=op://W/n/x\n")
	for _, over := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d over", over), func(t *testing.T) {
			content := "#" + strings.Repeat("x", maxProfileSize-grown-len(line)-2+over) + "\n" + line
			path := profileMergeFile(t, content)
			added, _, err := mergeProfileEntries(path, profileMergeFixed(change))
			if over == 0 {
				if err != nil || added != 1 {
					t.Errorf("added = %d, err = %v, want a profile of exactly the limit", added, err)
				}
				if entries, err := loadProfileAt(path); err != nil || len(entries) != 2 {
					t.Errorf("%d entries, err = %v", len(entries), err)
				}
				return
			}
			if !errors.Is(err, errBadProfile) || !strings.Contains(err.Error(), "1 MiB") || added != 0 {
				t.Errorf("added = %d, err = %v, want errBadProfile with the limit", added, err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != content {
				t.Errorf("the profile changed: %d bytes, %v; want %d", len(data), err, len(content))
			}
			if names := dirNames(t, filepath.Dir(path)); fmt.Sprint(names) != profileMergeDirNames {
				t.Errorf("directory holds %v, want %s", names, profileMergeDirNames)
			}
		})
	}
}

// profileEditFixtures are contents that a removal and a rename must leave alone
// but for the entry's own bytes. The entry is called port.
var profileEditFixtures = []struct {
	name, content    string
	removed, renamed string // the content afterwards; the new name is PORT_2
}{
	{
		"first entry",
		"# head\n\n# Port item  [login]\nport=op://W/p/f\n# by hand\nB=op://W/b/f\n",
		"# head\n\n# by hand\nB=op://W/b/f\n",
		"# head\n\n# Port item  [login]\nPORT_2=op://W/p/f\n# by hand\nB=op://W/b/f\n",
	},
	{
		"middle entry, comment by hand",
		"# A item  [login]\nA=op://W/a/f\n\n# my port\nport=op://W/p/f\n\nB=op://W/b/f\n",
		"# A item  [login]\nA=op://W/a/f\n\n# my port\n\nB=op://W/b/f\n",
		"# A item  [login]\nA=op://W/a/f\n\n# my port\nPORT_2=op://W/p/f\n\nB=op://W/b/f\n",
	},
	{
		"title comment not directly above",
		"A=op://W/a/f\n# Port item  [login]\n\nport=op://W/p/f\n",
		"A=op://W/a/f\n# Port item  [login]\n\n",
		"A=op://W/a/f\n# Port item  [login]\n\nPORT_2=op://W/p/f\n",
	},
	{
		"last entry, no final newline",
		"A=op://W/a/f\n\n# Port item  [login]\nport=op://W/p/f",
		"A=op://W/a/f\n\n",
		"A=op://W/a/f\n\n# Port item  [login]\nPORT_2=op://W/p/f",
	},
	{
		"another entry last, no final newline",
		"port=op://W/p/f\nA=op://W/a/f",
		"A=op://W/a/f",
		"PORT_2=op://W/p/f\nA=op://W/a/f",
	},
	{
		"trailing blank lines",
		"A=op://W/a/f\nport=op://W/p/f\n\n \n\n",
		"A=op://W/a/f\n\n \n\n",
		"A=op://W/a/f\nPORT_2=op://W/p/f\n\n \n\n",
	},
	{
		"CRLF",
		"# head\r\n# A item  [login]\r\nA=op://W/a/f\r\n# Port item  [login]\r\nport=op://W/p/f\r\nB=op://W/b/f\r\n",
		"# head\r\n# A item  [login]\r\nA=op://W/a/f\r\nB=op://W/b/f\r\n",
		"# head\r\n# A item  [login]\r\nA=op://W/a/f\r\n# Port item  [login]\r\nPORT_2=op://W/p/f\r\nB=op://W/b/f\r\n",
	},
	{
		"name inside export",
		"A=op://W/a/f\n  export port=op://W/port/port\n",
		"A=op://W/a/f\n",
		"A=op://W/a/f\n  export PORT_2=op://W/port/port\n",
	},
	{
		"spaces around the equals sign",
		"\texport   port \t =  op://W/port/f  \nport_1=op://W/a/f\n",
		"port_1=op://W/a/f\n",
		"\texport   PORT_2 \t =  op://W/port/f  \nport_1=op://W/a/f\n",
	},
	{
		"quoted reference",
		"xport=op://W/a/f\nport='op://W/port=x/a port'\n#port=op://W/p/f\n",
		"xport=op://W/a/f\n#port=op://W/p/f\n",
		"xport=op://W/a/f\nPORT_2='op://W/port=x/a port'\n#port=op://W/p/f\n",
	},
	{"only entry", profileHeader + "\n# Port item  [login]\nport=op://W/p/f\n", profileHeader + "\n", profileHeader + "\n# Port item  [login]\nPORT_2=op://W/p/f\n"},
}

// profileEditDecide makes the change to the entry port with the reference it has.
func profileEditDecide(change profileChange) func([]profileEntry) ([]profileChange, error) {
	return func(current []profileEntry) ([]profileChange, error) {
		change.Name = "port"
		for _, e := range current {
			if e.Name == change.Name {
				change.PrevRef = e.Ref
			}
		}
		return []profileChange{change}, nil
	}
}

func TestMergeProfileEntries_RemoveDeletesOnlyTheEntry(t *testing.T) {
	for _, tc := range profileEditFixtures {
		t.Run(tc.name, func(t *testing.T) {
			path := profileMergeFile(t, tc.content)
			added, replaced, err := mergeProfileEntries(path, profileEditDecide(profileChange{Remove: true}))
			if err != nil || added != 0 || replaced != 0 {
				t.Errorf("added=%d replaced=%d err=%v, want 0/0", added, replaced, err)
			}
			profileMergeRequireContent(t, path, tc.removed)
		})
	}
}

func TestMergeProfileEntries_RenameChangesOnlyTheName(t *testing.T) {
	for _, tc := range profileEditFixtures {
		t.Run(tc.name, func(t *testing.T) {
			path := profileMergeFile(t, tc.content)
			added, replaced, err := mergeProfileEntries(path, profileEditDecide(profileChange{Rename: true, NewName: "PORT_2"}))
			if err != nil || added != 0 || replaced != 0 {
				t.Errorf("added=%d replaced=%d err=%v, want 0/0", added, replaced, err)
			}
			profileMergeRequireContent(t, path, tc.renamed)
		})
	}
}

// A removal or a rename that does not fit, and anything beside one, writes
// nothing. A change without a mark is never taken for a removal.
func TestMergeProfileEntries_EditRefused(t *testing.T) {
	const content = "# A item  [login]\nA=op://W/a/x\nB=op://W/b/x" // a write would add the final newline
	remove := profileChange{Name: "A", PrevRef: "op://W/a/x", Remove: true}
	rename := profileChange{Name: "A", PrevRef: "op://W/a/x", Rename: true, NewName: "C"}
	invalid := profileChange{Name: "N", Ref: "not a reference"}
	for _, tc := range []struct {
		name     string
		conflict bool
		changes  []profileChange
	}{
		{"unmarked with an empty reference", false, []profileChange{{Name: "A", PrevRef: "op://W/a/x"}}},
		{"unmarked with a new name", false, []profileChange{{Name: "A", PrevRef: "op://W/a/x", NewName: "C"}}},
		{"both marks", false, []profileChange{{Name: "A", PrevRef: "op://W/a/x", Remove: true, Rename: true, NewName: "C"}}},
		{"removal without the expected reference", true, []profileChange{{Name: "A", Remove: true}}},
		{"removal of an absent name without one", true, []profileChange{{Name: "N", Remove: true}}},
		{"removal of an absent name, reference given", true, []profileChange{{Name: "N", Ref: "op://W/n/x", Remove: true}}},
		{"removal with another reference", true, []profileChange{{Name: "A", PrevRef: "op://W/b/x", Remove: true}}},
		{"removal and an invalid change", false, []profileChange{remove, invalid}},
		{"removal twice", false, []profileChange{remove, remove}},
		{"rename without the expected reference", true, []profileChange{{Name: "A", Rename: true, NewName: "C"}}},
		{"rename with another reference", true, []profileChange{{Name: "A", PrevRef: "op://W/b/x", Rename: true, NewName: "C"}}},
		{"rename of an absent name", true, []profileChange{{Name: "N", PrevRef: "op://W/a/x", Rename: true, NewName: "C"}}},
		{"rename to a name that is there", true, []profileChange{{Name: "A", PrevRef: "op://W/a/x", Rename: true, NewName: "B"}}},
		{"rename without a new name", false, []profileChange{{Name: "A", PrevRef: "op://W/a/x", Rename: true}}},
		{"rename to an invalid name", false, []profileChange{{Name: "A", PrevRef: "op://W/a/x", Rename: true, NewName: "C=op://W/c/x\nD"}}},
		{"rename and an invalid change", false, []profileChange{rename, invalid}},
		{"rename to a name added with it", false, []profileChange{{Name: "C", Ref: "op://W/c/x"}, rename}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := profileMergeFile(t, content)
			added, replaced, err := mergeProfileEntries(path, profileMergeFixed(tc.changes...))
			if err == nil || errors.Is(err, errProfileConflict) != tc.conflict || added != 0 || replaced != 0 {
				t.Errorf("added=%d replaced=%d err=%v, want an error, conflict %v", added, replaced, err, tc.conflict)
			}
			profileMergeRequireContent(t, path, content)
		})
	}
}

// All kinds in one write.
func TestMergeProfileEntries_EditsBesideWrites(t *testing.T) {
	path := profileMergeFile(t, "A=op://W/a/x\nB=op://W/b/x\nC=op://W/c/x\n")
	added, replaced, err := mergeProfileEntries(path, profileMergeFixed(
		profileChange{Name: "N", Ref: "op://W/n/x"},
		profileChange{Name: "A", PrevRef: "op://W/a/x", Remove: true},
		profileChange{Name: "C", Ref: "op://W/new/x", PrevRef: "op://W/c/x"},
		profileChange{Name: "B", PrevRef: "op://W/b/x", Rename: true, NewName: "D"},
	))
	if err != nil || added != 1 || replaced != 1 {
		t.Errorf("added=%d replaced=%d err=%v, want 1/1", added, replaced, err)
	}
	profileMergeRequireContent(t, path, "D=op://W/b/x\nC=op://W/new/x\n\nN=op://W/n/x\n")
}

func TestOnlyRenamed(t *testing.T) {
	a, b, c := profileEntry{"A", "op://W/a/x"}, profileEntry{"B", "op://W/b/x"}, profileEntry{"C", "op://W/c/x"}
	n := profileEntry{"N", b.Ref} // B renamed
	before := []profileEntry{a, b, c}
	for _, tc := range []struct {
		name  string
		after []profileEntry
		want  bool
	}{
		{"the rename", []profileEntry{a, n, c}, true},
		{"nothing changed", before, false},
		{"its reference changed", []profileEntry{a, {"N", "op://W/n/x"}, c}, false},
		{"another reference changed", []profileEntry{a, n, {"C", "op://W/n/x"}}, false},
		{"another order", []profileEntry{n, a, c}, false},
		{"references swapped", []profileEntry{{"A", b.Ref}, {"N", a.Ref}, c}, false},
		{"an entry lost", []profileEntry{a, n}, false},
		{"an entry added", []profileEntry{a, n, c, {"D", "op://W/d/x"}}, false},
		{"a second name changed", []profileEntry{a, n, {"D", c.Ref}}, false},
		{"another name than asked for", []profileEntry{a, {"M", b.Ref}, c}, false},
		{"none left", nil, false},
	} {
		if got := onlyRenamed(before, tc.after, "B", "N"); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if onlyRenamed(before, before, "GONE", "N") {
		t.Error("a name that was not there counts as renamed")
	}
}

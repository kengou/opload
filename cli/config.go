// config.go — the profile: an explicit, dotenv-style mapping from env var
// names to 1Password secret references, e.g.
//
//	JIRA_PAT=op://Work/abc123itemid/credential
//
// The format is deliberately `op run --env-file` compatible, so the same file
// works with the official CLI. Explicit refs replace the old title/category
// guessing: renaming an item in 1Password can no longer silently rename your
// env var or switch which field is exported.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// defaultTTL bounds how long the agent serves a secret from memory before
// re-reading it from 1Password, and how long it keeps one at all. The agent
// reads OPLOAD_CACHE_TTL once when it starts; this is the value when that is
// unset. With the 24h default the agent refetches about once a day, on first
// use after the TTL has passed; whether that raises an approval prompt is
// 1Password's decision.
const defaultTTL = 24 * time.Hour

const profileFileName = "profile.env"

// envNameRe is the POSIX env var name grammar; profile keys must match so the
// emitted `export NAME=...` lines are valid shell.
var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type profileEntry struct {
	Name string // env var name, validated against envNameRe
	Ref  string // op://... secret reference, validated by validateSecretRef
}

// profilePath resolves the profile location: $OPLOAD_PROFILE, else
// $XDG_CONFIG_HOME/opload/profile.env, else ~/.config/opload/profile.env.
func profilePath() (string, error) {
	return profilePathFrom(os.Getenv)
}

func profilePathFrom(getenv func(string) string) (string, error) {
	if p := getenv("OPLOAD_PROFILE"); p != "" {
		return p, nil
	}
	if d := xdgDir(getenv, "XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "opload", profileFileName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("profile path: %w", err)
	}
	return filepath.Join(home, ".config", "opload", profileFileName), nil
}

// errNoProfile distinguishes "profile file does not exist" (run `opload init`)
// from a malformed profile (fix the file).
var errNoProfile = errors.New("no profile found — run `opload init` to create one")

// errEmptyProfile: the file exists but holds no entries (init may add some).
var errEmptyProfile = errors.New("profile has no entries — run `opload init` to add some")

// errBadProfile matches every error about a profile that exists but cannot be
// read or parsed. Such a file is never written to.
var errBadProfile = errors.New("bad profile")

// errProfileConflict: the profile no longer holds what the caller based a
// change on. It is wrapped with the name of the entry.
var errProfileConflict = errors.New("conflicts with the current profile")

// badProfileError makes err match errBadProfile without changing its text.
type badProfileError struct{ err error }

func (e badProfileError) Error() string   { return e.err.Error() }
func (e badProfileError) Unwrap() []error { return []error{errBadProfile, e.err} }

// loadProfile reads and parses the profile, preserving entry order (stub
// emission and warm order follow it).
func loadProfile() ([]profileEntry, error) {
	path, err := profilePath()
	if err != nil {
		return nil, err
	}
	return loadProfileAt(path)
}

// loadProfileAt is loadProfile for an explicit path.
func loadProfileAt(path string) ([]profileEntry, error) {
	data, err := readProfileAt(path)
	if err != nil {
		return nil, err
	}
	return parseProfileFile(path, data)
}

// readProfileAt returns the content of the profile at path.
func readProfileAt(path string) ([]byte, error) {
	data, err := readProfileFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w (looked at %s)", errNoProfile, path)
		}
		return nil, badProfileError{fmt.Errorf("read profile: %w", err)}
	}
	return data, nil
}

const maxProfileSize = 1 << 20

var errNotRegular = errors.New("is not a regular file")

// openRegularFile is os.OpenFile for a path that can come from any client of the
// agent, or where another process can put something else: it opens only a regular
// file, else errNotRegular, and never blocks. The check runs on the open handle,
// so it holds whatever another process puts at path.
func openRegularFile(path string, flag int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	// O_NONBLOCK: opening a FIFO must not wait for its other end.
	f, err := os.OpenFile(path, flag|syscall.O_NONBLOCK, perm)
	if err != nil {
		// a socket, or a FIFO without a reader, cannot be opened at all
		if info, statErr := os.Stat(path); statErr == nil && !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("%s %w", path, errNotRegular)
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s %w", path, errNotRegular)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// readProfileFile reads a regular file of at most maxProfileSize bytes: nothing
// that path names may block the reader or fill its memory.
func readProfileFile(path string) ([]byte, error) {
	f, _, err := openRegularFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxProfileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxProfileSize {
		return nil, fmt.Errorf("%s is too large to be a profile (over 1 MiB)", path)
	}
	return data, nil
}

// parseProfileFile parses data, the content of the profile at path.
func parseProfileFile(path string, data []byte) ([]profileEntry, error) {
	entries, err := parseProfile(string(data))
	if errors.Is(err, errEmptyProfile) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err != nil {
		return nil, badProfileError{fmt.Errorf("%s: %w", path, err)}
	}
	return entries, nil
}

// parseProfile parses dotenv-style content: blank lines and #-comments are
// skipped, an optional `export ` prefix is accepted, values may be single- or
// double-quoted, and every value must be an op:// secret reference.
func parseProfile(content string) ([]profileEntry, error) {
	var entries []profileEntry
	seen := make(map[string]bool)
	lineNo := 0
	for line := range strings.SplitSeq(content, "\n") {
		lineNo++
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		s = strings.TrimPrefix(s, "export ")
		name, ref, ok := strings.Cut(s, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected NAME=op://VAULT/ITEM/FIELD", lineNo)
		}
		name = strings.TrimSpace(name)
		ref = strings.TrimSpace(ref)
		ref = unquoteValue(ref)
		if !envNameRe.MatchString(name) {
			return nil, fmt.Errorf("line %d: invalid env var name", lineNo)
		}
		if err := validateSecretRef(ref); err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		if seen[name] {
			return nil, fmt.Errorf("line %d: duplicate entry for %s", lineNo, name)
		}
		seen[name] = true
		entries = append(entries, profileEntry{Name: name, Ref: ref})
	}
	if len(entries) == 0 {
		return nil, errEmptyProfile
	}
	return entries, nil
}

// titleCommentRe is the comment line `opload init` writes above an entry:
// "# <title>  [<category>]".
var titleCommentRe = regexp.MustCompile(`^# (\S|\S.*\S)  \[[a-z_]+\]$`)

const (
	maxTitleLen    = 80   // characters, as shown
	maxRawTitleLen = 1024 // bytes; a longer one is not even looked at
)

// shownTitle returns an item title without the characters that show nothing, and
// without the spaces that this leaves at its ends.
func shownTitle(title string) string {
	shown := dropInvisible(title)
	if shown != title {
		shown = strings.Trim(shown, " ")
	}
	return shown
}

// profileTitles returns the item titles in content by entry name. The agent
// hands them to every client, and a comment can hold a pasted secret, so only
// the line directly above an entry counts, and only in exactly the form
// titleCommentRe describes, with a title of at most maxTitleLen printable
// characters. It is returned as shownTitle has it.
func profileTitles(content string) map[string]string {
	titles := make(map[string]string)
	above := ""
	for line := range strings.SplitSeq(content, "\n") {
		comment := above
		above = line
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		m := titleCommentRe.FindStringSubmatch(comment)
		if len(m) == 0 {
			continue
		}
		title := shownTitle(m[1])
		if title == "" || utf8.RuneCountInString(title) > maxTitleLen || strings.ContainsFunc(title, unprintable) {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(s, "export "), "=")
		// Held titles outlive this parse. Don't retain another copy of the
		// entire profile through a name or title substring.
		titles[strings.Clone(strings.TrimSpace(name))] = strings.Clone(title)
	}
	return titles
}

// unquoteValue strips one level of matching single or double quotes; op://
// refs with spaces in field labels are commonly written quoted.
func unquoteValue(v string) string {
	if len(v) >= 2 {
		if (v[0] == '\'' && v[len(v)-1] == '\'') || (v[0] == '"' && v[len(v)-1] == '"') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// profileChange is one entry to write, or with Remove or Rename set one to remove
// or rename; neither is ever inferred from the other fields. PrevRef is the
// reference the caller saw for Name, empty when Name must not exist yet. Comment
// is the comment line (without the leading "# ") put above an added entry; a
// replaced one keeps its own.
type profileChange struct {
	Name    string `json:"name"`
	Ref     string `json:"ref"`
	PrevRef string `json:"prev_ref,omitempty"`
	Comment string `json:"comment,omitempty"`

	// Not for `init`, the only request that carries changes.
	Remove  bool   `json:"-"` // uses only Name and PrevRef
	Rename  bool   `json:"-"` // uses only Name, PrevRef and NewName
	NewName string `json:"-"` // what Rename makes of Name
}

// mergeProfileEntries changes entries of the profile at path. It locks the
// file, reads it, calls decide with the entries it holds now (none when it is
// missing or empty) and writes the changes decide returns: all of them, or none
// when checkProfileChanges refuses one. decide runs with the lock held, so it
// must be quick and must not write the profile itself. Without changes nothing
// is written.
//
// Existing content is preserved: a replaced entry's line is rewritten in place;
// added entries go to the end; of a removed entry its line and the title comment
// above it are deleted, of a renamed one only the name changes. Neither of these
// two is counted: decide knows what it asked for. Creates the file (and its
// directory) if missing.
//
// The write is atomic: a temporary file in the directory of the real file
// (the symlink target, if the path is a symlink) is renamed over it. The file
// keeps its permission bits; a new one is 0600. The lock file stays next to the
// real file. A file that cannot be read or parsed is errBadProfile and is not
// touched, nor is one that the changes would make too large to be read again.
func mergeProfileEntries(path string,
	decide func(current []profileEntry) ([]profileChange, error),
) (added, replaced int, err error) {

	_, added, replaced, err = editProfileFile(path, decide)
	return added, replaced, err
}

// editProfileFile is mergeProfileEntries that also returns the content it wrote,
// nil when it wrote nothing.
func editProfileFile(path string,
	decide func(current []profileEntry) ([]profileChange, error),
) (written []byte, added, replaced int, err error) {

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, 0, 0, fmt.Errorf("create profile dir: %w", err)
	}
	target, created, err := profileWriteTarget(path)
	if err != nil {
		return nil, 0, 0, err
	}
	err = withFileLock(target, func() error {
		data, err := readProfileFile(target)
		missing := errors.Is(err, os.ErrNotExist)
		if err != nil && !missing {
			return badProfileError{fmt.Errorf("read profile: %w", err)}
		}
		current, err := parseProfileFile(path, data)
		if err != nil && !errors.Is(err, errEmptyProfile) {
			return err
		}
		changes, err := decide(current)
		if err != nil {
			return err
		}
		if err := checkProfileChanges(current, changes); err != nil {
			return err
		}
		if len(changes) == 0 {
			return nil
		}

		mode := os.FileMode(0600)
		if !missing {
			if mode, err = writableFileMode(target); err != nil {
				return fmt.Errorf("write profile: %w", err)
			}
		}
		content := string(data)
		if missing || (created && content == "") {
			content = profileHeader
		}
		content, writes, err := editInPlace(content, changes)
		if err != nil {
			return err
		}
		nAdded, nReplaced := 0, 0
		if len(writes) > 0 {
			content, nAdded, nReplaced = editProfile(content, writes)
		}
		if len(content) > maxProfileSize {
			return badProfileError{fmt.Errorf("the profile would grow past the limit of 1 MiB, so nothing was written; "+
				"remove something from it first: %s", path)}
		}
		if err := writeFileAtomic(target, []byte(content), mode); err != nil {
			return fmt.Errorf("write profile: %w", err)
		}
		written, added, replaced = []byte(content), nAdded, nReplaced
		return nil
	})
	return written, added, replaced, err
}

const profileHeader = `# opload profile — env var name = 1Password secret reference.
# Format is ` + "`op run --env-file`" + ` compatible. A running agent keeps its own
# list: after an edit, use the changed file in the Opload app, or run
# ` + "`opload agent stop`" + `.
`

// checkProfileChanges refuses changes that do not fit the entries now in the
// profile. An entry to add needs a name and a reference that are both not there
// yet. An entry to replace, remove or rename must still hold the reference the
// caller saw; other names may hold the same one. The new name of a renamed entry
// must not be there. A name, old or new, occurs at most once in changes.
func checkProfileChanges(current []profileEntry, changes []profileChange) error {
	refOf := make(map[string]string, len(current)) // the file only
	nameOf := make(map[string]string, len(current)+len(changes))
	for _, e := range current {
		refOf[e.Name] = e.Ref
		nameOf[e.Ref] = e.Name
	}
	seen := make(map[string]bool, len(changes))
	for _, c := range changes {
		names := []string{c.Name}
		if c.Rename {
			names = append(names, c.NewName)
		}
		for _, name := range names {
			if !envNameRe.MatchString(name) {
				return fmt.Errorf("invalid env var name %q", name)
			}
			if seen[name] {
				return fmt.Errorf("%s: more than once in one profile write", name)
			}
			seen[name] = true
		}
		if c.Remove && c.Rename {
			return fmt.Errorf("%s: cannot be both removed and renamed", c.Name)
		}
		have, exists := refOf[c.Name]
		if c.Remove || c.Rename {
			if !exists || have != c.PrevRef {
				return fmt.Errorf("%s: %w", c.Name, errProfileConflict)
			}
			if _, taken := refOf[c.NewName]; c.Rename && taken {
				return fmt.Errorf("%s: %w", c.NewName, errProfileConflict)
			}
			continue
		}
		if err := validateSecretRef(c.Ref); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		if c.PrevRef == "" {
			if exists {
				return fmt.Errorf("%s: %w", c.Name, errProfileConflict)
			}
			if holder, taken := nameOf[c.Ref]; taken {
				return fmt.Errorf("%s: %s already has this reference: %w", c.Name, holder, errProfileConflict)
			}
		} else if !exists || have != c.PrevRef {
			return fmt.Errorf("%s: %w", c.Name, errProfileConflict)
		}
		nameOf[c.Ref] = c.Name // a later addition must not claim it too
	}
	return nil
}

// editProfile applies checked changes that add or replace an entry to the content
// of a profile.
func editProfile(content string, changes []profileChange) (edited string, added, replaced int) {
	byName := make(map[string]profileChange, len(changes))
	for _, c := range changes {
		byName[c.Name] = c
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")

	// Replace lines for names that already exist.
	handled := make(map[string]bool)
	for i, line := range lines {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		name, _, ok := strings.Cut(strings.TrimPrefix(s, "export "), "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		c, wanted := byName[name]
		if !wanted {
			continue
		}
		lines[i] = formatProfileLine(profileEntry{Name: c.Name, Ref: c.Ref})
		handled[name] = true
		replaced++
	}

	// Append the rest.
	for _, c := range changes {
		if handled[c.Name] {
			continue
		}
		lines = append(lines, "")
		if c.Comment != "" {
			lines = append(lines, "# "+sanitizeComment(c.Comment))
		}
		lines = append(lines, formatProfileLine(profileEntry{Name: c.Name, Ref: c.Ref}))
		added++
	}
	return strings.Join(lines, "\n") + "\n", added, replaced
}

// editInPlace applies the removals and the renames among checked changes and
// returns the others. Unlike editProfile it leaves every other byte alone, the
// line ends and the end of the file included.
func editInPlace(content string, changes []profileChange) (edited string, writes []profileChange, err error) {
	for _, c := range changes {
		switch {
		case c.Remove:
			content = removeEntryLine(content, c.Name)
		case c.Rename:
			if content, err = renameEntry(content, c.Name, c.NewName); err != nil {
				return "", nil, err
			}
		default:
			writes = append(writes, c)
		}
	}
	return content, writes, nil
}

// entryNameAt returns where line, as parseProfile reads it, has the name of its
// entry. ok is false for a line without an entry.
func entryNameAt(line string) (start, end int, ok bool) {
	rest := strings.TrimLeftFunc(line, unicode.IsSpace)
	if strings.HasPrefix(rest, "#") {
		return 0, 0, false
	}
	rest = strings.TrimLeftFunc(strings.TrimPrefix(rest, "export "), unicode.IsSpace)
	name, _, ok := strings.Cut(rest, "=")
	start = len(line) - len(rest)
	return start, start + len(strings.TrimSpace(name)), ok
}

// removeEntryLine returns content without the line of the entry name and without
// the title comment directly above it.
func removeEntryLine(content, name string) string {
	lines := strings.SplitAfter(content, "\n")
	for i, line := range lines {
		start, end, ok := entryNameAt(line)
		if !ok || line[start:end] != name {
			continue
		}
		from := i
		if i > 0 && titleCommentRe.MatchString(strings.TrimSuffix(strings.TrimSuffix(lines[i-1], "\n"), "\r")) {
			from--
		}
		return strings.Join(slices.Delete(lines, from, i+1), "")
	}
	return content
}

// renameEntry returns content with the entry oldName called newName. It fails
// when anything but this name would read differently afterwards.
func renameEntry(content, oldName, newName string) (string, error) {
	lines := strings.SplitAfter(content, "\n")
	for i, line := range lines {
		if start, end, ok := entryNameAt(line); ok && line[start:end] == oldName {
			lines[i] = line[:start] + newName + line[end:]
			break
		}
	}
	edited := strings.Join(lines, "")
	before, err := parseProfile(content)
	if err != nil {
		return "", fmt.Errorf("rename %s: %w", oldName, err)
	}
	after, err := parseProfile(edited)
	if err != nil {
		return "", fmt.Errorf("rename %s: the result would be no profile: %w", oldName, err)
	}
	if !onlyRenamed(before, after, oldName, newName) {
		return "", fmt.Errorf("rename %s: more than its name would change, so nothing was written", oldName)
	}
	return edited, nil
}

// onlyRenamed reports whether after holds the entries of before, in the same
// order and with the same references, with oldName called newName and no other
// name changed.
func onlyRenamed(before, after []profileEntry, oldName, newName string) bool {
	want := slices.Clone(before)
	i := slices.IndexFunc(want, func(e profileEntry) bool { return e.Name == oldName })
	if i < 0 {
		return false
	}
	want[i].Name = newName
	return slices.Equal(after, want)
}

// writableFileMode returns the permission bits of path. It fails for a file the
// user made read-only, which a rename would replace all the same.
func writableFileMode(path string) (os.FileMode, error) {
	f, info, err := openRegularFile(path, os.O_WRONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return info.Mode().Perm(), nil
}

// profileWriteTarget returns the real file behind the profile path. The target
// of a dangling symlink is created empty first (created is then true): only the
// kernel knows where the link leads, and every writer must resolve to the same
// file, and with it to the same lock.
func profileWriteTarget(path string) (target string, created bool, err error) {
	target, dangling, err := resolveProfileTarget(path)
	if err != nil {
		return "", false, fmt.Errorf("resolve profile path: %w", err)
	}
	if !dangling {
		return target, false, nil
	}
	if err := createThroughLink(path); err != nil {
		return "", false, fmt.Errorf("write profile: %s is a symlink whose target cannot be written: %w", path, err)
	}
	if target, err = filepath.EvalSymlinks(path); err != nil {
		return "", false, fmt.Errorf("resolve profile path: %w", err)
	}
	return target, true, nil
}

// createThroughLink creates the missing target of the symlink path, mode 0600.
// It keeps the content of one that another writer has created meanwhile.
func createThroughLink(path string) error {
	f, _, err := openRegularFile(path, os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	// The mode passed to OpenFile is subject to the umask; set it exactly.
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// resolveProfileTarget returns the real file behind the profile path, so a
// rename never replaces a symlink. dangling is true when path is a symlink whose
// target does not exist yet: the kernel (not this code) knows where the link
// leads, so the caller creates the file by opening path.
func resolveProfileTarget(path string) (target string, dangling bool, err error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	_, lerr := os.Lstat(path)
	return path, lerr == nil, nil
}

// writeFileAtomic writes data to a temporary file next to path and renames it
// over path; on any failure the temporary file is removed and path is untouched.
func writeFileAtomic(path string, data []byte, mode os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func formatProfileLine(e profileEntry) string {
	ref := e.Ref
	// Quote refs containing spaces (field labels may have them) so the file
	// stays valid for stricter dotenv parsers.
	if strings.ContainsAny(ref, " \t") {
		ref = `"` + ref + `"`
	}
	return e.Name + "=" + ref
}

// parseTTL parses a cache lifetime. Its errors read on from the setting's name
// and never contain s.
func parseTTL(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, errors.New("must be a duration such as 45m or 24h")
	}
	if d <= 0 {
		return 0, errors.New("must be positive")
	}
	return d, nil
}

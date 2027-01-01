// settings.go — agent.env, the settings an agent reads when it starts. An agent
// that was not started from a shell has none of the shell's environment, so
// they need a file. The environment wins over the file; an empty value counts
// as not set in both.
//
// OPLOAD_ACCOUNT says which account's secrets the agent asks for, so the file is
// trusted only when nobody but the current user can have written it. Errors name the line and
// the key, never the value.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const settingsFileName = "agent.env"

// The settings agent.env knows.
const (
	keyCacheTTL = "OPLOAD_CACHE_TTL"
	keyClearOn  = "OPLOAD_CLEAR_ON"
	keyAccount  = "OPLOAD_ACCOUNT"
)

// Variables of 1Password's own tools.
const (
	envAccount = "OP_ACCOUNT" // the agent reads it when keyAccount is not set
	// Not passed to the agent; `opload doctor` says that it has no use here.
	envServiceToken = "OP_SERVICE_ACCOUNT_TOKEN" //nolint:gosec // G101: the name of a variable
)

var settingsKeys = []string{keyCacheTTL, keyClearOn, keyAccount}

// errBadSettings is wrapped by every error of loading agent.env.
var errBadSettings = errors.New("bad agent settings")

type agentSettings struct {
	path    string
	values  map[string]string // known keys with a non-empty value
	unknown []string          // names this build does not know, in file order
}

// lookup returns the effective value of key: the environment, then the file,
// then "" for the caller's default.
func (s agentSettings) lookup(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return s.values[key]
}

// settingsPath is $XDG_CONFIG_HOME/opload/agent.env, else
// ~/.config/opload/agent.env. OPLOAD_PROFILE does not move it.
func settingsPath() (string, error) {
	return settingsPathFrom(os.Getenv)
}

func settingsPathFrom(getenv func(string) string) (string, error) {
	if d := xdgDir(getenv, "XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "opload", settingsFileName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("agent settings path: %w", err)
	}
	return filepath.Join(home, ".config", "opload", settingsFileName), nil
}

// loadAgentSettings reads and checks agent.env. A missing file is no error. A
// bad value for a known key is one; an unknown key is only reported, so a file
// from a newer build does not stop an older one.
func loadAgentSettings() (agentSettings, error) {
	path, err := settingsPath()
	if err != nil {
		return agentSettings{}, fmt.Errorf("%w: %w", errBadSettings, err)
	}
	return parseSettingsFile(path, "")
}

// storedSetting returns the value agent.env holds for key, or "" when it holds
// none. Only the lines that set key are checked: a bad one for another key must
// not make this one look unset.
func storedSetting(path, key string) (string, error) {
	s, err := parseSettingsFile(path, key)
	return s.values[key], err
}

// parseSettingsFile reads and checks the settings file at path; a missing one
// holds nothing. With only set to a known key, every line that does not set that
// key is skipped, a bad one too.
func parseSettingsFile(path, only string) (agentSettings, error) {
	s := agentSettings{path: path, values: map[string]string{}}
	data, err := readSettingsFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return agentSettings{}, err
	}
	seen := make(map[string]bool)
	lineNo := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		lineNo++
		key, value, err := parseSettingLine(line)
		if only != "" && (err != nil || key != only) {
			continue
		}
		if err != nil {
			return agentSettings{}, fmt.Errorf("%w: %s: line %d: %w", errBadSettings, path, lineNo, err)
		}
		if key == "" {
			continue
		}
		if !slices.Contains(settingsKeys, key) {
			if !seen[key] {
				s.unknown = append(s.unknown, key)
			}
			seen[key] = true
			continue
		}
		if seen[key] {
			return agentSettings{}, fmt.Errorf("%w: %s: line %d: duplicate entry for %s", errBadSettings, path, lineNo, key)
		}
		seen[key] = true
		if value == "" {
			continue
		}
		if err := validateSetting(key, value); err != nil {
			return agentSettings{}, fmt.Errorf("%w: %s: line %d: %w", errBadSettings, path, lineNo, err)
		}
		s.values[key] = value
	}
	return s, nil
}

// readSettingsFile returns the content of agent.env after checking that only
// the current user can write it. The checks run on the open handle, so the
// checked file is the one that is read. A missing file is os.ErrNotExist.
func readSettingsFile(path string) ([]byte, error) {
	f, info, err := openRegularFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadSettings, err)
	}
	defer f.Close()
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("%w: cannot tell who owns %s", errBadSettings, path)
	}
	if err := checkOwner(stat.Uid); err != nil {
		return nil, fmt.Errorf("%w: %s %w", errBadSettings, path, err)
	}
	if perm := info.Mode().Perm(); perm&0022 != 0 {
		return nil, fmt.Errorf("%w: %s has mode %o, so other users could change what the agent does; "+
			"if you trust its contents, fix it with: chmod 600 %s", errBadSettings, path, perm, path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadSettings, err)
	}
	return data, nil
}

// checkOwner refuses a file that belongs to another user.
func checkOwner(uid uint32) error {
	if int(uid) != os.Getuid() {
		return fmt.Errorf("is owned by uid %d, not you (uid %d)", uid, os.Getuid())
	}
	return nil
}

// parseSettingLine splits one line the way parseProfile does. A blank line or a
// comment has an empty key. It does not judge the key or the value.
func parseSettingLine(line string) (key, value string, err error) {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return "", "", nil
	}
	key, value, ok := strings.Cut(strings.TrimPrefix(s, "export "), "=")
	if !ok {
		return "", "", errors.New("expected KEY=value")
	}
	key = strings.TrimSpace(key)
	if !envNameRe.MatchString(key) {
		return "", "", errors.New("invalid setting name")
	}
	return key, unquoteValue(strings.TrimSpace(value)), nil
}

// validateSetting checks a non-empty value for a known key. Its errors name the
// key and never contain the value.
func validateSetting(key, value string) error {
	// A line break would let a value add a line of its own to the file.
	if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("%s must not contain control characters", key)
	}
	switch key {
	case keyCacheTTL:
		if _, err := parseTTL(value); err != nil {
			return fmt.Errorf("%s %w", key, err)
		}
	case keyClearOn:
		if _, err := parseClearPolicy(value); err != nil {
			return fmt.Errorf("%s %w", key, err)
		}
	}
	return nil
}

// writeSetting stores value for key in agent.env, or removes key when value is
// nil. All other lines stay as they are, and their values are not checked: a
// bad one must not block repairing this one. A file the loader would refuse to
// trust is refused here too, because rewriting it as 0600 would make another
// user's content look trusted.
func writeSetting(key string, value *string) error {
	if value != nil {
		if err := validateSetting(key, *value); err != nil {
			return err
		}
		// Checked before the disk is touched, so a refusal creates nothing.
		if !settingReadsBack(key+"="+*value, key, *value) {
			return errCannotStore(key)
		}
	}
	path, err := settingsPath()
	if err != nil {
		return err
	}
	if value == nil {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil // nothing to remove, so create nothing either
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	target, err := settingsTarget(path)
	if err != nil {
		return fmt.Errorf("resolve settings path: %w", err)
	}
	return withFileLock(target, func() error {
		data, err := readSettingsFile(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		content := editSetting(string(data), key, value)
		if value != nil && !settingReadsBack(content, key, *value) {
			return errCannotStore(key)
		}
		if err := writeFileAtomic(target, []byte(content), 0600); err != nil {
			return fmt.Errorf("write agent settings: %w", err)
		}
		return nil
	})
}

func errCannotStore(key string) error {
	return fmt.Errorf("%s: surrounding quotes and spaces cannot be stored", key)
}

// settingsTarget returns the real file behind path. The target of a dangling
// symlink is created empty first, so that every writer resolves to the same
// file, and with it to the same lock, and the rename never replaces the link.
func settingsTarget(path string) (string, error) {
	target, dangling, err := resolveProfileTarget(path)
	if err != nil || !dangling {
		return target, err
	}
	if err := createThroughLink(path); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// editSetting replaces the first line that sets key and drops any further ones;
// a new key goes to the end. A nil value drops them all.
func editSetting(content, key string, value *string) string {
	var out []string
	done := value == nil
	for line := range strings.SplitSeq(content, "\n") {
		if k, _, err := parseSettingLine(line); err != nil || k != key {
			out = append(out, line)
			continue
		}
		if !done {
			out = append(out, key+"="+*value)
			done = true
		}
	}
	edited := strings.Join(out, "\n")
	if done {
		return edited
	}
	if edited != "" && !strings.HasSuffix(edited, "\n") {
		edited += "\n"
	}
	return edited + key + "=" + *value + "\n"
}

// settingReadsBack reports whether content sets key exactly once, to value. It
// ignores every other line.
func settingReadsBack(content, key, value string) bool {
	found := 0
	for line := range strings.SplitSeq(content, "\n") {
		k, v, err := parseSettingLine(line)
		if err != nil || k != key {
			continue
		}
		if v != value {
			return false
		}
		found++
	}
	return found == 1
}

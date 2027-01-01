// configcmd.go — `opload config`: read and edit agent.env.
package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

const configUsage = `usage: opload config get KEY
       opload config set KEY VALUE
       opload config unset KEY
       opload config path

Settings in agent.env, which the agent reads when it starts. An environment
variable of the same name wins over the file.

  OPLOAD_CACHE_TTL             how long the agent keeps a secret, such as 45m or 24h
  OPLOAD_CLEAR_ON              off, lock, sleep or lock,sleep
  OPLOAD_ACCOUNT               the 1Password account: the name at the top of its
                               sidebar, or its id
`

func runConfig(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return configUsageError(stderr)
	}
	// Looked for only before VALUE, which may be anything.
	if isHelpFlag(args[0]) || (len(args) > 1 && isHelpFlag(args[1])) { //nolint:gosec // G602 false positive: the length is checked
		fmt.Fprint(stderr, configUsage)
		return silentError{exit: exitHelp}
	}
	sub, rest := args[0], args[1:] //nolint:gosec // G602 false positive: len(args) == 0 returned above
	wantArgs := map[string]int{"path": 0, cmdGet: 1, "unset": 1, "set": 2}
	if n, ok := wantArgs[sub]; !ok || len(rest) != n {
		return configUsageError(stderr)
	}
	if sub == "path" {
		path, err := settingsPath()
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, path)
		return nil
	}

	key := rest[0] //nolint:gosec // G602 false positive: wantArgs checked the count
	if !slices.Contains(settingsKeys, key) {
		// Not echoed: with swapped arguments it would be the value.
		return usageError(stderr, "unknown setting; known settings: "+strings.Join(settingsKeys, ", "))
	}
	var value *string
	switch sub {
	case cmdGet:
		return runConfigGet(key, stdout)
	case "set":
		value = &rest[1] //nolint:gosec // G602 false positive: wantArgs checked the count
		if *value == "" {
			return errors.New("an empty value counts as not set; use: opload config unset " + key)
		}
	}
	if err := writeSetting(key, value); err != nil {
		return err
	}
	fmt.Fprintln(stderr, "saved; applies when the agent next starts")
	return nil
}

// runConfigGet prints what the file holds, whatever the environment says.
func runConfigGet(key string, stdout io.Writer) error {
	path, err := settingsPath()
	if err != nil {
		return err
	}
	value, err := storedSetting(path, key)
	if err != nil {
		return err
	}
	if value == "" {
		return fmt.Errorf("%s is not set in %s", key, path)
	}
	fmt.Fprintln(stdout, value)
	return nil
}

func configUsageError(stderr io.Writer) error {
	fmt.Fprint(stderr, configUsage)
	return silentError{exit: exitUsage}
}

func isHelpFlag(arg string) bool { return arg == "-h" || arg == "--help" }

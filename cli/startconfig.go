// startconfig.go — the checks every agent start makes before anything is
// spawned, locked or bound, so a start that cannot work is reported where it
// was asked for and leaves nothing behind.
package main

import (
	"fmt"
	"os"
	"time"
)

// Codes of a startError.
const (
	startCodeBadSettings = "bad_settings"
	startCodeLockWatch   = "lock_watch_unavailable"
)

// startError is a reason not to start an agent, with a code for programs.
type startError struct {
	code string
	err  error
}

func (e *startError) Error() string { return e.err.Error() }
func (e *startError) Unwrap() error { return e.err }

// startConfig is what validateAgentStart found.
type startConfig struct {
	TTL      time.Duration // effective cache lifetime
	ClearOn  clearPolicy   // which events make the agent forget its values
	Settings agentSettings // agent.env
}

// validateAgentStart checks everything an agent needs to start: agent.env, the
// effective cache lifetime, and the clear policy, which this
// system must be able to honour. It changes nothing. Its errors are startErrors.
func validateAgentStart() (startConfig, error) {
	settings, err := loadAgentSettings()
	if err != nil {
		return startConfig{}, &startError{startCodeBadSettings, err}
	}
	ttl := defaultTTL
	if v := settings.lookup(keyCacheTTL); v != "" {
		if ttl, err = parseTTL(v); err != nil {
			return startConfig{}, &startError{startCodeBadSettings, fmt.Errorf("%s %w", keyCacheTTL, err)}
		}
	}
	var clearOn clearPolicy
	if v := settings.lookup(keyClearOn); v != "" {
		if clearOn, err = parseClearPolicy(v); err != nil {
			return startConfig{}, &startError{startCodeBadSettings, fmt.Errorf("%s %w", keyClearOn, err)}
		}
	}
	if err := checkClearPolicy(clearOn); err != nil {
		return startConfig{}, err
	}
	return startConfig{TTL: ttl, ClearOn: clearOn, Settings: settings}, nil
}

// applyAgentSettings puts the values of agent.env into this process's
// environment where it has none, so everything that reads the environment, the
// SDK's client included, sees them. Only the agent may call it: `opload shell`
// hands its own environment to a subshell, so a client must not change it.
func applyAgentSettings(s agentSettings) error {
	for _, key := range settingsKeys {
		value := s.values[key]
		if value == "" || os.Getenv(key) != "" {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("apply %s: %w", key, err)
		}
	}
	return nil
}

// status.go — the `status` request: what the menu bar app and `opload agent
// status` show. It goes to every client of the socket, so it holds no value,
// and of the profile's comments only the titles profileTitles accepts.
package main

import (
	"os"
	"strings"
	"time"
	"unicode"
)

type agentStatus struct {
	PID        int    `json:"pid"`
	StartedAt  string `json:"started_at"`
	Profile    string `json:"profile"`
	TTLSeconds int64  `json:"ttl_seconds"`
	// Why Entries is empty, unset when the profile loaded.
	ProfileError     string        `json:"profile_error,omitempty"`
	ProfileErrorCode string        `json:"profile_error_code,omitempty"`
	Entries          []entryStatus `json:"entries"` // never null
	// How the file differs from the agent's list, unset when it does not.
	ProfileChange *profileChanges `json:"profile_change,omitempty"`
	Fetching      *fetchState     `json:"fetching,omitempty"`
	AuditDir      string          `json:"audit_dir"` // empty when it cannot be determined
	// What the agent's own process sees, for `opload doctor` to compare with
	// the shell's: the agent keeps the environment it was spawned with.
	OpAccount string `json:"op_account"` // the account of the desktop sign-in, empty when unset
	// An abandoned call is still out: a 1Password prompt is probably open, and
	// nothing that needs 1Password works until it is closed.
	PromptOpen bool   `json:"prompt_open"`
	ClearOn    string `json:"clear_on"`   // the clearPolicy in force, "off" by default
	LockWatch  string `json:"lock_watch"` // the last known state: active or inactive
	// How many values the agent holds in all, expired ones included: what a clear
	// would drop.
	CachedValues int `json:"cached_values"`
}

type entryStatus struct {
	Name     string `json:"name"`
	Vault    string `json:"vault"`
	Title    string `json:"title,omitempty"`
	CachedAt string `json:"cached_at,omitempty"`
	// ExpiresAt is set while a value is held, also when it has passed.
	ExpiresAt string `json:"expires_at,omitempty"`
	Fresh     bool   `json:"fresh"`
	// The last failed read, unset again by the next successful one.
	LastError     string `json:"last_error,omitempty"`
	LastErrorCode string `json:"last_error_code,omitempty"`
	LastErrorAt   string `json:"last_error_at,omitempty"`
}

// fetchState says what the agent is waiting for while it asks 1Password. It is not
// changed once a status can see it.
type fetchState struct {
	Since string `json:"since"`
	Kind  string `json:"kind"` // fetchKindLoad or the name of the request
	Actor string `json:"actor,omitempty"`
	Via   string `json:"via,omitempty"`
}

// fetchKindLoad is the kind of every request that reads profile secrets.
const fetchKindLoad = "load"

// readError is a failed read of one reference.
type readError struct {
	text, code string
	at         time.Time
}

const maxLastErrorLen = 200

// lastErrorText is the first line of a failure's text, which can be anything
// 1Password said, made safe to show and cut to maxLastErrorLen characters.
func lastErrorText(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = printable(s)
	if runes := []rune(s); len(runes) > maxLastErrorLen {
		return string(runes[:maxLastErrorLen])
	}
	return s
}

// printable returns s with every unprintable character replaced by '?'.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unprintable(r) {
			return '?'
		}
		return r
	}, s)
}

// unprintable reports whether r is a control character, one that shows nothing
// (bidirectional marks, zero-width characters, variation selectors, tags, blank
// letters), or what invalid UTF-8 decodes to. Ordinary spaces are printable.
func unprintable(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
		unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) ||
		r == 0x2800 || // the blank braille pattern, a symbol to Unicode
		r == unicode.ReplacementChar
}

// dropInvisible returns s without the characters that only show nothing, such as
// the variation selector of an emoji. What can break or reorder a line stays:
// control characters, separators, bidirectional marks and invalid UTF-8.
func dropInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		if unprintable(r) && r != unicode.ReplacementChar &&
			!unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			return -1
		}
		return r
	}, s)
}

// handleStatus takes only s.mu, never the turn, and does not ask the lock watch,
// so it answers while 1Password waits for an approval.
func (s *agentServer) handleStatus(req agentRequest) agentResponse {
	// Whole seconds, rounded up, so a sub-second TTL does not display as 0s.
	ttlSeconds := int64(s.ttl / time.Second)
	if s.ttl%time.Second != 0 {
		ttlSeconds++
	}
	st := &agentStatus{
		PID:        os.Getpid(),
		StartedAt:  s.startedAt.UTC().Format(time.RFC3339),
		TTLSeconds: ttlSeconds,
		OpAccount:  accountName(os.Getenv),
		ClearOn:    s.clearOn.String(),
		LockWatch:  s.watch.state(),
	}
	st.AuditDir, _ = auditLogDir() //nolint:errcheck // reported as ""

	var entries []profileEntry
	var titles map[string]string
	list := s.heldList()
	path, err := requestProfilePath(req)
	if list == nil && err != nil {
		st.Profile = "(unresolvable: " + err.Error() + ")"
	} else {
		if list == nil {
			list = readSecretList(path)
			titles = profileTitles(string(list.data))
		} else {
			titles = list.titles
			st.ProfileChange, _ = s.profileChanged()
		}
		st.Profile, entries, err = list.path, list.entries, list.err
	}
	if err != nil {
		st.ProfileError, st.ProfileErrorCode = err.Error(), errorCodeOf(err)
	}

	now := nowFunc()
	st.Entries = make([]entryStatus, 0, len(entries))
	s.mu.Lock()
	defer s.mu.Unlock()
	st.Fetching = s.fetching
	st.PromptOpen = s.promptOpenLocked()
	st.CachedValues = len(s.values)
	for _, e := range entries {
		es := entryStatus{Name: e.Name, Vault: refVault(e.Ref), Title: titles[e.Name]}
		if cv, ok := s.values[e.Ref]; ok {
			es.CachedAt = cv.fetchedAt.UTC().Format(time.RFC3339)
			es.ExpiresAt = cv.fetchedAt.Add(s.ttl).UTC().Format(time.RFC3339)
			es.Fresh = now.Sub(cv.fetchedAt) <= s.ttl
		}
		if last, ok := s.lastErrors[e.Ref]; ok {
			es.LastError, es.LastErrorCode = last.text, last.code
			es.LastErrorAt = last.at.UTC().Format(time.RFC3339)
		}
		st.Entries = append(st.Entries, es)
	}
	return agentResponse{OK: true, Status: st}
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	auditRetentionDays = 14
	unknownValue       = "unknown"
	// auditSchemaVersion identifies the auditEntry layout so downstream log
	// parsers have a discriminator. Bump only on incompatible field changes;
	// additive fields do not require a bump.
	auditSchemaVersion = 1
)

type auditEntry struct {
	V     int    `json:"v"`
	Ts    string `json:"ts"`
	PID   int    `json:"pid"`
	PPID  int    `json:"ppid"`
	PName string `json:"pname"`
	User  string `json:"user"`
	Vault string `json:"vault,omitempty"`
	Item  string `json:"item,omitempty"`
	// ItemID is the 1Password ID of the item a picker request named; Item is the
	// name of a profile entry.
	ItemID string `json:"item_id,omitempty"`
	Mode   string `json:"mode"`
	// pointer so false serialises as false; nil omits the field
	Cached *bool  `json:"cached,omitempty"`
	Error  string `json:"error,omitempty"`
	// Mode "clear" only: what asked for it and how many values it dropped, 0
	// included.
	Source  string `json:"source,omitempty"`
	Cleared *int   `json:"cleared,omitempty"`
	// Mode "cancel" only: whether a request was there that it ended.
	Cancelled *bool `json:"cancelled,omitempty"`
	// Mode "add" only: the entry was already there and nothing was written.
	Existing bool `json:"existing,omitempty"`
	// Modes "remove" and "rename" only: the profile was changed. Item is the new
	// name of a rename, OldName the one before.
	Removed bool   `json:"removed,omitempty"`
	Renamed bool   `json:"renamed,omitempty"`
	OldName string `json:"old_name,omitempty"`
	// Mode "profile_changed" only: how the profile file differs from the agent's
	// list, by the names of the entries.
	Change string `json:"change,omitempty"`
	// Who sent the request, as callerInfo has it: attribution only. Actor is
	// missing when the caller could not be traced, Trace too when the agent acted
	// on its own.
	Actor   string `json:"actor,omitempty"`
	Via     string `json:"via,omitempty"`
	Context string `json:"context,omitempty"`
	Trace   string `json:"trace,omitempty"`
}

// currentUsername resolves the invoking user, memoized per process: the user
// never changes during a run, but writeAuditEntry is called once per resolved
// secret. It's a swappable var so tests can stub it.
var currentUsername = sync.OnceValue(defaultUsername)

func defaultUsername() string {
	u, err := user.Current()
	if err != nil {
		return unknownValue
	}
	return u.Username
}

// auditPurge tracks the UTC day old logs were last purged, so purging runs
// once per day rather than after every entry (the retention cutoff advances
// daily) and still runs daily in the long-lived agent.
var auditPurge struct {
	mu      sync.Mutex
	lastDay string
}

// auditWriteFailures counts the entries this process could not write.
var auditWriteFailures atomic.Int64

// marshalAudit is swappable so that a test can fail it.
var marshalAudit = json.Marshal

// writeAuditEntry appends one JSONL record. Process identity fields are stamped
// from this process only when unset and no caller was traced: a client that gave
// no pid and could not be traced must not look like the agent itself.
func writeAuditEntry(entry auditEntry, errOut io.Writer) {
	now := nowFunc()
	entry.V = auditSchemaVersion
	entry.Ts = now.UTC().Format(time.RFC3339)
	if entry.PID == 0 && entry.Trace == "" {
		entry.PID = os.Getpid()
		entry.PPID = os.Getppid()
		entry.PName = cachedParentProcessName()
	}
	entry.User = currentUsername()

	failed := func(step string, err error) {
		auditWriteFailures.Add(1)
		fmt.Fprintf(errOut, "warn: audit log %s: %v\n", step, err)
	}
	dir, err := auditLogDir()
	if err != nil {
		failed("dir", err)
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		failed("mkdir", err)
		return
	}

	day := now.UTC().Format(time.DateOnly)
	filename := "access-" + day + ".log"
	path := filepath.Join(dir, filename)

	// An open that blocks would keep the agent, and its values, from ending.
	f, _, err := openRegularFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		failed("open", err)
		return
	}

	data, err := marshalAudit(entry)
	if err != nil {
		f.Close()
		failed("marshal", err)
		return
	}
	data = append(data, '\n')
	if _, err := f.Write(data); err != nil {
		f.Close()
		failed("write", err)
		return
	}
	f.Close()

	// Purge stale logs once per UTC day: the cutoff advances daily, so
	// re-scanning the directory after every entry is pure overhead.
	auditPurge.mu.Lock()
	defer auditPurge.mu.Unlock()
	if auditPurge.lastDay != day {
		auditPurge.lastDay = day
		purgeOldAuditLogs(dir, now, errOut)
	}
}

// refVault returns the vault component of an op://vault/item/field ref
// (already checked by validateSecretRef when the profile loaded).
func refVault(ref string) string {
	vault, _, _ := strings.Cut(strings.TrimPrefix(ref, "op://"), "/")
	return vault
}

// cachedParentProcessName resolves the parent process name once per process.
// The parent never changes during a run, but writeAuditEntry may be called
// once per secret, so the previous per-call `ps` fork was N subprocess spawns
// for N secrets. parentProcessName is a package var so tests can stub it.
var cachedParentProcessName = sync.OnceValue(func() string {
	return parentProcessName(os.Getppid())
})

var parentProcessName = defaultParentProcessName

// psParentProcessName forks `ps` to read the parent command name. Used as the
// fallback where no cheaper OS-specific source is available.
func psParentProcessName(ppid int) string {
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(ppid)).Output() //nolint:gosec // ppid is an int, no injection risk
	if err != nil {
		return unknownValue
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return unknownValue
	}
	return name
}

func purgeOldAuditLogs(dir string, now time.Time, errOut io.Writer) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.AddDate(0, 0, -auditRetentionDays)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "access-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		dateStr := strings.TrimPrefix(name, "access-")
		dateStr = strings.TrimSuffix(dateStr, ".log")
		fileDate, err := time.Parse(time.DateOnly, dateStr)
		if err != nil {
			continue
		}
		if fileDate.Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				fmt.Fprintf(errOut, "warn: audit log purge %s: %v\n", name, err)
			}
		}
	}
}

// defaultParentProcessName uses the `ps` fallback. The result is memoized once
// per process by cachedParentProcessName, so this forks at most once per run.
func defaultParentProcessName(ppid int) string {
	return psParentProcessName(ppid)
}

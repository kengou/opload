// audit_query.go — the `opload audit` subcommand: query the agent's JSONL
// activity log (what the agent handled, when, and for which client process)
// as a debugging aid. On macOS the agent asks the kernel which process sent a
// request and derives the names from its chain of parents; elsewhere, and where
// that fails, the client's own account is all there is. Any program can choose
// its name, and the log is writable by the user, so this is not a tamper-evident
// audit trail. Read-only; never writes audit entries itself.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type auditFilter struct {
	since        time.Duration
	item         string
	vault        string
	mode         string
	uncachedOnly bool
	errorsOnly   bool
}

// parseSinceDuration parses --since values; on top of time.ParseDuration it
// accepts a day suffix (7d), the natural unit for a 14-day retained log.
func parseSinceDuration(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 || days > int(math.MaxInt64/(24*time.Hour)) {
			return 0, fmt.Errorf("invalid --since %q: expected a positive day count like 7d", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid --since %q: use a duration like 7d, 24h, or 90m", s)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--since must be positive, got %s", s)
	}
	return d, nil
}

func runAudit(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f auditFilter
	sinceFlag := fs.String("since", "", "only entries newer than this (e.g. 7d, 24h, 90m; default: all retained)")
	fs.StringVar(&f.item, "item", "", "only entries whose item contains this: the profile env-var name, e.g. JIRA_PAT (case-insensitive)")
	fs.StringVar(&f.vault, "vault", "", "only entries whose vault (from the op:// ref) contains this (case-insensitive)")
	fs.StringVar(&f.mode, "mode", "", "only entries with this exact mode (get, warm, export, cancel, remove, rename, use_profile, restore_profile, profile_changed, vaults, items, fields, add, doctor, reload, clear)")
	fs.BoolVar(&f.uncachedOnly, "uncached", false, "only secrets asked of 1Password (cache misses)")
	fs.BoolVar(&f.errorsOnly, "errors", false, "only entries that recorded an error")
	jsonOut := fs.Bool("json", false, "print matching entries as JSON lines instead of a table (raw data, not cleaned for a terminal)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `opload audit — query the agent's activity log

The agent records one JSON line per entry it serves or reads (profile env-var
name as the item, vault, mode, cache hit/miss, the process that asked; never
secret values), one per clear, with what asked for it as the item, one per
cancel of the loads under way, and one per request for the vaults, items or
fields to choose a new entry from, to add, remove or rename an entry, or for
the checks of the app's Doctor screen. A profile that something else changed has
one, too, and so has what you did about it;
values a shell already exported are not logged. This command filters and prints
those records, e.g.:

  opload audit --since 7d --item gitlab       # requests that handled the GitLab token
  opload audit --since 24h --uncached          # secrets asked of 1Password today
  opload audit --errors --json                 # failed requests, for scripts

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
	if *sinceFlag != "" {
		var err error
		if f.since, err = parseSinceDuration(*sinceFlag); err != nil {
			return err
		}
	}

	entries, err := collectAuditEntries(f, nowFunc(), stderr)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		// --json output is read by programs: no matches means no lines at all.
		if !*jsonOut {
			fmt.Fprintln(stdout, "no matching audit entries")
		}
		return nil
	}

	if *jsonOut {
		for _, e := range entries {
			line, err := json.Marshal(e)
			if err != nil {
				return err
			}
			fmt.Fprintln(stdout, string(line))
		}
		return nil
	}
	return printAuditTable(stdout, entries)
}

// collectAuditEntries reads every retained access-*.log, skipping whole files
// that predate the cutoff day, and returns the matching entries in time order.
// What is no regular file holds no entries: it is skipped with a note on stderr.
func collectAuditEntries(f auditFilter, now time.Time, stderr io.Writer) ([]auditEntry, error) {
	dir, err := auditLogDir()
	if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var cutoff time.Time
	if f.since > 0 {
		cutoff = now.Add(-f.since)
	}

	var out []auditEntry
	for _, fe := range files {
		name := fe.Name()
		if fe.IsDir() || !strings.HasPrefix(name, "access-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		if !cutoff.IsZero() {
			dateStr := strings.TrimSuffix(strings.TrimPrefix(name, "access-"), ".log")
			if d, err := time.Parse(time.DateOnly, dateStr); err == nil && d.Before(cutoff.UTC().Truncate(24*time.Hour)) {
				continue // whole file is older than the cutoff day
			}
		}
		_, err := readAuditFile(filepath.Join(dir, name), func(line []byte) {
			var e auditEntry
			if json.Unmarshal(line, &e) == nil && auditMatches(e, f, cutoff) {
				out = append(out, e)
			}
		})
		if errors.Is(err, errNotRegular) {
			fmt.Fprintf(stderr, "warn: audit log skipped: %v\n", err)
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	// RFC3339 UTC timestamps are fixed-width, so lexical order is time order.
	// Preserve file order among writes within the same second.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Ts < out[j].Ts })
	return out, nil
}

// Allow a whole profile-sized field, JSON escaping and metadata, but never
// buffer an unbounded line from a damaged log.
const maxAuditLineBytes = 8 * maxProfileSize

// readAuditFile counts newlines for doctor and optionally visits each line for
// audit. Read only what was present at open, even if a writer keeps appending.
// Only a requested line larger than the reader's buffer needs a separate copy.
func readAuditFile(path string, visit func([]byte)) (int, error) {
	f, info, err := openRegularFile(path, os.O_RDONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	r := bufio.NewReader(io.LimitReader(f, info.Size()))
	var partial []byte
	skipping := false
	lines := 0
	for {
		line, err := r.ReadSlice('\n')
		if visit != nil && !skipping {
			if len(partial)+len(line) > maxAuditLineBytes {
				skipping = true
				partial = nil
			} else if len(partial) > 0 || errors.Is(err, bufio.ErrBufferFull) {
				partial = append(partial, line...)
				line = partial
			}
		}
		switch {
		case err == nil:
			lines++
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case !errors.Is(err, io.EOF):
			return 0, err
		}
		if visit != nil && !skipping && len(line) != 0 {
			visit(line)
		}
		partial = nil
		skipping = false
		if err != nil { // EOF, possibly after a line without its final newline
			return lines, nil
		}
	}
}

func auditMatches(e auditEntry, f auditFilter, cutoff time.Time) bool {
	if !cutoff.IsZero() {
		ts, err := time.Parse(time.RFC3339, e.Ts)
		if err != nil || ts.Before(cutoff) {
			return false
		}
	}
	// the old name too, so that a name also finds the rename that ended it
	hasItem := func(name string) bool { return strings.Contains(strings.ToLower(name), strings.ToLower(f.item)) }
	if f.item != "" && !hasItem(e.Item) && !hasItem(e.OldName) {
		return false
	}
	if f.vault != "" && !strings.Contains(strings.ToLower(e.Vault), strings.ToLower(f.vault)) {
		return false
	}
	if f.mode != "" && e.Mode != f.mode {
		return false
	}
	if f.uncachedOnly && (e.Cached == nil || *e.Cached) {
		return false
	}
	if f.errorsOnly && e.Error == "" {
		return false
	}
	return true
}

// auditProcess is the text of the PROCESS column: who asked, or what the client
// said about itself when nothing was traced. A traced caller without a name is
// unknown; the client's claim must not stand in for it. A clear without either,
// and every changed profile, was the agent's own: its process fields are the
// agent's.
func auditProcess(e auditEntry) string {
	if e.Mode == auditModeProfileChanged || e.Mode == agentOpClear && e.Actor == "" && e.Trace == "" {
		return "opload"
	}
	text := e.Actor
	if text == "" {
		if e.Trace == "" || e.Trace == traceUntraceable {
			return fmt.Sprintf("%s(%d)", e.PName, e.PPID)
		}
		text = unknownValue
	}
	if e.Via != "" {
		text += " via " + e.Via
	}
	if e.Context != "" {
		text += " " + e.Context
	}
	return text
}

// printAuditTable prints one row per entry. Anyone can write to the log, so no
// text in it may move the cursor or break a row.
func printAuditTable(stdout io.Writer, entries []auditEntry) error {
	w := tabwriter.NewWriter(stdout, 2, 8, 2, ' ', 0)
	fmt.Fprintln(w, "TIME\tITEM\tVAULT\tMODE\tCACHE\tPROCESS\tERROR")
	hits, misses, errCount := 0, 0, 0
	for _, e := range entries {
		cache := "-"
		switch {
		case e.Cached != nil && *e.Cached:
			cache = "hit"
			hits++
		case e.Cached != nil:
			cache = "MISS"
			misses++
		}
		if e.Error != "" {
			errCount++
		}
		item := e.Item
		if e.Mode == agentOpClear {
			item = e.Source
		}
		if e.Mode == auditModeProfileChanged {
			item = e.Change
		}
		if e.Mode == agentOpRename && e.OldName != "" {
			item = e.OldName + " → " + e.Item
		}
		mode := e.Mode
		switch {
		case e.Existing:
			mode += " (exists)"
		case e.Mode == agentOpRemove && !e.Removed && e.Error == "":
			mode += " (not there)"
		case e.Mode == agentOpRename && !e.Renamed && e.Error == "":
			mode += " (no change)"
		case e.Mode == agentOpCancel && e.Cancelled != nil && !*e.Cancelled:
			mode += " (no load)"
		}
		ts := e.Ts
		if t, err := time.Parse(time.RFC3339, e.Ts); err == nil {
			ts = t.Local().Format(time.DateTime)
		}
		cells := []string{ts, item, e.Vault, mode, cache, auditProcess(e), e.Error}
		for i := range cells {
			cells[i] = printable(cells[i])
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\n%d entries: %d cache hits, %d secrets read from 1Password, %d errors\n",
		len(entries), hits, misses, errCount)
	return nil
}

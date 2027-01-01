// initcmd.go — `opload init`: pick a vault and items (TUI or flags), inspect
// each item once to find its concealed secret field, and write explicit
// NAME=op://vault/item-id/field entries into the profile. The agent reads the
// lists and fields, so that 1Password is asked by one process only. This is the only
// place the old title/category heuristics survive — as one-time *suggestions*
// that land in an editable file, instead of silent per-run guesses.
package main

import (
	"bufio"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/mattn/go-isatty"
)

func runInit(args []string, _, stderr io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	vaultFlag := fs.String("vault", "", "vault name or ID (default: $OPLOAD_VAULT, else interactive)")
	itemsFlag := fs.String("items", "", "comma-separated 1Password item IDs (non-interactive)")
	plainFlag := fs.Bool("plain", false, "use a numbered prompt instead of the TUI (auto on non-TTY)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `opload init — add 1Password items to the profile

Picks a vault and items (interactively, or via --vault/--items), finds each
item's concealed secret field, and writes NAME=op://... entries to the
profile. An entry with the same reference is updated in place; a new item
whose name is taken gets a _N suffix; everything else in the file is left
untouched. Edit the file directly any time.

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

	// Read the existing profile before any 1Password call or picker: init
	// must not merge into a file it cannot parse (it would miss name
	// collisions and overwrite existing entries).
	path, err := profilePath()
	if err != nil {
		return err
	}
	existing, err := loadExistingProfile(path)
	if err != nil {
		return err
	}

	plain := usePlainMode(*plainFlag)
	stdin := bufio.NewReader(os.Stdin)

	vaultName := *vaultFlag
	if vaultName == "" {
		vaultName = os.Getenv("OPLOAD_VAULT")
	}
	if vaultName == "" && *itemsFlag != "" {
		return errors.New("--items requires --vault or $OPLOAD_VAULT")
	}
	vaults, err := initVaults(stdin, stderr, *itemsFlag == "")
	if err != nil {
		return err
	}
	if vaultName == "" {
		var picked string // an ID: a name can be another vault's too
		if plain {
			picked, err = pickVaultPlain(vaults, stdin)
		} else {
			picked, err = pickVaultTUI(vaults)
		}
		if err != nil {
			if errors.Is(err, huh.ErrUserAborted) {
				return silentError{exit: exitAborted}
			}
			return fmt.Errorf("vault selection failed: %w", err)
		}
		if picked == "" {
			return errors.New("no vault selected")
		}
		vaultName = picked
	}
	from, err := findVault(vaults, vaultName)
	if err != nil {
		return err
	}
	vaultName = from.Name

	items, err := agentItems(from)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return fmt.Errorf("vault %q has no items", vaultName)
	}

	var selectedIDs []string
	if *itemsFlag != "" {
		for id := range strings.SplitSeq(*itemsFlag, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			selectedIDs = append(selectedIDs, id)
		}
		if len(selectedIDs) == 0 {
			return errors.New("--items provided but no IDs parsed")
		}
	} else {
		var picked []string
		if plain {
			picked, err = pickItemsPlain(vaultName, items, stdin)
		} else {
			picked, err = pickItemsTUI(vaultName, items)
		}
		if err != nil {
			if errors.Is(err, huh.ErrUserAborted) {
				return silentError{exit: exitAborted}
			}
			return fmt.Errorf("item selection failed: %w", err)
		}
		if len(picked) == 0 {
			fmt.Fprintln(stderr, "no items selected — nothing written.")
			return silentError{exit: exitUsage}
		}
		selectedIDs = picked
	}

	entries, comments := buildProfileEntries(from, items, selectedIDs, existing, stderr)
	if len(entries) == 0 {
		return errors.New("no profile entries built")
	}

	// The names were chosen from the profile as it was before the pickers
	// opened; the writer checks them against the file as it is now.
	prevRef := make(map[string]string, len(existing))
	for _, e := range existing {
		prevRef[e.Name] = e.Ref
	}
	changes := make([]profileChange, 0, len(entries))
	added := 0
	for _, e := range entries {
		changes = append(changes, profileChange{Name: e.Name, Ref: e.Ref, PrevRef: prevRef[e.Name], Comment: comments[e.Name]})
		if prevRef[e.Name] == "" {
			added++
		}
	}
	// The agent writes them, because it asks the user before it takes in a new
	// secret: after a no, the next agent must not find the secret in the file.
	resp, err := agentCall(agentRequest{Op: agentOpInit, Entries: changes}, false)
	switch {
	case errors.Is(err, errAgentNotRunning): // it ended meanwhile
		_, _, err = mergeProfileEntries(path, func([]profileEntry) ([]profileChange, error) { return changes, nil })
		if errors.Is(err, errProfileConflict) {
			return errors.New(initConflictText(err))
		}
	case err != nil && resp == nil:
		return fmt.Errorf("the agent did not answer, so look whether the new entries are in %s: %w", path, err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "wrote %s: %d added, %d updated\n", path, added, len(changes)-added)
	fmt.Fprintf(stderr, "\nadd to your shell profile:\n  eval \"$(opload env)\"\n")
	fmt.Fprintf(stderr, "then use secrets lazily (e.g. `%s`, or $%s after first use),\n", strings.ToLower(entries[0].Name), entries[0].Name)
	fmt.Fprintln(stderr, "or run `opload-warm` once per session to export everything up front.")
	fmt.Fprintln(stderr, "Close and reopen the terminals and programs that should use a new secret. To see how a")
	fmt.Fprintln(stderr, "program gets your secrets, have it run `opload check $(opload-list)`.")
	return nil
}

func initConflictText(err error) string {
	return err.Error() + ": the entry changed while you were choosing; nothing was written; run `opload init` again"
}

// findVault returns the vault with the ID wanted, else the only one of that name.
func findVault(vaults []vault, wanted string) (vault, error) {
	var named []vault
	var ids []string
	for _, v := range vaults {
		if strings.EqualFold(v.ID, wanted) {
			return v, nil
		}
		if refPartIs(wanted, v.Name) {
			named = append(named, v)
			ids = append(ids, v.ID)
		}
	}
	switch len(named) {
	case 0:
		return vault{}, fmt.Errorf("there is no vault %q", wanted)
	case 1:
		return named[0], nil
	}
	return vault{}, fmt.Errorf("%d vaults are named %q; use the ID of one of them: %s", len(named), wanted, strings.Join(ids, ", "))
}

// initVaults lists the vaults. Without an account set it asks for one, when
// someone can answer, writes it to agent.env and starts over with a new agent:
// an agent reads its settings only when it starts.
func initVaults(stdin *bufio.Reader, stderr io.Writer, ask bool) ([]vault, error) {
	resp, err := agentCall(agentRequest{Op: agentOpVaults}, true)
	if ask && resp != nil && resp.ErrorCode == codeNoAccount {
		if err := askAccount(stdin, stderr); err != nil {
			return nil, err
		}
		resp, err = agentCall(agentRequest{Op: agentOpVaults}, true)
	}
	if err != nil {
		return nil, err
	}
	var vaults []vault
	if resp.Vaults != nil {
		for _, v := range *resp.Vaults {
			vaults = append(vaults, vault{ID: v.ID, Name: v.Name})
		}
	}
	return markShared(vaults), nil
}

// askAccount writes the account the user names into agent.env and stops the
// running agent.
func askAccount(stdin *bufio.Reader, stderr io.Writer) error {
	fmt.Fprint(stderr, "1Password account (the name at the top of 1Password's sidebar): ")
	line, err := stdin.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	account := strings.TrimSpace(line)
	if account == "" {
		return errNoAccount
	}
	if err := writeSetting(keyAccount, &account); err != nil {
		return err
	}
	if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil && !errors.Is(err, errAgentNotRunning) {
		return err
	}
	dir, err := runtimeDir()
	if err != nil {
		return err
	}
	// The stopping agent still holds its lock; the next call must not reach it.
	lock, err := lockWithin(filepath.Join(dir, agentLockName), agentLockWait)
	if err != nil {
		return fmt.Errorf("the agent has not stopped: %w", err)
	}
	return lock.Close()
}

// agentItems lists the items of v through the agent.
func agentItems(v vault) ([]itemSummary, error) {
	resp, err := agentCall(agentRequest{Op: agentOpItems, Vault: v.ID}, true)
	if err != nil {
		return nil, err
	}
	var items []itemSummary
	if resp.Items != nil {
		for _, it := range *resp.Items {
			items = append(items, itemSummary{ID: it.ID, Title: it.Title, Category: it.Category, Vault: v})
		}
	}
	return items, nil
}

// agentItem describes one item through the agent: it, with the fields as the
// reference of one needs them, and the field the agent suggests, if any.
func agentItem(v vault, summary itemSummary) (*item, *itemField, error) {
	resp, err := agentCall(agentRequest{Op: agentOpFields, Vault: v.ID, Item: summary.ID}, true)
	if err != nil {
		return nil, nil, err
	}
	it := &item{ID: summary.ID, Title: summary.Title, Category: summary.Category, Vault: v}
	suggested := -1
	if resp.Fields != nil {
		for i, f := range *resp.Fields {
			// A reference built without the section could mean another field.
			if f.Section != "" && f.SectionID == "" {
				return nil, nil, errors.New("the running agent is from another opload version; run `opload agent stop`")
			}
			field := itemField{ID: f.ID, Label: f.Label, Type: f.Type, Seed: !f.Cacheable}
			if f.SectionID != "" {
				field.Section = &itemSection{ID: f.SectionID, Label: f.Section}
			}
			if f.Suggested {
				suggested = i
			}
			it.Fields = append(it.Fields, field)
		}
	}
	if suggested < 0 {
		return it, nil, nil
	}
	return it, &it.Fields[suggested], nil
}

// loadExistingProfile returns the entries of the profile at path for init to merge
// into: none when the file is missing or has no entries yet, an error when it
// cannot be read or parsed.
func loadExistingProfile(path string) ([]profileEntry, error) {
	existing, err := loadProfileAt(path)
	if errors.Is(err, errNoProfile) || errors.Is(err, errEmptyProfile) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w\nfix or move the profile before running opload init, so existing entries are not overwritten", err)
	}
	return existing, nil
}

// buildProfileEntries asks for each selected item once and derives its profile
// entry, whose ref secretRefFor builds. The NAME is that of the first existing
// entry with the same ref, else of the first that means the same field
// (refNamesField), so the merge updates it in place; a ref already produced in
// this run is skipped; otherwise it comes from the sanitized title (prefixed OP_
// when deniedNewName refuses that name), with the first free _N suffix
// against every taken name. Items without a concealed field, or
// whose field is a one-time password, are skipped with a warning.
func buildProfileEntries(v vault, items []itemSummary, ids []string, existing []profileEntry, errOut io.Writer) (entries []profileEntry, comments map[string]string) {
	byID := make(map[string]itemSummary, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}

	seen := make(map[string]int, len(existing))
	existingName := make(map[string]string, len(existing))
	for _, e := range existing {
		seen[e.Name]++
		if _, ok := existingName[e.Ref]; !ok {
			existingName[e.Ref] = e.Name
		}
	}
	produced := make(map[string]bool, len(ids))

	comments = make(map[string]string, len(ids))
	for _, id := range ids {
		summary, ok := byID[id]
		if !ok {
			fmt.Fprintf(errOut, "warn: item id %q not in vault %q, skipping\n", id, v.Name)
			continue
		}
		it, f, err := agentItem(v, summary)
		if err != nil {
			fmt.Fprintf(errOut, "warn: inspect %q: %v, skipping\n", summary.Title, err)
			continue
		}
		if f == nil {
			skipReason(errOut, v, it)
			continue
		}
		ref, err := secretRefFor(v, it, f)
		if err != nil {
			fmt.Fprintf(errOut, "warn: %q: %v, skipping\n", it.Title, err)
			continue
		}
		if produced[ref] {
			continue
		}
		produced[ref] = true

		name, ok := existingName[ref]
		if !ok {
			// Another spelling of the same field, such as the form without a
			// section that earlier versions wrote: adopt that line's name so the
			// merge rewrites it instead of appending a duplicate.
			i := slices.IndexFunc(existing, func(e profileEntry) bool { return refNamesField(e.Ref, v, it, f) })
			if ok = i >= 0; ok {
				name = existing[i].Name
			}
		}
		if !ok {
			name = newEntryName(it.Title, seen, errOut)
		}
		entries = append(entries, profileEntry{Name: name, Ref: ref})
		comments[name] = titleComment(it.Title, summary.Category)
	}
	return entries, comments
}

// skipReason says why the agent suggested no field of it.
func skipReason(errOut io.Writer, v vault, it *item) {
	f := pickSecretField(it)
	switch {
	case f == nil:
		fmt.Fprintf(errOut, "warn: %q has no concealed field, skipping\n", it.Title)
	case !cacheableField(f):
		fmt.Fprintf(errOut, "warn: the secret field of %q is a one-time password; opload never stores one, skipping\n", it.Title)
	default:
		if _, err := secretRefFor(v, it, f); err != nil {
			fmt.Fprintf(errOut, "warn: %q: %v, skipping\n", it.Title, err)
			return
		}
		fmt.Fprintf(errOut, "warn: %q has no concealed field with a value, skipping\n", it.Title)
	}
}

// newEntryName derives the name of a new entry from an item title and adds it to
// seen, the names taken so far. A title whose name `add` would refuse as too long
// is cut. A name that freeEntryName had to replace is noted on errOut.
func newEntryName(title string, seen map[string]int, errOut io.Writer) string {
	base := sanitizeEnvName(title)
	for {
		name, replaced := freeEntryName(base, maps.Clone(seen)) // it counts each candidate as taken
		if excess := len(name) - maxEntryNameLen; excess > 0 {
			base = strings.TrimRight(base[:len(base)-excess], "_")
			continue
		}
		seen[name]++
		if replaced {
			fmt.Fprintf(errOut, "note: %q maps to a variable that opload never exports or that steers other programs; naming the entry %s\n", title, name)
		}
		return name
	}
}

// freeEntryName returns the first free name for base. One that deniedNewName
// refuses, whether base itself or its first free _N variant, is replaced by the
// OP_-prefixed base (de-duplicated in turn).
func freeEntryName(base string, seen map[string]int) (name string, replaced bool) {
	if !deniedNewName(base) {
		if name := dedupName(base, seen); !deniedNewName(name) {
			return name, false
		}
	}
	return dedupName("OP_"+base, seen), true
}

// usePlainMode reports whether to use the numbered prompts instead of the TUI:
// an explicit flag, non-TTY stdin/stderr, NO_COLOR, or a limited terminal all
// select them.
func usePlainMode(plainFlag bool) bool {
	if plainFlag {
		return true
	}
	if !isatty.IsTerminal(os.Stdin.Fd()) || !isatty.IsTerminal(os.Stderr.Fd()) {
		return true
	}
	termEnv := os.Getenv("TERM")
	return os.Getenv("NO_COLOR") != "" || termEnv == "dumb" || termEnv == "linux" || strings.HasPrefix(termEnv, "screen")
}

// fieldKeyShared reports whether any other field of the item could be meant
// by f's label-or-ID, i.e. whether a ref that names f by it can be ambiguous.
// 1Password matches ref components case-insensitively and by label or ID, so
// both are compared that way.
func fieldKeyShared(it *item, f *itemField) bool {
	key := cmp.Or(f.Label, f.ID)
	for i := range it.Fields {
		g := &it.Fields[i]
		if g != f && (strings.EqualFold(g.Label, key) || strings.EqualFold(g.ID, key)) {
			return true
		}
	}
	return false
}

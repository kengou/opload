// secretlist.go — the list of secrets the agent gives out. Before 1Password has
// approved anything, that is the profile file. From then on the agent keeps the
// list in memory until it stops, and what other programs do to the file changes
// nothing: one approval lasts for minutes, and any program of the user could
// otherwise add a reference to the file and read a secret nobody agreed to. A
// new secret gets on the list only when the user confirms it; see confirm.
//
// The agent still looks at the file, to say that it differs. The user then has it
// put back (`restore_profile`) or taken over (`use_profile`).
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"opload/touchid"
)

// secretList is a profile as it was read. It is not changed once it is made.
type secretList struct {
	path    string
	data    []byte // nil when there was no file
	entries []profileEntry
	err     error             // why there are no entries
	titles  map[string]string // sanitized once when this list becomes the agent's
}

func readSecretList(path string) *secretList {
	l := &secretList{path: filepath.Clean(path)}
	if l.data, l.err = readProfileAt(path); l.err == nil {
		l.entries, l.err = parseProfileFile(path, l.data)
	}
	return l
}

func (l *secretList) has(ref string) bool {
	return slices.ContainsFunc(l.entries, func(e profileEntry) bool { return e.Ref == ref })
}

var (
	errProfileChanged = errors.New("the profile was changed outside opload; in the Opload app, " +
		"put it back or use the changed file, or run `opload agent stop` to start over with it")
	errOtherProfile = errors.New("the running agent uses another profile; run `opload agent stop` to use this one")
	errNotListed    = errors.New("the secret is not on the agent's list any more")
	errNotConfirmed = errors.New("you did not confirm it, so nothing was changed")
)

// heldList is the list the agent keeps, nil before 1Password has approved
// anything.
func (s *agentServer) heldList() *secretList {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.list
}

func (s *agentServer) setList(l *secretList) {
	if l != nil {
		l.titles = profileTitles(string(l.data))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list == nil && l != nil && len(s.lastErrors) > 0 {
		// Before this approval, failed requests could name a different file.
		kept := make(map[string]readError)
		for _, e := range l.entries {
			if last, ok := s.lastErrors[e.Ref]; ok {
				kept[strings.Clone(e.Ref)] = last
			}
		}
		s.lastErrors = kept
	}
	s.list = l
}

// holdList makes the profile at path the agent's list, unless it has one. It is
// called as soon as 1Password has let the agent in, before anything is asked.
func (s *agentServer) holdList(path string) {
	if s.heldList() != nil {
		return
	}
	s.listMu.Lock()
	defer s.listMu.Unlock()
	if s.heldList() != nil {
		return
	}
	s.setList(readSecretList(path))
}

// listFor returns the list a request is about: the agent's, else the profile it
// names. The agent has one list, so a request that names another profile fails.
func (s *agentServer) listFor(req agentRequest) (*secretList, error) {
	path, err := requestProfilePath(req)
	if err != nil {
		return nil, err
	}
	l := s.heldList()
	if l == nil {
		l = readSecretList(path)
	} else if l.path != filepath.Clean(path) {
		return nil, errOtherProfile
	}
	return l, l.err
}

// splitListed returns which of refs may be read. It is asked right before
// 1Password is, when the agent has its list.
func (s *agentServer) splitListed(refs []string) (listed, others []string) {
	l := s.heldList()
	for _, ref := range refs {
		if l.has(ref) {
			listed = append(listed, ref)
		} else {
			others = append(others, ref)
		}
	}
	return listed, others
}

// editList changes entries of the profile a request names, and of the agent's
// list with it; decide is as for mergeProfileEntries. A file that differs from
// the list is left alone: what is in it is not for the agent to take over.
func (s *agentServer) editList(req agentRequest, decide func(current []profileEntry) ([]profileChange, error)) (added int, err error) {
	path, err := requestProfilePath(req)
	if err != nil {
		return 0, err
	}
	s.listMu.Lock()
	defer s.listMu.Unlock()
	held := s.heldList()
	if held != nil && held.path != filepath.Clean(path) {
		return 0, errOtherProfile
	}
	written, added, _, err := editProfileFile(path, func(current []profileEntry) ([]profileChange, error) {
		if held != nil && !sameEntries(current, held.entries) {
			return nil, errProfileChanged
		}
		return decide(current)
	})
	if err == nil && held != nil && written != nil {
		l := &secretList{path: held.path, data: written}
		l.entries, l.err = parseProfileFile(path, written)
		s.setList(l)
	}
	return added, err
}

// sameEntries does not look at the order, nor at the comments of the files.
func sameEntries(a, b []profileEntry) bool {
	byName := func(x, y profileEntry) int { return strings.Compare(x.Name, y.Name) }
	return slices.Equal(slices.SortedFunc(slices.Values(a), byName), slices.SortedFunc(slices.Values(b), byName))
}

// profileChanges says how the profile file differs from the agent's list, by the
// names of the entries.
type profileChanges struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Changed []string `json:"changed,omitempty"` // another secret under the same name
	// Usable says that `use_profile` can take the file over: it is there, has
	// entries and can be read.
	Usable bool `json:"usable"`
}

// changesOnDisk checks the file every time, but avoids parsing and comparing
// all its entries on every status poll when its bytes are unchanged.
func (l *secretList) changesOnDisk() *profileChanges {
	data, err := readProfileAt(l.path)
	if err == nil && bytes.Equal(data, l.data) {
		return nil
	}
	var entries []profileEntry
	if err == nil {
		entries, err = parseProfileFile(l.path, data)
	}
	c := &profileChanges{Usable: err == nil}
	before := make(map[string]string, len(l.entries))
	for _, e := range l.entries {
		before[e.Name] = e.Ref
	}
	for _, e := range entries {
		if was, ok := before[e.Name]; !ok {
			c.Added = append(c.Added, e.Name)
		} else if was != e.Ref {
			c.Changed = append(c.Changed, e.Name)
		}
		delete(before, e.Name)
	}
	if len(before) == 0 && len(c.Added) == 0 && len(c.Changed) == 0 {
		return nil // at most comments and order changed
	}
	for _, e := range l.entries {
		if _, ok := before[e.Name]; ok {
			c.Removed = append(c.Removed, e.Name)
		}
	}
	return c
}

// String is one line for the audit log and the terminal.
func (c *profileChanges) String() string {
	if c == nil {
		return ""
	}
	if !c.Usable {
		return "the file is missing, empty or not readable"
	}
	var parts []string
	for _, p := range []struct {
		verb  string
		names []string
	}{{"added", c.Added}, {"removed", c.Removed}, {"changed", c.Changed}} {
		if len(p.names) > 0 {
			parts = append(parts, p.verb+" "+someOf(p.names))
		}
	}
	return strings.Join(parts, "; ")
}

const maxNamed = 5

// someOf lists names, a long list shortened.
func someOf(names []string) string {
	if more := len(names) - maxNamed; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:maxNamed], ", "), more)
	}
	return strings.Join(names, ", ")
}

// profileChanged compares the file with the agent's list. It does not wait for an
// edit of the agent's own, while which the two differ: ok is then false.
func (s *agentServer) profileChanged() (c *profileChanges, ok bool) {
	if !s.listMu.TryLock() {
		return nil, false
	}
	defer s.listMu.Unlock()
	held := s.heldList()
	if held == nil {
		return nil, true
	}
	return held.changesOnDisk(), true
}

// auditModeProfileChanged is the audit mode of a change the agent noticed.
const auditModeProfileChanged = "profile_changed"

// noteProfileChange records a change of the file by somebody else, once. Who it
// was cannot be known. Only evictLoop calls it.
func (s *agentServer) noteProfileChange() {
	c, ok := s.profileChanged()
	if !ok || c.String() == s.noted {
		return
	}
	s.noted = c.String()
	if c != nil {
		fmt.Fprintf(s.logOut, "warn: the profile was changed outside opload and is not used: %s\n", c)
		s.writeAudit(agentRequest{}, auditEntry{Mode: auditModeProfileChanged, Change: c.String()})
	}
}

// fetchKindConfirm is what status shows while the user is asked to confirm.
const fetchKindConfirm = "confirm"

var confirmTimeout = time.Minute

// askPresence asks the person at the Mac for Touch ID or the login password.
// Tests replace it.
var askPresence = touchid.Ask

// confirm asks the user whether opload may do what reason says; macOS puts
// "opload is trying to" in front of it. It takes the turn, so that it never shows
// next to a prompt of 1Password.
func (s *agentServer) confirm(ctx context.Context, req agentRequest, reason string) error {
	done, err := s.takeTurn(ctx)
	if err == nil {
		defer done()
	}
	if withheld := s.withheld(ctx); withheld != nil {
		return withheld
	}
	if err != nil {
		return err
	}
	defer s.beginFetch(fetchKindConfirm, req.caller)()
	askCtx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	err = askPresence(askCtx, reason)
	if withheld := s.withheld(ctx); withheld != nil {
		return withheld
	}
	if err != nil {
		fmt.Fprintf(s.logOut, "warn: not confirmed: %v\n", err)
		if errors.Is(err, touchid.ErrUnavailable) {
			return fmt.Errorf("macOS cannot ask for Touch ID or your password now: %w", errNotConfirmed)
		}
		return errNotConfirmed
	}
	return nil
}

// maxAsked is how many bytes about secrets one question has. More take several
// questions: none may be left out, and long names must not push one out of sight.
// macOS cuts the text after 512 characters, of which an emoji is two (measured on
// macOS 27.3); no character has fewer bytes.
const maxAsked = 400

// confirmNew asks the user about the entries that a changed profile brings in. The
// question is all the user has to decide by, so it says for each the item, the field
// and the vault, as 1Password calls them.
func (s *agentServer) confirmNew(ctx context.Context, req agentRequest, added []profileEntry) error {
	named, err := exclusively(s, ctx, req, agentOpUseProfile, nameSecrets(added))
	if err != nil {
		return &requestError{pickerErrorCode(err), pickerErrorText(err)}
	}
	for from := 0; from < len(named); {
		part, to := named[from], from+1
		for ; to < len(named) && len(part)+len("; ")+len(named[to]) <= maxAsked; to++ {
			part += "; " + named[to]
		}
		what := "a new secret from your changed profile"
		if len(named) > 1 {
			what = fmt.Sprintf("%d new secrets from your changed profile", len(named))
		}
		if to-from < len(named) {
			what += fmt.Sprintf(", %d to %d", from+1, to)
		}
		if err := s.confirm(ctx, req, "use "+what+": "+part); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// nameSecrets says which secrets entries are for. The file cannot: it has the ID
// of an item, and the title in its comment can lie.
func nameSecrets(entries []profileEntry) func(context.Context, onePassword) ([]string, error) {
	return func(ctx context.Context, op onePassword) ([]string, error) {
		vaults, err := op.vaults(ctx)
		if err != nil {
			return nil, err
		}
		vaults = markShared(vaults)
		items := map[string][]itemSummary{} // by vault ID
		named := make([]string, 0, len(entries))
		for _, e := range entries {
			name := shortened(e.Name, 64)
			parts := strings.SplitN(strings.TrimPrefix(e.Ref, "op://"), "/", 3)
			found := fmt.Sprintf("%s (not found in 1Password: %s)", name, shortened(printable(e.Ref), 120))
			v := slices.IndexFunc(vaults, func(v vault) bool { return refPartIs(parts[0], v.refName(), v.ID) })
			if v >= 0 {
				id := vaults[v].ID
				if _, ok := items[id]; !ok {
					if ctx.Err() != nil {
						return nil, context.Cause(ctx)
					}
					if items[id], err = op.items(ctx, id); err != nil {
						return nil, err
					}
				}
				if i := slices.IndexFunc(items[id], func(it itemSummary) bool { return refNamesItem(e.Ref, vaults[v], it) }); i >= 0 {
					found = fmt.Sprintf("%s (“%s”, %s, in %s)", name, shortened(printable(shownTitle(items[id][i].Title)), maxTitleLen),
						shortened(printable(parts[2]), 64), shortened(printable(vaults[v].Name), 64))
				}
			}
			named = append(named, found)
		}
		return named, nil
	}
}

// shortened cuts text to at most limit characters.
func shortened(text string, limit int) string {
	if chars := []rune(text); len(chars) > limit {
		return string(chars[:limit-1]) + "…"
	}
	return text
}

// handleUseProfile makes the changed file the agent's list, for `init` with the
// entries of the request in it. The user confirms it when that brings in a secret;
// without one it is only names and removals.
func (s *agentServer) handleUseProfile(ctx context.Context, req agentRequest) agentResponse {
	if problem := checkNamedProfile(req); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	added, err := s.useProfile(ctx, req)
	if req.Op == agentOpInit && errors.Is(err, errProfileConflict) {
		err = &requestError{codeBadProfile, initConflictText(err)}
	}
	row := auditEntry{Mode: agentOpUseProfile}
	for _, e := range added[:max(0, len(added)-1)] {
		s.audit(req, agentOpUseProfile, e, nil, nil)
	}
	if len(added) > 0 { // the last one goes with the answer
		last := added[len(added)-1]
		row.Item, row.Vault = last.Name, refVault(last.Ref)
	}
	return s.answerEdit(req, row, agentResponse{OK: true}, err)
}

// useProfile returns the entries that brought in a secret.
func (s *agentServer) useProfile(ctx context.Context, req agentRequest) (added []profileEntry, err error) {
	held, err := s.listFor(req)
	if errors.Is(err, errOtherProfile) || held == nil {
		return nil, err
	}
	adds := req.Op == agentOpInit
	if s.heldList() == nil {
		if adds { // another agent than the one that listed the items
			return nil, errProfileConflict
		}
		return nil, nil // the file is the list
	}
	file := readSecretList(req.Profile)
	before := file.entries
	if adds {
		if err := file.add(req.Entries); err != nil {
			return nil, err
		}
	}
	if file.err != nil {
		return nil, file.err
	}
	for _, e := range file.entries {
		if !held.has(e.Ref) {
			added = append(added, e)
		}
	}
	if len(added) > 0 {
		if err := s.confirmNew(ctx, req, added); err != nil {
			return nil, err
		}
	}
	// What was read before the user was asked, not what the file is by now.
	s.listMu.Lock()
	defer s.listMu.Unlock()
	if s.heldList() != held {
		return nil, errProfileConflict
	}
	if adds {
		file.data, _, _, err = editProfileFile(file.path, func(current []profileEntry) ([]profileChange, error) {
			if !sameEntries(current, before) {
				return nil, errProfileConflict
			}
			// The wait for the file can have been long.
			return req.Entries, s.withheld(ctx)
		})
		if err != nil {
			return nil, err
		}
	}
	s.setList(file)
	s.forgetUnlisted(held, file)
	return added, nil
}

// add puts changes into l as editProfileFile will write them, so that the user is
// asked about exactly what the file will say.
func (l *secretList) add(changes []profileChange) error {
	if l.err != nil && !errors.Is(l.err, errNoProfile) && !errors.Is(l.err, errEmptyProfile) {
		return l.err
	}
	if len(changes) == 0 {
		return &requestError{codeBadRequest, "entries must have at least one entry"}
	}
	if err := checkProfileChanges(l.entries, changes); err != nil {
		return err
	}
	content, _, _ := editProfile(string(l.data), changes)
	l.entries, l.err = parseProfileFile(l.path, []byte(content))
	return nil
}

// forgetUnlisted drops what the agent knows of the secrets of old that are not on
// l. It then ends the running batch, which could store one of them again.
func (s *agentServer) forgetUnlisted(old, l *secretList) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := false
	for _, e := range old.entries {
		if !l.has(e.Ref) {
			delete(s.values, e.Ref)
			delete(s.lastErrors, e.Ref)
			dropped = true
		}
	}
	if dropped {
		s.endBatch(errCleared)
	}
}

// handleRestoreProfile writes the file as it was when the agent last read or
// wrote it. It gives out nothing and asks nobody, as a removal.
func (s *agentServer) handleRestoreProfile(req agentRequest) agentResponse {
	if problem := checkNamedProfile(req); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	return s.answerEdit(req, auditEntry{Mode: agentOpRestoreProfile}, agentResponse{OK: true}, s.restoreProfile(req))
}

func (s *agentServer) restoreProfile(req agentRequest) error {
	s.listMu.Lock()
	defer s.listMu.Unlock()
	held := s.heldList()
	if held == nil {
		return nil // the file is the list
	}
	if held.path != filepath.Clean(req.Profile) {
		return errOtherProfile
	}
	if held.changesOnDisk() == nil {
		return nil
	}
	data := held.data
	if data == nil {
		data = []byte(profileHeader)
	}
	return replaceProfileFile(held.path, data)
}

// replaceProfileFile writes data as mergeProfileEntries does, whatever the file
// holds now.
func replaceProfileFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create profile dir: %w", err)
	}
	target, _, err := profileWriteTarget(path)
	if err != nil {
		return err
	}
	return withFileLock(target, func() error {
		mode, err := writableFileMode(target)
		if errors.Is(err, os.ErrNotExist) {
			mode, err = 0600, nil
		}
		if err == nil {
			err = writeFileAtomic(target, data, mode)
		}
		if err != nil {
			return fmt.Errorf("write profile: %w", err)
		}
		return nil
	})
}

// addsecret.go — the `add` request: one new profile entry, for a field the
// client chose in the picker. The client names the field by IDs only. The
// reference and the comment are built from what 1Password returns for them, and a
// one-time password is refused: reading such a field can return the seed of all
// its codes, which the agent must never keep.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Limits in bytes; a name that passes envNameRe is ASCII.
const (
	maxFieldIDLen   = 128
	maxEntryNameLen = 128
)

// checkFieldID and checkEntryName are like checkVaultID. A field ID is only ever
// compared with those of the fetched item; it reaches neither 1Password nor the
// profile nor a log.
func checkFieldID(req agentRequest) string {
	if req.Field == "" || len(req.Field) > maxFieldIDLen || strings.ContainsFunc(dropInvisible(req.Field), unprintable) {
		return fmt.Sprintf("field must be a field ID: 1 to %d bytes without control characters", maxFieldIDLen)
	}
	return ""
}

func checkEntryName(req agentRequest) string {
	switch {
	case len(req.Name) > maxEntryNameLen || !envNameRe.MatchString(req.Name):
		return fmt.Sprintf("name must be a variable name: 1 to %d ASCII letters, digits and _, not starting with a digit", maxEntryNameLen)
	case deniedNewName(req.Name):
		return "name is a variable that opload never exports, such as PATH, or that steers other programs, such as EDITOR; choose another one"
	default:
		return ""
	}
}

// checkProfileDir refuses a profile in a directory that does not exist, except
// the agent's own profile: only that one's directory is created.
func checkProfileDir(req agentRequest) string {
	if req.Profile == "" {
		return ""
	}
	if own, err := profilePath(); err == nil && filepath.Clean(own) == filepath.Clean(req.Profile) {
		return ""
	}
	if _, err := os.Stat(filepath.Dir(req.Profile)); errors.Is(err, os.ErrNotExist) {
		return "the directory of the profile does not exist"
	}
	return ""
}

func (s *agentServer) handleAdd(ctx context.Context, req agentRequest) agentResponse {
	if problem := cmp.Or(checkVaultID(req), checkItemID(req), checkFieldID(req), checkEntryName(req), checkRequestProfile(req), checkProfileDir(req)); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	// Before 1Password can ask for an approval that would be in vain.
	if _, err := s.pickerProfile(req); err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	it, err := exclusively(s, ctx, req, agentOpAdd, itemWithVault(req))
	if err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	f, ref, err := addableField(req, it)
	if err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	name, added, err := s.addEntry(ctx, req, it, f, ref)
	if err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	// Not finishPicker: the reply holds no secret, and what was decided under the
	// profile's lock stays true after a clear or behind a locked screen.
	return s.answerPicker(req, agentResponse{OK: true, Name: name, Added: &added}, nil)
}

// addableField returns the field of it that req names and its reference. Every
// error is a refusal of the request.
func addableField(req agentRequest, it *item) (*itemField, string, error) {
	refuse := func(msg string) (*itemField, string, error) {
		return nil, "", &requestError{codeBadRequest, msg}
	}
	// Nothing but what was asked for may be written.
	if it.ID != req.Item || it.Vault.ID != req.Vault {
		return refuse("1Password returned another item than the one with this ID in this vault")
	}
	named := func(f itemField) bool { return f.ID == req.Field }
	i := slices.IndexFunc(it.Fields, named)
	if i < 0 {
		return refuse("the item has no field with this ID")
	}
	f := &it.Fields[i]
	if !cacheableField(f) {
		return refuse("the field is a one-time password; opload never stores one")
	}
	ref, err := secretRefFor(it.Vault, it, f)
	if err != nil {
		return refuse("the field cannot be added: " + err.Error())
	}
	if slices.ContainsFunc(it.Fields[i+1:], named) || !refNamesField(ref, it.Vault, it, f) {
		return refuse("the field cannot be named unambiguously: its reference could mean another field of the item too")
	}
	return f, ref, nil
}

// addEntry writes the entry req.Name for ref, which means field f of it, unless
// the profile has one for that field; name is that of the entry there is now. The
// user confirms a new entry first.
func (s *agentServer) addEntry(ctx context.Context, req agentRequest, it *item, f *itemField, ref string) (name string, added bool, err error) {
	name = req.Name
	decide := func(current []profileEntry) ([]profileChange, error) {
		if have, ok := entryFor(current, req.Name, ref, it, f); ok {
			name = have
			return nil, nil
		}
		if slices.ContainsFunc(current, func(e profileEntry) bool { return e.Name == req.Name }) {
			return nil, &requestError{codeNameTaken, "the profile has an entry with this name for another secret; choose another name"}
		}
		// The wait for the file can have been long.
		if err := s.withheld(ctx); err != nil {
			return nil, err
		}
		return []profileChange{{Name: req.Name, Ref: ref, Comment: titleComment(it.Title, it.Category)}}, nil
	}
	list, err := s.pickerProfile(req)
	if err != nil {
		return "", false, err
	}
	// Nobody is asked to confirm what changes nothing or cannot be done.
	if changes, err := decide(list); err != nil || len(changes) == 0 {
		return name, false, err
	}
	if c, _ := s.profileChanged(); c != nil {
		return "", false, errProfileChanged
	}
	if err := s.confirm(ctx, req, addReason(it, req.Name)); err != nil {
		return "", false, err
	}
	n, err := s.editList(req, decide)
	// errProfileConflict cannot occur: the writer checks the change against the
	// same entries as the function above, under one lock.
	if err != nil && pickerErrorCode(err) == codeOpFailed { // 1Password has no part in it
		err = &requestError{codeInternal, err.Error()}
	}
	return name, n > 0, err
}

// addReason is the reason to confirm a new entry: the title is what 1Password
// says, so the user sees which item it really is.
func addReason(it *item, name string) string {
	return fmt.Sprintf("add “%s” from 1Password as %s", shortened(printable(shownTitle(it.Title)), maxTitleLen), name)
}

// entryFor returns the name of the entry for field f of it, however its
// reference is written: the one called wanted if there are several, else the
// first with exactly ref, else the first.
func entryFor(entries []profileEntry, wanted, ref string, it *item, f *itemField) (name string, ok bool) {
	means := func(e profileEntry) bool { return e.Ref == ref || refNamesField(e.Ref, it.Vault, it, f) }
	for _, match := range []func(profileEntry) bool{
		func(e profileEntry) bool { return e.Name == wanted && means(e) },
		func(e profileEntry) bool { return e.Ref == ref },
		means,
	} {
		if i := slices.IndexFunc(entries, match); i >= 0 {
			return entries[i].Name, true
		}
	}
	return "", false
}

// titleComment is the comment line above the entry of an item, without the "# ".
// It holds the title as shownTitle has it, which is what status shows, cut to
// maxTitleLen. It is empty when profileTitles would not read that back, so that
// no title can add a line to the profile, show as another one or make the file
// too large.
func titleComment(title, category string) string {
	if len(title) > maxRawTitleLen {
		return ""
	}
	shown := shownTitle(title)
	if chars := []rune(shown); len(chars) > maxTitleLen {
		shown = strings.TrimRight(string(chars[:maxTitleLen-1]), " ") + "…"
	}
	comment := fmt.Sprintf("%s  [%s]", shown, strings.ToLower(category))
	if shown == "" || profileTitles("# " + comment + "\nX=")["X"] != shown {
		return ""
	}
	return comment
}

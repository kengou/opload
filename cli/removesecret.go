// removesecret.go — the `remove` request: one entry leaves the profile, and its
// value the agent's memory. It does not ask 1Password and returns no value, so it is
// answered behind a locked screen too. What it shares with `rename`, the other
// request that edits an entry, is here as well.
package main

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
)

// maxOldNameLen is above what `add` takes: a profile written by hand, or by an
// earlier `init`, can hold longer names.
const maxOldNameLen = 4096

// checkExistingName and checkNamedProfile are like checkVaultID. A name that
// `add` refuses as reserved is fine: a profile written by hand can hold it.
func checkExistingName(req agentRequest) string {
	if len(req.Name) > maxOldNameLen || !envNameRe.MatchString(req.Name) {
		return fmt.Sprintf("name must be the name of an entry: 1 to %d ASCII letters, digits and _, not starting with a digit", maxOldNameLen)
	}
	return ""
}

// Unlike checkRequestProfile it wants a path: an edit must not fall back to the
// agent's own profile.
func checkNamedProfile(req agentRequest) string {
	if !filepath.IsAbs(req.Profile) {
		return "profile must be given as an absolute path"
	}
	return ""
}

func (s *agentServer) handleRemove(req agentRequest) agentResponse {
	if problem := cmp.Or(checkExistingName(req), checkNamedProfile(req)); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	row := auditEntry{Mode: agentOpRemove, Item: req.Name}
	ref, shared, removed, err := s.removeEntry(req)
	if err != nil {
		return s.answerEdit(req, row, agentResponse{}, err)
	}
	if removed {
		s.forgetRemoved(ref, shared)
		row.Removed, row.Vault = true, refVault(ref)
	}
	return s.answerEdit(req, row, agentResponse{OK: true, Name: req.Name, Removed: &removed}, nil)
}

// removeEntry removes the entry req.Name from the profile. ref is the reference
// it had, and shared says that another entry of the profile has it too. Without
// such an entry nothing is written or created.
func (s *agentServer) removeEntry(req agentRequest) (ref string, shared, removed bool, err error) {
	entries, err := s.pickerProfile(req)
	if err != nil {
		return "", false, false, err
	}
	seen, ok := entryNamed(entries, req.Name)
	if !ok {
		return "", false, false, nil
	}
	_, err = s.editList(req, func(current []profileEntry) ([]profileChange, error) {
		if _, ok := entryNamed(current, req.Name); !ok {
			return nil, nil
		}
		removed = true
		shared = slices.ContainsFunc(current, func(e profileEntry) bool { return e.Name != req.Name && e.Ref == seen.Ref })
		return []profileChange{{Name: req.Name, PrevRef: seen.Ref, Remove: true}}, nil
	})
	return seen.Ref, shared, removed, err
}

// forgetRemoved forgets what the agent knows of ref, the reference of a removed
// entry, unless it is shared with an entry that remains. It ends the running
// batch, which could store the value again; the other values stay. Like clearAll
// it takes only s.mu.
func (s *agentServer) forgetRemoved(ref string, shared bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !shared {
		delete(s.values, ref)
		delete(s.lastErrors, ref)
	}
	s.endBatch(errCleared)
}

func entryNamed(entries []profileEntry, name string) (e profileEntry, ok bool) {
	i := slices.IndexFunc(entries, func(e profileEntry) bool { return e.Name == name })
	if i < 0 {
		return profileEntry{}, false
	}
	return entries[i], true
}

// answerEdit writes row, the audit entry of a request to edit an entry that
// passed its checks, and returns the answer: resp, or the failure err. The row
// gets only the code of a failure, because the text can hold a path.
func (s *agentServer) answerEdit(req agentRequest, row auditEntry, resp agentResponse, err error) agentResponse {
	if err != nil {
		code, text := pickerErrorCode(err), err.Error()
		_, refused := errors.AsType[*requestError](err)
		switch {
		case errors.Is(err, errProfileConflict):
			code, text = codeBadProfile, "the profile changed while the request waited for it, so nothing was written; try again"
		case code == codeOpFailed && !refused: // 1Password has no part in it
			code = codeInternal
		}
		resp = failureCode(code, lastErrorText(text))
		row.Error = code
	}
	s.writeAudit(req, row)
	return resp
}

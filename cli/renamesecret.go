// renamesecret.go — the `rename` request: one entry of the profile gets another
// name. The agent keeps values by reference, so the value and the last error of
// the entry stay, and a running batch goes on. It does not ask 1Password and returns no
// value.
package main

import "cmp"

// checkNewName holds the new name to the rules `add` has for a name.
func checkNewName(req agentRequest) string {
	problem := checkEntryName(agentRequest{Name: req.NewName})
	if problem == "" {
		return ""
	}
	return "new_" + problem // it begins with the field's name
}

func (s *agentServer) handleRename(req agentRequest) agentResponse {
	if problem := cmp.Or(checkExistingName(req), checkNewName(req), checkNamedProfile(req)); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	row := auditEntry{Mode: agentOpRename, Item: req.NewName, OldName: req.Name}
	ref, renamed, err := s.renameInProfile(req)
	if err != nil {
		return s.answerEdit(req, row, agentResponse{}, err)
	}
	if renamed {
		row.Renamed, row.Vault = true, refVault(ref)
	}
	return s.answerEdit(req, row, agentResponse{OK: true, Name: req.NewName, Renamed: &renamed}, nil)
}

// renameInProfile renames the entry req.Name to req.NewName; ref is its
// reference. decideRename answers for the entries there are now and, when these
// call for a rename, once more for those there are when the file is locked. Only
// the latter are written to. Without a rename nothing is written or created.
func (s *agentServer) renameInProfile(req agentRequest) (ref string, renamed bool, err error) {
	entries, err := s.pickerProfile(req)
	if err != nil {
		return "", false, err
	}
	seen, rename, err := decideRename(entries, req.Name, req.NewName)
	if err != nil || !rename {
		return "", false, err
	}
	_, err = s.editList(req, func(current []profileEntry) ([]profileChange, error) {
		_, still, err := decideRename(current, req.Name, req.NewName)
		if err != nil || !still {
			return nil, err
		}
		renamed = true
		return []profileChange{{Name: req.Name, PrevRef: seen.Ref, Rename: true, NewName: req.NewName}}, nil
	})
	return seen.Ref, renamed, err
}

// decideRename returns the entry to rename, or why there is none. Neither rename
// nor an error means that there is nothing to do: an entry called newName exists,
// as after a request that is repeated because its answer was lost.
func decideRename(entries []profileEntry, name, newName string) (e profileEntry, rename bool, err error) {
	e, found := entryNamed(entries, name)
	_, taken := entryNamed(entries, newName)
	switch {
	case !found && !taken:
		return profileEntry{}, false, &requestError{codeUnknownName, "the profile has no entry with this name"}
	case !found || name == newName:
		return profileEntry{}, false, nil
	case taken:
		return profileEntry{}, false, &requestError{codeNameTaken, "the profile has another entry with the new name; choose another name"}
	default:
		return e, true, nil
	}
}

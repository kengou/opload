// picker.go — the `vaults`, `items` and `fields` requests: what the menu bar app
// offers for a new profile entry. The agent asks 1Password for them. The replies
// hold names, labels, types and ids and have no place for a value, although the
// item `fields` reads contains all of them.
package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type vaultInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type itemInfo struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Category  string `json:"category"`
	InProfile bool   `json:"in_profile"`
}

type fieldInfo struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Section   string `json:"section"`              // empty without one
	SectionID string `json:"section_id,omitempty"` // for the reference `init` builds
	Type      string `json:"type"`
	Suggested bool   `json:"suggested"`
	Cacheable bool   `json:"cacheable"` // see cacheableField
}

// pickerIDRe is the shape of a 1Password ID. Only what matches is sent on.
var pickerIDRe = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// checkVaultID, checkItemID and checkRequestProfile say what is wrong with a
// field of a request, or nothing. The texts do not repeat what was sent.
func checkVaultID(req agentRequest) string {
	if !pickerIDRe.MatchString(req.Vault) {
		return "vault must be a vault ID: 1 to 64 ASCII letters and digits"
	}
	return ""
}

func checkItemID(req agentRequest) string {
	if !pickerIDRe.MatchString(req.Item) {
		return "item must be an item ID: 1 to 64 ASCII letters and digits"
	}
	return ""
}

func checkRequestProfile(req agentRequest) string {
	if req.Profile != "" && !filepath.IsAbs(req.Profile) {
		return "profile must be an absolute path"
	}
	return ""
}

// refuseBadRequest answers a request with a field that failed its check. Nothing
// of the request is logged but its name and the caller.
func (s *agentServer) refuseBadRequest(req agentRequest, problem string) agentResponse {
	s.writeAudit(req, auditEntry{Mode: req.Op, Error: codeBadRequest})
	return failureCode(codeBadRequest, problem)
}

// requestError refuses a request for a reason with a code of its own.
type requestError struct{ code, msg string }

func (e *requestError) Error() string { return e.msg }

// pickerErrorCode is errorCodeOf that knows requestError.
func pickerErrorCode(err error) string {
	if refused, ok := errors.AsType[*requestError](err); ok {
		return refused.code
	}
	return errorCodeOf(err)
}

// pickerProfile returns the entries of the list the request is about, none when
// the profile is missing or empty.
func (s *agentServer) pickerProfile(req agentRequest) ([]profileEntry, error) {
	list, err := s.listFor(req)
	if errors.Is(err, errNoProfile) || errors.Is(err, errEmptyProfile) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return list.entries, nil
}

// exclusively asks 1Password through fn while no other request does, and shows
// kind as the running fetch. ctx is the request's batchContext. fn does not run
// once ctx has ended, the screen is locked or an abandoned call is out; when the
// first two happen meanwhile, that is the error, whatever fn returned.
func exclusively[T any](s *agentServer, ctx context.Context, req agentRequest, kind string,
	fn func(context.Context, onePassword) (T, error),
) (T, error) {

	var none T
	done, err := s.takeTurn(ctx)
	if err == nil {
		defer done()
	}
	if withheld := s.withheld(ctx); withheld != nil {
		return none, withheld
	}
	if err != nil {
		return none, err
	}
	path, err := requestProfilePath(req)
	if err != nil {
		return none, err
	}
	defer s.beginFetch(kind, req.caller)()
	res, _, err := askOnePassword(s, ctx, path, fn)
	if withheld := s.withheld(ctx); withheld != nil {
		return none, withheld
	}
	return res, err
}

// finishPicker is answerPicker for an answer that must not leave the agent after
// a clear or a cancel or behind a locked screen: it asks for these once more.
func (s *agentServer) finishPicker(ctx context.Context, req agentRequest, resp agentResponse, err error) agentResponse {
	if err == nil {
		err = s.withheld(ctx)
	}
	return s.answerPicker(req, resp, err)
}

// answerPicker audits a request that passed its checks and returns its answer:
// resp, or the failure err.
func (s *agentServer) answerPicker(req agentRequest, resp agentResponse, err error) agentResponse {
	entry := auditEntry{Mode: req.Op}
	if req.Op != agentOpVaults {
		entry.Vault = req.Vault
	}
	if req.Op == agentOpFields || req.Op == agentOpAdd {
		entry.ItemID = req.Item
	}
	if req.Op == agentOpAdd {
		entry.Item = cmp.Or(resp.Name, req.Name) // the entry there is, else the one asked for
		entry.Existing = resp.Added != nil && !*resp.Added
	}
	if err != nil {
		resp = failureCode(pickerErrorCode(err), pickerErrorText(err))
		switch resp.ErrorCode {
		case codeLocked, codeCleared, codeCancelled, codeBadRequest, codeNameTaken,
			codeProfileChanged, codeOtherProfile, codeNotConfirmed,
			codeBadProfile, codeInternal: // the texts of these two can hold a path
			entry.Error = resp.ErrorCode
		default:
			entry.Error = resp.Error
		}
	}
	s.writeAudit(req, entry)
	return resp
}

// pickerErrorText is the text of err for the reply and the log. It can quote
// what 1Password said: lastErrorText leaves only its first line, and what follows
// a brace is dropped, because it may be an item with its values.
func pickerErrorText(err error) string {
	text, _, _ := strings.Cut(err.Error(), "{")
	return lastErrorText(text)
}

func (s *agentServer) handleVaults(ctx context.Context, req agentRequest) agentResponse {
	if problem := checkRequestProfile(req); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	vaults, err := exclusively(s, ctx, req, agentOpVaults, func(ctx context.Context, op onePassword) ([]vault, error) {
		return op.vaults(ctx)
	})
	infos := make([]vaultInfo, 0, len(vaults))
	for _, v := range vaults {
		infos = append(infos, vaultInfo{ID: v.ID, Name: v.Name})
	}
	return s.finishPicker(ctx, req, agentResponse{OK: true, Vaults: &infos}, err)
}

// vaultOf returns the vault with id, which a reference may name. One that the
// list does not have keeps its ID only.
func vaultOf(ctx context.Context, op onePassword, id string) (vault, error) {
	vaults, err := op.vaults(ctx)
	if err != nil {
		return vault{}, err
	}
	if i := slices.IndexFunc(vaults, func(v vault) bool { return v.ID == id }); i >= 0 {
		return markShared(vaults)[i], nil
	}
	return vault{ID: id}, nil
}

// itemWithVault is the fields of one item, with the name of its vault.
func itemWithVault(req agentRequest) func(context.Context, onePassword) (*item, error) {
	return func(ctx context.Context, op onePassword) (*item, error) {
		v, err := vaultOf(ctx, op, req.Vault)
		if err != nil || ctx.Err() != nil {
			return nil, err // a late answer goes nowhere
		}
		it, err := op.fields(ctx, req.Vault, req.Item)
		if err == nil && it.Vault.ID == v.ID {
			it.Vault = v
		}
		return it, err
	}
}

func (s *agentServer) handleItems(ctx context.Context, req agentRequest) agentResponse {
	if problem := cmp.Or(checkVaultID(req), checkRequestProfile(req)); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	entries, err := s.pickerProfile(req)
	if err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	type listed struct {
		vault vault
		items []itemSummary
	}
	got, err := exclusively(s, ctx, req, agentOpItems, func(ctx context.Context, op onePassword) (listed, error) {
		l := listed{vault: vault{ID: req.Vault}}
		var err error
		if len(entries) > 0 { // the name is only for matching the profile
			if l.vault, err = vaultOf(ctx, op, req.Vault); err != nil || ctx.Err() != nil {
				return l, err
			}
		}
		l.items, err = op.items(ctx, req.Vault)
		return l, err
	})
	infos := make([]itemInfo, 0, len(got.items))
	for _, it := range got.items {
		info := itemInfo{ID: it.ID, Title: it.Title, Category: it.Category}
		for _, e := range entries {
			if refNamesItem(e.Ref, got.vault, it) {
				info.InProfile = true
				break
			}
		}
		infos = append(infos, info)
	}
	return s.finishPicker(ctx, req, agentResponse{OK: true, Items: &infos}, err)
}

// refNamesItem reports whether ref means a field of it in vault v. A line written
// by hand may name the item by its title.
func refNamesItem(ref string, v vault, it itemSummary) bool {
	parts := strings.SplitN(strings.TrimPrefix(ref, "op://"), "/", 3)
	return len(parts) == 3 && refPartIs(parts[0], v.refName(), v.ID) && refPartIs(parts[1], it.ID, it.Title)
}

func (s *agentServer) handleFields(ctx context.Context, req agentRequest) agentResponse {
	if problem := cmp.Or(checkVaultID(req), checkItemID(req), checkRequestProfile(req)); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	entries, err := s.pickerProfile(req)
	if err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	it, err := exclusively(s, ctx, req, agentOpFields, itemWithVault(req))
	if err != nil {
		return s.finishPicker(ctx, req, agentResponse{}, err)
	}
	taken := make(map[string]int, len(entries))
	for _, e := range entries {
		taken[e.Name]++
	}
	infos := fieldInfos(it.Vault, it)
	return s.finishPicker(ctx, req, agentResponse{
		OK: true, Fields: &infos, SuggestedName: newEntryName(it.Title, taken, io.Discard),
	}, nil)
}

// fieldInfos describes the fields of it. It suggests what pickSecretField picks,
// unless no entry could be written for that field: it is not cacheable, or its
// reference has no usable form or could mean another field too.
func fieldInfos(v vault, it *item) []fieldInfo {
	picked := pickSecretField(it)
	infos := make([]fieldInfo, 0, len(it.Fields))
	for i := range it.Fields {
		f := &it.Fields[i]
		info := fieldInfo{ID: f.ID, Label: f.Label, Type: f.Type, Cacheable: cacheableField(f)}
		if f.Section != nil {
			info.Section, info.SectionID = f.Section.Label, f.Section.ID
		}
		if f == picked && info.Cacheable {
			ref, err := secretRefFor(v, it, f)
			info.Suggested = err == nil && refNamesField(ref, v, it, f)
		}
		infos = append(infos, info)
	}
	return infos
}

// cacheableField reports whether the agent may keep the value of f. It must not
// for a one-time password: the code changes every 30 seconds, and reading the
// field can return the seed of all codes.
func cacheableField(f *itemField) bool { return f.Type != fieldTypeOTP && !f.Seed }

// wire.go — what version 2 of the agent protocol adds to every reply: the
// protocol version and a code for each failure. Clients branch on the code
// only; the texts are for people.
package main

import (
	"context"
	"errors"
	"fmt"
)

// protoVersion is the `proto` of every reply. Version 1 sent none.
const protoVersion = 2

// The values of `error_code`, `error_codes` and the code of a startError.
const (
	codeNotSignedIn    = "not_signed_in"
	codeTimeout        = "timeout" // 1Password did not answer in time
	codeNoProfile      = "no_profile"
	codeBadProfile     = "bad_profile"
	codeEmptyProfile   = "empty_profile"
	codeUnknownOp      = "unknown_op"
	codeUnknownName    = "unknown_name"
	codeOpFailed       = "op_failed"          // every cause without a code of its own
	codeBadSettings    = startCodeBadSettings // "bad_settings"
	codeCleared        = "cleared"
	codeCancelled      = "cancelled"
	codeBadRequest     = "bad_request"
	codeNameTaken      = "name_taken"
	codeInternal       = "internal"
	codeLocked         = "locked"
	codeLockWatch      = startCodeLockWatch // "lock_watch_unavailable"
	codeAppMissing     = "app_missing"
	codeUnreachable    = "app_unreachable"
	codeNoAccount      = "no_account"
	codePromptOpen     = "prompt_open"
	codeProfileChanged = "profile_changed" // the file differs from the agent's list
	codeOtherProfile   = "other_profile"   // the agent's list is from another file
	codeNotConfirmed   = "not_confirmed"   // the user was asked and did not agree
)

// marshalFailureReply is sent when a reply cannot be encoded.
var marshalFailureReply = fmt.Sprintf(
	`{"ok":false,"proto":%d,"error":"marshal response failed","error_code":%q,"warmed":0,"failed":0}`,
	protoVersion, codeInternal)

// errorCodeOf returns the code for err.
func errorCodeOf(err error) string {
	if start, ok := errors.AsType[*startError](err); ok {
		return start.code
	}
	switch {
	case errors.Is(err, errLocked):
		return codeLocked
	case errors.Is(err, errCleared):
		return codeCleared
	case errors.Is(err, errCancelled):
		return codeCancelled
	case errors.Is(err, errNotSignedIn):
		return codeNotSignedIn
	case errors.Is(err, context.DeadlineExceeded):
		return codeTimeout
	case errors.Is(err, errNoProfile):
		return codeNoProfile
	case errors.Is(err, errBadProfile):
		return codeBadProfile
	case errors.Is(err, errEmptyProfile):
		return codeEmptyProfile
	case errors.Is(err, errBadSettings):
		return codeBadSettings
	case errors.Is(err, errAppMissing):
		return codeAppMissing
	case errors.Is(err, errAppUnreachable):
		return codeUnreachable
	case errors.Is(err, errNoAccount):
		return codeNoAccount
	case errors.Is(err, errPromptOpen):
		return codePromptOpen
	case errors.Is(err, errProfileChanged):
		return codeProfileChanged
	case errors.Is(err, errOtherProfile):
		return codeOtherProfile
	case errors.Is(err, errNotConfirmed):
		return codeNotConfirmed
	default:
		return codeOpFailed
	}
}

// failure is the reply for err.
func failure(err error) agentResponse {
	return failureCode(errorCodeOf(err), err.Error())
}

// failureCode is the reply for a failure that is not an error value.
func failureCode(code, msg string) agentResponse {
	return agentResponse{Error: msg, ErrorCode: code}
}

// entryFailures collects the profile entries a request could not resolve.
type entryFailures struct {
	texts, codes map[string]string // by entry name, nil while there is none
}

func (f *entryFailures) add(name string, err error) {
	if f.texts == nil {
		f.texts, f.codes = make(map[string]string), make(map[string]string)
	}
	f.texts[name] = err.Error()
	f.codes[name] = errorCodeOf(err)
}

func (f *entryFailures) count() int { return len(f.texts) }

// in returns resp with the failures filled in.
func (f *entryFailures) in(resp agentResponse) agentResponse {
	resp.Failed, resp.Errors, resp.ErrorCodes = f.count(), f.texts, f.codes
	return resp
}

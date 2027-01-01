// doctor_agent.go — the `doctor` request: the checks of `opload doctor` that make
// sense inside the agent, plus its lock watch and its audit writes. The menu bar
// app shows the details, so they hold no setting's value but paths, and nothing
// that 1Password said.
package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// doctorCheck is the result of one check. Its fields are always present.
type doctorCheck struct {
	ID     string `json:"id"`
	Status string `json:"status"` // ok, warn or fail
	Detail string `json:"detail"`
}

// handleDoctor answers with every check or, when a lock or a clear came between,
// with none. A failed check is no failure of the request.
func (s *agentServer) handleDoctor(ctx context.Context, req agentRequest) agentResponse {
	if problem := checkRequestProfile(req); problem != "" {
		return s.refuseBadRequest(req, problem)
	}
	checks, err := s.runDoctorChecks(ctx, req)
	req.Vault = "" // not checked, and finishPicker logs it
	return s.finishPicker(ctx, req, agentResponse{OK: true, Checks: &checks}, err)
}

// runDoctorChecks has the turn only while it asks 1Password: the profile path
// comes from the client, and a file that blocks must not stop other requests.
func (s *agentServer) runDoctorChecks(ctx context.Context, req agentRequest) ([]doctorCheck, error) {
	var checks []doctorCheck
	for _, p := range doctorProbes(func() (string, error) { return requestProfilePath(req) }, s) {
		if p.id == "" {
			continue
		}
		var status, detail string
		if p.asks {
			_, err := exclusively(s, ctx, req, agentOpDoctor, func(ctx context.Context, op onePassword) (struct{}, error) {
				// A client that is there says nothing about the approval: a list does.
				_, err := op.vaults(ctx)
				return struct{}{}, err
			})
			if errors.Is(err, context.Canceled) || errors.Is(err, errLocked) || errors.Is(err, errPromptOpen) {
				return nil, err
			}
			status, detail = s.sessionStatus(err)
		} else {
			status, detail = p.fn(ctx)
		}
		detail, _, _ = strings.Cut(detail, "\n") // codesign can print several lines
		checks = append(checks, doctorCheck{ID: p.id, Status: strings.ToLower(status), Detail: printable(detail)})
	}
	return checks, nil
}

// sessionStatus is the sign-in check, which must not name an account or a vault:
// only the agent's own sentences go into the detail. The agent log gets the text
// of the error.
func (s *agentServer) sessionStatus(err error) (status, detail string) {
	if err == nil {
		return statusOK, signedInText
	}
	fmt.Fprintf(s.logOut, "warn: doctor: %s\n", pickerErrorText(err))
	if errorCodeOf(err) == codeOpFailed && !errors.Is(err, errRateLimited) {
		return statusFail, "1Password failed (see the agent log)"
	}
	return statusFail, err.Error()
}

// quotedRefRe matches the reference in an error of validateSecretRef.
var quotedRefRe = regexp.MustCompile(`secret ref "(?:[^"\\]|\\.)*"`)

// profileParseText is the text of an error of parseProfile without the reference
// it may quote: that can be a value that was pasted into the profile.
func profileParseText(err error) string {
	return quotedRefRe.ReplaceAllString(err.Error(), "secret ref")
}

func checkAuditWrite() (status, detail string) {
	if n := auditWriteFailures.Load(); n > 0 {
		return statusFail, fmt.Sprintf("%d audit entries could not be written since the agent started; its log says why", n)
	}
	return statusOK, "every audit entry since the agent started was written"
}

// checkLockWatch has no case for a watch that does not work while the policy needs
// it: the agent then refuses the whole request.
func checkLockWatch(s *agentServer) (status, detail string) {
	if !s.clearOn.lock {
		return statusOK, "not in use: the agent is not set to forget secrets when the screen locks"
	}
	return statusOK, "registered for the screen-lock signal; repeat the lock test in docs/development.md after a macOS update"
}

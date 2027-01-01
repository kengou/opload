// onepassword.go — what the agent asks 1Password, as an interface that the SDK
// implements (onepassword_sdk.go) and tests replace, the values it answers
// with, and the checks of a secret reference. Only the agent talks to
// 1Password; `init` and `doctor` ask the agent.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// onePassword is every call to 1Password. The agent makes one call at a time,
// each in a goroutine of its own (see sdkcall.go); ctx does not stop a call that
// waits for an approval. No implementation keeps a value.
type onePassword interface {
	// connect builds the client, which can ask the user for an approval, unless
	// there is one.
	connect(ctx context.Context) error
	// resolve reads every reference in one call. Its error is about the call as a
	// whole; a reference that fails on its own says so in its secret.
	resolve(ctx context.Context, refs []string) (map[string]secret, error)
	vaults(ctx context.Context) ([]vault, error)
	items(ctx context.Context, vaultID string) ([]itemSummary, error)
	// fields returns the item without any of its values. Its Vault has the ID only.
	fields(ctx context.Context, vaultID, itemID string) (*item, error)
	// drop gives up the client after a failed call; the next connect builds one.
	drop()
}

// secret is what resolving one reference came to.
type secret struct {
	value string
	err   error
}

type vault struct {
	ID   string
	Name string
	// Shared: another vault has the name too, so only the ID means this one.
	Shared bool
}

// markShared sets Shared, comparing names as 1Password does.
func markShared(vaults []vault) []vault {
	for i := range vaults {
		vaults[i].Shared = slices.ContainsFunc(vaults, func(v vault) bool {
			return v.ID != vaults[i].ID && strings.EqualFold(v.Name, vaults[i].Name)
		})
	}
	return vaults
}

// refName is the name a reference may use for v: none when it is shared.
func (v vault) refName() string {
	if v.Shared {
		return ""
	}
	return v.Name
}

type itemSummary struct {
	ID       string
	Title    string
	Category string
	Vault    vault
}

// itemField describes a field. What its value was is kept only as two facts.
type itemField struct {
	ID    string
	Label string
	Type  string
	// Section is set for a field that lives inside a named section of the item.
	Section *itemSection
	Empty   bool // it has no value
	Seed    bool // its value is the seed of one-time passwords
}

type itemSection struct {
	ID    string
	Label string
}

type item struct {
	ID       string
	Title    string
	Category string
	Vault    vault
	Fields   []itemField
}

type exportPair struct{ Name, Value string }

// Field types as the wire names them: a secret value and a one-time password.
const (
	fieldTypeConcealed = "CONCEALED"
	fieldTypeOTP       = "OTP"
)

// What can be wrong with 1Password as a whole. Each would repeat for every entry
// of a batch, so abortsBatch knows them all.
var (
	errNotSignedIn          = errors.New("1Password did not approve; close any 1Password prompt that is still open, then try again")
	errNoAnswer       error = noAnswerError{}
	errAppMissing           = errors.New("opload cannot find the 1Password app in Applications")
	errAppUnreachable       = errors.New("cannot reach 1Password; open the app and switch on Settings > Developer > Integrate with 1Password SDKs")
	errNoAccount            = errors.New("no 1Password account is set; run `opload config set " + keyAccount +
		" NAME` with the name at the top of 1Password's sidebar, then `opload agent stop`")
	errRefused     = errors.New("1Password refused the connection and gave no reason; check that the account set in opload is the name at the top of 1Password's sidebar")
	errPromptOpen  = errors.New("close the remaining 1Password prompt to continue")
	errRateLimited = errors.New("1Password's rate limit is reached; try again later")
)

// noAnswerError unwraps to context.DeadlineExceeded, whose text is for no user.
type noAnswerError struct{}

func (noAnswerError) Error() string {
	return "1Password did not answer in time; approve the prompt, or unlock the app, then try again"
}
func (noAnswerError) Unwrap() error { return context.DeadlineExceeded }

// pickSecretField selects the most likely secret field from an item.
// Prefers labels like credential / api key / token, otherwise first CONCEALED.
// Used by `opload init` to SUGGEST the field for the profile ref; the user
// can always edit the ref afterwards.
func pickSecretField(it *item) *itemField {
	var firstConcealed *itemField
	for i := range it.Fields {
		f := &it.Fields[i]
		if f.Empty || f.Type != fieldTypeConcealed {
			continue
		}
		switch strings.ToLower(f.Label) {
		case "credential", "password", "api key", "api_key", "token", "access token", "secret":
			return f
		}
		if firstConcealed == nil {
			firstConcealed = f
		}
	}
	return firstConcealed
}

// refNameRe is what 1Password allows in a human-readable reference component.
var refNameRe = regexp.MustCompile(`^[A-Za-z0-9_. -]+$`)

// usableRefComponent reports whether s can stand as one reference component:
// non-empty, only characters 1Password allows, no surrounding whitespace.
func usableRefComponent(s string) bool {
	return refNameRe.MatchString(s) && strings.TrimSpace(s) == s
}

// refComponent picks the name for one reference component when 1Password
// accepts it in a reference, and the ID otherwise.
func refComponent(name, id string) string {
	if usableRefComponent(name) {
		return name
	}
	return id
}

// callError is the failure of a call as a whole, whatever 1Password said: it is
// the failure of no single reference, so it stops the batch (abortsBatch).
type callError struct{ error }

func (e callError) Unwrap() error { return e.error }

// validateSecretRef guards refs before they are sent to 1Password: they must
// be op:// URIs with at least vault/item/field components and contain no
// control bytes, and must not ask for a one-time password (?attribute=otp),
// which cannot be cached. Refs come from the user-authored profile (trusted
// like a shell profile, but typos should fail loudly) and from init-generated
// title/label data (untrusted).
func validateSecretRef(ref string) error {
	const prefix = "op://"
	if !strings.HasPrefix(ref, prefix) {
		// Not quoting the value: a plain secret pasted into the profile must not
		// reach the terminal or agent clients.
		return errors.New("secret ref must start with op://")
	}
	if len(ref) > 2048 {
		return errors.New("secret ref too long")
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f {
			return errors.New("secret ref contains control characters")
		}
	}
	parts := strings.Split(strings.TrimPrefix(ref, prefix), "/")
	if len(parts) < 3 {
		return fmt.Errorf("secret ref %q must have at least vault/item/field", ref)
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("secret ref %q has an empty path component", ref)
		}
	}
	if isOTPRef(ref) {
		return fmt.Errorf("secret ref %q is a one-time-password reference: one-time-password references change every 30 seconds and cannot be cached by opload", ref)
	}
	return nil
}

// isOTPRef reports whether the query string of ref (after the first "?",
// parameters separated by "&") has attribute=otp or attr=otp, or the value
// totp (1Password's SDK documentation names it as an alias). Key and value are
// compared case-insensitively after percent-decoding and trimming, so a spelling
// 1Password might still honour (%6Ftp, a stray space) is caught too; this can only reject more OTP
// requests, never another kind of ref.
func isOTPRef(ref string) bool {
	_, query, ok := strings.Cut(ref, "?")
	if !ok {
		return false
	}
	for param := range strings.SplitSeq(query, "&") {
		k, v, _ := strings.Cut(param, "=")
		k, v = queryPart(k), queryPart(v)
		if (strings.EqualFold(k, "attribute") || strings.EqualFold(k, "attr")) && (strings.EqualFold(v, "otp") || strings.EqualFold(v, "totp")) {
			return true
		}
	}
	return false
}

// queryPart percent-decodes (when valid) and trims one query key or value.
func queryPart(s string) string {
	if dec, err := url.QueryUnescape(s); err == nil {
		s = dec
	}
	return strings.TrimSpace(s)
}

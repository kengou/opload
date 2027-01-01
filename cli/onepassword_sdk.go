// onepassword_sdk.go — onePassword through 1Password's Go SDK: signed in by the
// desktop app. It reads the account from the environment, which the agent fills
// from its settings.
//
// No service accounts: the SDK signs those in with code it compiles in memory,
// which the hardened runtime of the agent forbids and kills it for.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"unicode"

	"github.com/1password/onepassword-sdk-go"
	"golang.org/x/text/unicode/norm"
)

// onePasswordClient is what the agent asks. Tests replace it.
var onePasswordClient onePassword = &sdkClient{}

// accountName is the account for the desktop sign-in: the setting, else the
// variable that 1Password's own tools use. 1Password compares it byte by byte,
// and macOS splits an accented letter in two (NFD) when the app hands the name
// to `config set`, so it is put together again here.
func accountName(lookup func(string) string) string {
	return norm.NFC.String(cmp.Or(lookup(keyAccount), lookup(envAccount)))
}

// sdkClient keeps one client for the life of the process. No lock: the agent
// makes one call at a time.
type sdkClient struct{ client *onepassword.Client }

func (c *sdkClient) connect(ctx context.Context) error {
	if c.client != nil {
		return nil
	}
	account := accountName(os.Getenv)
	if account == "" {
		return errNoAccount // without a call
	}
	client, err := onepassword.NewClient(ctx,
		onepassword.WithIntegrationInfo("opload", "2.0.0"), onepassword.WithDesktopAppIntegration(account))
	if err != nil {
		return sdkError(err)
	}
	c.client = client
	return nil
}

// drop takes the finalizer off the client: it would call into 1Password's
// library at any time, also while another call runs, and nothing there is
// guarded against that.
func (c *sdkClient) drop() {
	if c.client != nil {
		runtime.SetFinalizer(c.client, nil)
		c.client = nil
	}
}

func (c *sdkClient) resolve(ctx context.Context, refs []string) (map[string]secret, error) {
	resp, err := c.client.Secrets().ResolveAll(ctx, refs)
	if err != nil {
		return nil, sdkError(err)
	}
	return resolvedSecrets(refs, resp), nil
}

func resolvedSecrets(refs []string, resp onepassword.ResolveAllResponse) map[string]secret {
	out := make(map[string]secret, len(refs))
	for _, ref := range refs {
		switch r := resp.IndividualResponses[ref]; {
		case r.Error != nil:
			out[ref] = secret{err: refError(r.Error.Type)}
		case r.Content == nil:
			out[ref] = secret{err: errors.New("1Password returned no value for this reference")}
		default:
			out[ref] = secret{value: r.Content.Secret}
		}
	}
	return out
}

func (c *sdkClient) vaults(ctx context.Context) ([]vault, error) {
	list, err := c.client.Vaults().List(ctx)
	if err != nil {
		return nil, sdkError(err)
	}
	out := make([]vault, len(list))
	for i, v := range list {
		out[i] = vault{ID: v.ID, Name: v.Title}
	}
	return out, nil
}

func (c *sdkClient) items(ctx context.Context, vaultID string) ([]itemSummary, error) {
	list, err := c.client.Items().List(ctx, vaultID)
	if err != nil {
		return nil, sdkError(err)
	}
	out := make([]itemSummary, 0, len(list))
	for _, it := range list {
		if it.State != onepassword.ItemStateArchived {
			out = append(out, itemSummary{ID: it.ID, Title: it.Title, Category: categoryName(it.Category), Vault: vault{ID: it.VaultID}})
		}
	}
	return out, nil
}

func (c *sdkClient) fields(ctx context.Context, vaultID, itemID string) (*item, error) {
	got, err := c.client.Items().Get(ctx, vaultID, itemID)
	if err != nil {
		return nil, sdkError(err)
	}
	return describeItem(&got), nil
}

// describeItem is the item without its values, which stay with got.
func describeItem(got *onepassword.Item) *item {
	sections := make(map[string]string, len(got.Sections))
	for _, s := range got.Sections {
		sections[s.ID] = s.Title
	}
	it := &item{ID: got.ID, Title: got.Title, Category: categoryName(got.Category), Vault: vault{ID: got.VaultID}}
	for _, f := range got.Fields {
		field := itemField{ID: f.ID, Label: f.Title, Type: typeName(f.FieldType), Empty: f.Value == "", Seed: isOTPSeed(f.Value)}
		if f.SectionID != nil && *f.SectionID != "" {
			field.Section = &itemSection{ID: *f.SectionID, Label: sections[*f.SectionID]}
		}
		it.Fields = append(it.Fields, field)
	}
	return it
}

func isOTPSeed(value string) bool {
	const seed = "otpauth://"
	value = strings.TrimSpace(value)
	return len(value) >= len(seed) && strings.EqualFold(value[:len(seed)], seed)
}

// The wire, the profile's comments and the terminal keep the names that `op`
// gave categories and field types, such as API_CREDENTIAL and CONCEALED.
func categoryName(c onepassword.ItemCategory) string {
	if c == onepassword.ItemCategoryAPICredentials {
		return "API_CREDENTIAL"
	}
	return upperSnake(string(c))
}

func typeName(t onepassword.ItemFieldType) string {
	switch t {
	case onepassword.ItemFieldTypeText:
		return "STRING"
	case onepassword.ItemFieldTypeTOTP:
		return fieldTypeOTP
	case onepassword.ItemFieldTypeSSHKey:
		return "SSHKEY"
	}
	return upperSnake(string(t))
}

// upperSnake turns SecureNote into SECURE_NOTE.
func upperSnake(s string) string {
	var b strings.Builder
	lower := false
	for _, r := range s {
		if lower && unicode.IsUpper(r) {
			b.WriteByte('_')
		}
		lower = unicode.IsLower(r)
		b.WriteRune(unicode.ToUpper(r))
	}
	return b.String()
}

// The texts of the SDK and of 1Password that say what failed. The SDK has no
// types for them; an upgrade of the SDK has to check them.
const (
	sdkTextNoApp         = "desktop application not found"
	sdkTextNoLibrary     = "failed to open library"
	sdkTextWrongLibrary  = "failed to load " // a library without the symbols the SDK needs
	sdkTextChannelClosed = "connection channel is closed"
	sdkTextDropped       = "connection was unexpectedly dropped"
	sdkTextDenied        = "Denied authorization"
	sdkTextUnanswered    = "invalid client id" // how an unanswered prompt ends
	// All that is said when the client is refused without a prompt, as for an
	// account the app does not know.
	sdkTextNoReason = "error initializing client: An error occurred when processing SDK request: Error"
)

var sdkTexts = []struct {
	text string
	err  error
}{
	{sdkTextNoApp, errAppMissing},
	{sdkTextNoLibrary, errAppMissing},
	{sdkTextWrongLibrary, errAppMissing},
	{sdkTextChannelClosed, errAppUnreachable},
	{sdkTextDropped, errAppUnreachable},
	{sdkTextDenied, errNotSignedIn},
	{sdkTextUnanswered, errNoAnswer},
}

// sdkError is err as one of the errors the agent knows, else its text, which is
// untrusted: it can be JSON with the data of an item, so all from a brace on is
// dropped, and the rest is cut and cleaned.
func sdkError(err error) error {
	if _, ok := errors.AsType[*onepassword.RateLimitExceededError](err); ok {
		return errRateLimited
	}
	if _, ok := errors.AsType[*onepassword.DesktopSessionExpiredError](err); ok {
		return errNotSignedIn
	}
	if _, ok := errors.AsType[*onepassword.AuthExpiredError](err); ok {
		return errNotSignedIn
	}
	text := err.Error()
	for _, known := range sdkTexts {
		if strings.Contains(text, known.text) {
			return known.err
		}
	}
	text, _, _ = strings.Cut(text, "{")
	if text = strings.TrimSpace(lastErrorText(text)); text == "" {
		return errors.New("1Password failed")
	}
	if text == sdkTextNoReason {
		return errRefused
	}
	return fmt.Errorf("1Password: %s", text)
}

// refError says why one reference was not resolved.
func refError(kind onepassword.ResolveReferenceErrorTypes) error {
	text, ok := refErrorTexts[kind]
	if !ok {
		text = "1Password cannot resolve this reference"
	}
	return errors.New(text)
}

var refErrorTexts = map[onepassword.ResolveReferenceErrorTypes]string{
	onepassword.ResolveReferenceErrorTypeVariantParsing:                             "1Password cannot read this reference",
	onepassword.ResolveReferenceErrorTypeVariantFieldNotFound:                       "the item has no such field",
	onepassword.ResolveReferenceErrorTypeVariantVaultNotFound:                       "there is no such vault",
	onepassword.ResolveReferenceErrorTypeVariantTooManyVaults:                       "more than one vault has this name",
	onepassword.ResolveReferenceErrorTypeVariantItemNotFound:                        "the vault has no such item",
	onepassword.ResolveReferenceErrorTypeVariantTooManyItems:                        "more than one item has this name",
	onepassword.ResolveReferenceErrorTypeVariantTooManyMatchingFields:               "more than one field has this name",
	onepassword.ResolveReferenceErrorTypeVariantNoMatchingSections:                  "the item has no such section",
	onepassword.ResolveReferenceErrorTypeVariantIncompatibleTOTPQueryParameterField: "the field has no one-time password",
	onepassword.ResolveReferenceErrorTypeVariantUnableToGenerateTOTPCode:            "1Password cannot make the one-time password",
	onepassword.ResolveReferenceErrorTypeVariantSSHKeyMetadataNotFound:              "the SSH key lacks what the reference asks for",
	onepassword.ResolveReferenceErrorTypeVariantUnsupportedFileFormat:               "1Password cannot read a file of this format",
	onepassword.ResolveReferenceErrorTypeVariantIncompatibleSSHKeyQueryParameterField: "the reference asks for an SSH key " +
		"format of a field that is none",
	onepassword.ResolveReferenceErrorTypeVariantUnableToParsePrivateKey:           "1Password cannot read the private key",
	onepassword.ResolveReferenceErrorTypeVariantUnableToFormatPrivateKeyToOpenSSH: "1Password cannot write the key as OpenSSH",
}

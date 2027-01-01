package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/1password/onepassword-sdk-go"
)

// Nothing here builds a client or loads 1Password's library: these tests look at
// what the agent does with what the SDK returns.

func TestPickSecretField(t *testing.T) {
	mk := func(fields ...itemField) *item { return &item{Title: "t", Fields: fields} }

	// Preferred label wins over an earlier generic concealed field.
	it := mk(
		itemField{Label: "notes", Type: fieldTypeConcealed},
		itemField{Label: "credential", Type: fieldTypeConcealed},
	)
	if f := pickSecretField(it); f == nil || f.Label != "credential" {
		t.Errorf("preferred label: got %+v", f)
	}

	// First concealed is the fallback.
	it = mk(
		itemField{Label: "username", Type: "STRING"},
		itemField{Label: "weird", Type: fieldTypeConcealed},
	)
	if f := pickSecretField(it); f == nil || f.Label != "weird" {
		t.Errorf("fallback: got %+v", f)
	}

	// Empty values are skipped; no concealed → nil.
	it = mk(itemField{Label: "credential", Type: fieldTypeConcealed, Empty: true})
	if f := pickSecretField(it); f != nil {
		t.Errorf("empty value: got %+v", f)
	}
}

// A reference that is no reference, or one of a one-time password, is never sent
// to 1Password, and fails alone.
func TestLoad_BadReferencesAreNotSent(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	var asked []string
	stubOnePassword(t, &fakeOnePassword{resolveFn: func(_ context.Context, refs []string) (map[string]secret, error) {
		asked = append(asked, refs...)
		return map[string]secret{"op://W/a/f": {value: "dummy-value"}}, nil
	}})
	entries := []profileEntry{
		{Name: "BAD", Ref: "not-a-ref"},
		{Name: "OTP", Ref: "op://W/a/one-time password?attribute=otp"},
		{Name: "A", Ref: "op://W/a/f"},
	}
	srv.setList(&secretList{path: os.Getenv("OPLOAD_PROFILE"), entries: entries})
	res, _, end := srv.warmStale(context.Background(), agentRequest{}, srv.heldList(), "")
	end()
	if !slices.Equal(asked, []string{"op://W/a/f"}) {
		t.Errorf("sent %q", asked)
	}
	if res.warmed != 1 || res.failed.count() != 2 || !strings.Contains(res.failed.texts["OTP"], "one-time-password") {
		t.Errorf("warmed %d, failed %v", res.warmed, res.failed.texts)
	}
}

// The app's `config set` gets an accented letter as two characters, and a file
// that was written so is not written again.
func TestAccountName_AccentIsOneCharacter(t *testing.T) {
	const composed, split = "Caf\u00e9", "Cafe\u0301"
	for _, key := range []string{keyAccount, envAccount} {
		for _, name := range []string{composed, split} {
			got := accountName(func(k string) string {
				if k == key {
					return name
				}
				return ""
			})
			if got != composed {
				t.Errorf("%s=%+q: got %+q, want %+q", key, name, got, composed)
			}
		}
	}
}

// The value of a secret stays as 1Password has it, its last newline too.
func TestResolvedSecrets(t *testing.T) {
	const multi = "-----BEGIN KEY-----\nabc\n-----END KEY-----\n"
	notFound := onepassword.NewResolveReferenceErrorTypeVariantItemNotFound()
	odd := onepassword.ResolveReferenceError{Type: "LEAK-MARKER"}
	got := resolvedSecrets([]string{"a", "b", "c", "d"}, onepassword.ResolveAllResponse{
		IndividualResponses: map[string]onepassword.Response[onepassword.ResolvedReference, onepassword.ResolveReferenceError]{
			"a": {Content: &onepassword.ResolvedReference{Secret: multi}},
			"b": {Error: &notFound},
			"c": {Error: &odd},
		},
	})
	if got["a"].value != multi || got["a"].err != nil {
		t.Errorf("a = %v", got["a"].err)
	}
	for ref, want := range map[string]string{
		"b": "the vault has no such item",
		"c": "1Password cannot resolve this reference",
		"d": "1Password returned no value for this reference",
	} {
		if got[ref].err == nil || got[ref].err.Error() != want || errorCodeOf(got[ref].err) != codeOpFailed {
			t.Errorf("%s: %v, want %q", ref, got[ref].err, want)
		}
	}
}

func TestSDKError(t *testing.T) {
	for _, tc := range []struct {
		text, code string
		want       error
	}{
		{"1Password desktop application not found", codeAppMissing, errAppMissing},
		{"failed to open library", codeAppMissing, errAppMissing},
		{"failed to load send_message", codeAppMissing, errAppMissing},
		{"desktop app connection channel is closed. Make sure Settings > Developer", codeUnreachable, errAppUnreachable},
		{"connection was unexpectedly dropped by the desktop app", codeUnreachable, errAppUnreachable},
		{"error initializing client: Denied authorization for SDK client", codeNotSignedIn, errNotSignedIn},
		{`{"name":"x","message":"Denied authorization"}`, codeNotSignedIn, errNotSignedIn},
		{"invalid client id", codeTimeout, errNoAnswer},
		{"error initializing client: An error occurred when processing SDK request: Error", codeOpFailed, errRefused},
	} {
		got := sdkError(errors.New(tc.text))
		if !errors.Is(got, tc.want) || errorCodeOf(got) != tc.code || !abortsBatch(got) {
			t.Errorf("%q: %v (%s), want %v (%s)", tc.text, got, errorCodeOf(got), tc.want, tc.code)
		}
	}
	for _, err := range []error{&onepassword.RateLimitExceededError{}, fmt.Errorf("x: %w", &onepassword.RateLimitExceededError{})} {
		if got := sdkError(err); !errors.Is(got, errRateLimited) || errorCodeOf(got) != codeOpFailed {
			t.Errorf("rate limit: %v", got)
		}
	}
	for _, err := range []error{&onepassword.DesktopSessionExpiredError{}, &onepassword.AuthExpiredError{}} {
		if got := sdkError(err); !errors.Is(got, errNotSignedIn) {
			t.Errorf("%T: %v", err, got)
		}
	}
	// Any other text is untrusted: cleaned, cut, and nothing from a brace on.
	for text, want := range map[string]string{
		"bad \x1b[31mthing\nLEAK-MARKER":         "1Password: bad ?[31mthing",
		`bad item {"value":"LEAK-MARKER"}`:       "1Password: bad item",
		`{"value":"LEAK-MARKER"}`:                "1Password failed",
		strings.Repeat("x", 500) + "LEAK-MARKER": "1Password: " + strings.Repeat("x", maxLastErrorLen),
	} {
		if got := sdkError(errors.New(text)); got.Error() != want || errorCodeOf(got) != codeOpFailed || abortsBatch(got) {
			t.Errorf("%.40q: %q, want %q", text, got, want)
		}
	}
}

// What describes an item holds no value of it.
func TestDescribeItem_HoldsNoValue(t *testing.T) {
	section := "s1"
	got := describeItem(&onepassword.Item{
		ID: "itm1", Title: "Deploy", VaultID: "vlt1", Category: onepassword.ItemCategoryAPICredentials,
		Notes:    leakMarker,
		Sections: []onepassword.ItemSection{{ID: section, Title: "Old"}},
		Fields: []onepassword.ItemField{
			{ID: "u", Title: "username", FieldType: onepassword.ItemFieldTypeText, Value: leakMarker},
			{ID: "c", Title: "token", FieldType: onepassword.ItemFieldTypeConcealed, Value: leakMarker, SectionID: &section},
			{ID: "e", Title: "empty", FieldType: onepassword.ItemFieldTypeConcealed},
			{ID: "o", Title: "code", FieldType: onepassword.ItemFieldTypeTOTP, Value: leakMarker},
			{ID: "s", Title: "seed", FieldType: onepassword.ItemFieldTypeConcealed, Value: " OTPAuth://totp/x?secret=" + leakMarker},
		},
	})
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), leakMarker) {
		t.Fatalf("the description holds a value: %v", err)
	}
	if got.Category != "API_CREDENTIAL" || got.Vault.ID != "vlt1" {
		t.Errorf("item = %+v", got)
	}
	var types []string
	var cacheable, empty []bool
	for i := range got.Fields {
		types = append(types, got.Fields[i].Type)
		cacheable = append(cacheable, cacheableField(&got.Fields[i]))
		empty = append(empty, got.Fields[i].Empty)
	}
	if !slices.Equal(types, []string{"STRING", "CONCEALED", "CONCEALED", "OTP", "CONCEALED"}) ||
		!slices.Equal(cacheable, []bool{true, true, true, false, false}) ||
		!slices.Equal(empty, []bool{false, false, true, false, false}) {
		t.Errorf("types %v, cacheable %v, empty %v", types, cacheable, empty)
	}
	if s := got.Fields[1].Section; s == nil || s.ID != section || s.Label != "Old" {
		t.Errorf("section = %+v", s)
	}
}

func TestCategoryName(t *testing.T) {
	for in, want := range map[onepassword.ItemCategory]string{
		onepassword.ItemCategoryLogin: "LOGIN", onepassword.ItemCategorySecureNote: "SECURE_NOTE",
		onepassword.ItemCategorySSHKey: "SSH_KEY", onepassword.ItemCategoryAPICredentials: "API_CREDENTIAL",
	} {
		if got := categoryName(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// Without an account the SDK is not called, also not with a service account token:
// signing in with one kills the signed agent.
func TestSDKClient_NoAccount(t *testing.T) {
	for _, name := range []string{keyAccount, envAccount} {
		setOrUnsetEnv(t, name, "")
	}
	t.Setenv(envServiceToken, leakMarker)
	if err := (&sdkClient{}).connect(context.Background()); !errors.Is(err, errNoAccount) {
		t.Errorf("err = %v", err)
	}
}

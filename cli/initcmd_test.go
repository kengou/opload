package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// opItemJSON is an item with one concealed field, as a script gives it.
func opItemJSON(t *testing.T, id, title, fieldLabel, fieldValue string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"id": id, "title": title, "fields": []map[string]string{
		{"id": "username", "label": "username", "type": "STRING", "value": "user"},
		{"id": "f1", "label": fieldLabel, "type": fieldTypeConcealed, "value": fieldValue},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// workVault is the vault of stubInit(t, "Work", ...).
var workVault = vault{ID: "v1", Name: "Work"}

// stubInit gives init an agent in this process, with fn behind it and one vault
// of the name vaultName.
func stubInit(t *testing.T, vaultName string, fn func(args ...string) ([]byte, error)) {
	t.Helper()
	stubOp(t, func(args ...string) ([]byte, error) {
		if args[0] == "vault" {
			return json.Marshal([]vault{{ID: "v1", Name: vaultName}})
		}
		return fn(args...)
	})
	stubAgent(t, newAgentServer(context.Background(), io.Discard))
}

func TestBuildProfileEntries(t *testing.T) {
	t.Setenv("OPLOAD_PROFILE", filepath.Join(t.TempDir(), "profile.env"))
	items := []itemSummary{
		{ID: "id1", Title: "Jira PAT", Category: "API_CREDENTIAL"},
		{ID: "id2", Title: "GitLab", Category: "LOGIN"},
		{ID: "id3", Title: "No Secret Here", Category: "SECURE_NOTE"},
	}
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		if args[0] != "item" || args[1] != "get" {
			return nil, fmt.Errorf("unexpected args %v", args)
		}
		switch args[2] {
		case "id1":
			return opItemJSON(t, "id1", "Jira PAT", "credential", "x"), nil
		case "id2":
			return opItemJSON(t, "id2", "GitLab", "password", "y"), nil
		case "id3":
			return []byte(`{"id":"id3","title":"No Secret Here"}`), nil
		}
		return nil, fmt.Errorf("unknown id %q", args[2])
	})

	var errOut strings.Builder
	entries, comments := buildProfileEntries(workVault, items, []string{"id1", "id2", "id3", "ghost"}, nil, &errOut)
	want := []profileEntry{
		{"JIRA_PAT", "op://Work/id1/credential"},
		{"GITLAB", "op://Work/id2/password"},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %+v", entries, want)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, entries[i], want[i])
		}
	}
	if !strings.Contains(comments["JIRA_PAT"], "Jira PAT") {
		t.Errorf("comments = %v", comments)
	}
	if !strings.Contains(errOut.String(), "no concealed field") || !strings.Contains(errOut.String(), "ghost") {
		t.Errorf("warnings = %q", errOut.String())
	}
}

func TestBuildProfileEntries_ExistingNameSameRefUpdatesInPlace(t *testing.T) {
	existing := []profileEntry{{"JIRA_PAT", "op://Work/id1/credential"}}
	items := []itemSummary{{ID: "id1", Title: "Jira PAT", Category: "API_CREDENTIAL"}}
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		return opItemJSON(t, "id1", "Jira PAT", "credential", "x"), nil
	})

	var errOut strings.Builder
	entries, _ := buildProfileEntries(workVault, items, []string{"id1"}, existing, &errOut)
	if len(entries) != 1 || entries[0].Name != "JIRA_PAT" {
		t.Errorf("re-adding same item must keep its name, got %+v", entries)
	}
}

func TestBuildProfileEntries_TitleCollisionGetsSuffix(t *testing.T) {
	existing := []profileEntry{{"JIRA_PAT", "op://Work/other/credential"}}
	items := []itemSummary{{ID: "id9", Title: "Jira PAT", Category: "API_CREDENTIAL"}}
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		return opItemJSON(t, "id9", "Jira PAT", "credential", "x"), nil
	})

	var errOut strings.Builder
	entries, _ := buildProfileEntries(workVault, items, []string{"id9"}, existing, &errOut)
	if len(entries) != 1 || entries[0].Name != "JIRA_PAT_2" {
		t.Errorf("colliding title must get a suffix, got %+v", entries)
	}
}

// opItemListStub serves `op item list` with items and `op item get ID` with a
// one-concealed-field item titled after the summary.
func opItemListStub(t *testing.T, items []itemSummary) {
	t.Helper()
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		if args[0] != "item" {
			return nil, fmt.Errorf("unexpected op %v", args)
		}
		if args[1] == "list" {
			data, err := json.Marshal(items)
			if err != nil {
				t.Fatal(err)
			}
			return data, nil
		}
		for _, it := range items {
			if it.ID == args[2] {
				return opItemJSON(t, it.ID, it.Title, "credential", "x"), nil
			}
		}
		return nil, fmt.Errorf("unknown id %q", args[2])
	})
}

// With FOO and FOO_2 already in the profile, a new item titled 'Foo' must
// become FOO_3: reusing FOO_2 would replace that line and lose its entry.
func TestRunInit_CollisionSkipsTakenSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := os.WriteFile(path, []byte("FOO=op://Work/a/credential\nFOO_2=op://Work/b/credential\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}})

	var out, errOut strings.Builder
	if err := runInit([]string{"--vault", "Work", "--items", "c"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	entries, err := loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	want := []profileEntry{
		{"FOO", "op://Work/a/credential"},
		{"FOO_2", "op://Work/b/credential"},
		{"FOO_3", "op://Work/c/credential"},
	}
	if fmt.Sprint(entries) != fmt.Sprint(want) {
		t.Errorf("profile = %+v, want %+v", entries, want)
	}
	if !strings.Contains(errOut.String(), "1 added, 0 updated") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// An existing profile init cannot parse must be refused before any op call,
// and left byte-for-byte untouched.
func TestRunInit_UnparsableProfileRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	orig := []byte("FOO=op://Work/a/credential\nthis line is not an entry\n")
	if err := os.WriteFile(path, orig, 0600); err != nil {
		t.Fatal(err)
	}
	stubOp(t, func(args ...string) ([]byte, error) {
		t.Errorf("op called with %v", args)
		return nil, errors.New("unexpected")
	})

	var out, errOut strings.Builder
	err := runInit([]string{"--vault", "Work", "--items", "c"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "fix or move the profile") {
		t.Errorf("err = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(orig) {
		t.Errorf("profile modified:\n%s", got)
	}
}

// A profile that exists but holds only comments is a valid merge target.
func TestRunInit_CommentOnlyProfileMerges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := os.WriteFile(path, []byte("# my secrets\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}})

	var out, errOut strings.Builder
	if err := runInit([]string{"--vault", "Work", "--items", "c"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "# my secrets\n") || !strings.Contains(string(got), "FOO=op://Work/c/credential") {
		t.Errorf("profile:\n%s", got)
	}
}

func TestRunInit_NonInteractive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		if args[0] != "item" {
			return nil, fmt.Errorf("unexpected op %v", args)
		}
		if args[1] == "list" {
			data, err := json.Marshal([]itemSummary{{ID: "id1", Title: "Jira PAT", Category: "API_CREDENTIAL"}})
			if err != nil {
				t.Fatal(err)
			}
			return data, nil
		}
		return opItemJSON(t, "id1", "Jira PAT", "credential", "x"), nil
	})

	var out, errOut strings.Builder
	if err := runInit([]string{"--vault", "Work", "--items", "id1"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	entries, err := loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Ref != "op://Work/id1/credential" {
		t.Errorf("profile = %+v", entries)
	}
	if !strings.Contains(errOut.String(), `eval "$(opload env)"`) {
		t.Errorf("missing next-step hint: %q", errOut.String())
	}
}

func TestRunInit_ItemsWithoutVault(t *testing.T) {
	t.Setenv("OPLOAD_VAULT", "")
	var out, errOut strings.Builder
	err := runInit([]string{"--items", "id1"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--items requires --vault") {
		t.Errorf("err = %v", err)
	}
}

func TestRunInit_RepeatedRunWithCollidingTitleAddsOneEntry(t *testing.T) {
	writeTestProfile(t, "FOO=op://Work/a/credential")
	opItemListStub(t, []itemSummary{{ID: "b", Title: "Foo", Category: "LOGIN"}})
	for range 2 {
		if err := runInit([]string{"--vault", "Work", "--items", "b"}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	e, err := loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	want := "[{FOO op://Work/a/credential} {FOO_2 op://Work/b/credential}]"
	if fmt.Sprint(e) != want {
		t.Errorf("profile = %v, want %s", e, want)
	}
}

func TestBuildProfileEntries_SectionKeptInRef(t *testing.T) {
	stubInit(t, "Work", func(...string) ([]byte, error) {
		return []byte(`{"id":"a","title":"Test","fields":[{"id":"cf","section":{"id":"s","label":"custom"},"type":"CONCEALED","label":"token","value":"demo"}]}`), nil
	})
	e, _ := buildProfileEntries(workVault, []itemSummary{{ID: "a"}}, []string{"a"}, nil, io.Discard)
	if len(e) != 1 || e[0].Ref != "op://Work/a/custom/token" {
		t.Errorf("entries = %v, want op://Work/a/custom/token", e)
	}
}

func TestBuildProfileEntries_ExistingSuffixedNameUpdatedInPlace(t *testing.T) {
	existing := []profileEntry{{"FOO", "op://Work/a/credential"}, {"FOO_2", "op://Work/c/credential"}}
	opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}})
	entries, _ := buildProfileEntries(workVault, []itemSummary{{ID: "c", Title: "Foo"}}, []string{"c"}, existing, io.Discard)
	if fmt.Sprint(entries) != "[{FOO_2 op://Work/c/credential}]" {
		t.Errorf("entries = %v, want FOO_2 reused", entries)
	}
}

func TestBuildProfileEntries_HandRenamedEntryKeepsName(t *testing.T) {
	existing := []profileEntry{{"MY_TOKEN", "op://Work/c/credential"}}
	opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}})
	entries, _ := buildProfileEntries(workVault, []itemSummary{{ID: "c", Title: "Foo"}}, []string{"c"}, existing, io.Discard)
	if fmt.Sprint(entries) != "[{MY_TOKEN op://Work/c/credential}]" {
		t.Errorf("entries = %v, want MY_TOKEN", entries)
	}
}

func TestBuildProfileEntries_SeveralExistingEntriesUseFirst(t *testing.T) {
	existing := []profileEntry{{"ONE", "op://Work/c/credential"}, {"TWO", "op://Work/c/credential"}}
	opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}})
	entries, _ := buildProfileEntries(workVault, []itemSummary{{ID: "c", Title: "Foo"}}, []string{"c"}, existing, io.Discard)
	if fmt.Sprint(entries) != "[{ONE op://Work/c/credential}]" {
		t.Errorf("entries = %v, want ONE", entries)
	}
}

func TestBuildProfileEntries_SameIDTwiceYieldsOneEntry(t *testing.T) {
	items := []itemSummary{{ID: "a", Title: "Foo", Category: "LOGIN"}}
	opItemListStub(t, items)
	var errOut strings.Builder
	entries, _ := buildProfileEntries(workVault, items, []string{"a", "a"}, nil, &errOut)
	if fmt.Sprint(entries) != "[{FOO op://Work/a/credential}]" {
		t.Errorf("entries = %v, want one FOO", entries)
	}
	if errOut.Len() != 0 {
		t.Errorf("duplicate must be skipped silently, got %q", errOut.String())
	}
}

func TestBuildProfileEntries_DifferentItemsSameTitleGetSuffix(t *testing.T) {
	items := []itemSummary{{ID: "a", Title: "Foo", Category: "LOGIN"}, {ID: "b", Title: "Foo", Category: "LOGIN"}}
	opItemListStub(t, items)
	entries, _ := buildProfileEntries(workVault, items, []string{"a", "b"}, nil, io.Discard)
	if fmt.Sprint(entries) != "[{FOO op://Work/a/credential} {FOO_2 op://Work/b/credential}]" {
		t.Errorf("entries = %v", entries)
	}
}

func TestRefComponent(t *testing.T) {
	cases := []struct{ name, id, want string }{
		{"credential", "id1", "credential"},
		{"api key", "id1", "api key"},
		{"My_Vault-1.x", "id1", "My_Vault-1.x"},
		{"api/key", "id1", "id1"},
		{"naïve", "id1", "id1"},
		{"a?b", "id1", "id1"},
		{"", "id1", "id1"},
		{"api/key", "", ""},
	}
	for _, tc := range cases {
		if got := refComponent(tc.name, tc.id); got != tc.want {
			t.Errorf("refComponent(%q, %q) = %q, want %q", tc.name, tc.id, got, tc.want)
		}
	}
}

func TestBuildProfileEntries_RefComponents(t *testing.T) {
	cases := []struct {
		name    string
		vault   string
		field   string
		section string // JSON object or ""
		want    string // "" = skipped
	}{
		{"plain field", "Work", `"id":"f1","label":"credential"`, "", "op://Work/a/credential"},
		{"field label with slash uses field id", "Work", `"id":"f1","label":"api/key"`, "", "op://Work/a/f1"},
		{"empty field label uses field id", "Work", `"id":"f1","label":""`, "", "op://Work/a/f1"},
		{"section label used", "Work", `"id":"f1","label":"token"`, `{"id":"s1","label":"custom"}`, "op://Work/a/custom/token"},
		{"section label with slash uses section id", "Work", `"id":"f1","label":"token"`, `{"id":"s1","label":"My/Section"}`, "op://Work/a/s1/token"},
		{"empty section label uses section id", "Work", `"id":"f1","label":"token"`, `{"id":"s1","label":""}`, "op://Work/a/s1/token"},
		{"section without id is ignored", "Work", `"id":"f1","label":"token"`, `{"id":"","label":"custom"}`, "op://Work/a/token"},
		{"vault with slash uses vault id", "Team/Prod", `"id":"f1","label":"token"`, "", "op://v1/a/token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sectionJSON := ""
			if tc.section != "" {
				sectionJSON = `,"section":` + tc.section
			}
			stubInit(t, tc.vault, func(args ...string) ([]byte, error) {
				if args[0] != "item" || args[1] != "get" || args[2] != "a" {
					return nil, fmt.Errorf("unexpected op %v", args)
				}
				return []byte(`{"id":"a","title":"Test","fields":[{` + tc.field + `,"type":"CONCEALED","value":"x"` + sectionJSON + `}]}`), nil
			})
			items := []itemSummary{{ID: "a", Title: "Test"}}
			var errOut strings.Builder
			e, _ := buildProfileEntries(vault{ID: "v1", Name: tc.vault}, items, []string{"a"}, nil, &errOut)
			if len(e) != 1 || e[0].Ref != tc.want {
				t.Errorf("entries = %v, want ref %s", e, tc.want)
			}
		})
	}
}

func TestRefComponent_RejectsSurroundingWhitespace(t *testing.T) {
	for _, name := range []string{"   ", " password", "password ", "\tx"} {
		if got := refComponent(name, "f1"); got != "f1" {
			t.Errorf("refComponent(%q) = %q, want the ID", name, got)
		}
	}
}

func buildOne(t *testing.T, itemJSON string, existing []profileEntry) (entries []profileEntry, warnings string) {
	t.Helper()
	stubInit(t, "Work", func(...string) ([]byte, error) { return []byte(itemJSON), nil })
	var errOut strings.Builder
	e, _ := buildProfileEntries(workVault, []itemSummary{{ID: "a", Title: "Test"}}, []string{"a"}, existing, &errOut)
	return e, errOut.String()
}

func TestBuildProfileEntries_BlankFieldLabelUsesFieldID(t *testing.T) {
	for _, label := range []string{"   ", " password"} {
		e, w := buildOne(t, `{"id":"a","title":"Test","fields":[{"id":"f1","label":"`+label+`","type":"CONCEALED","value":"x"}]}`, nil)
		if len(e) != 1 || e[0].Ref != "op://Work/a/f1" {
			t.Errorf("label %q: entries = %v, warnings = %q", label, e, w)
		}
	}
}

func TestBuildProfileEntries_UnusableIDsSkipItem(t *testing.T) {
	cases := []struct{ name, json, want string }{
		{"section id", `{"id":"a","title":"Test","fields":[{"id":"f1","label":"t","type":"CONCEALED","value":"x","section":{"id":"a/b","label":"bad/label"}}]}`, "section"},
		{"field id", `{"id":"a","title":"Test","fields":[{"id":"s?attribute=otp","label":"a/b","type":"CONCEALED","value":"x"}]}`, "field"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, w := buildOne(t, tc.json, nil)
			if len(e) != 0 || !strings.Contains(w, "Test") || !strings.Contains(w, tc.want) {
				t.Errorf("entries = %v, warnings = %q", e, w)
			}
		})
	}
}

const sectionItemJSON = `{"id":"a","title":"Test","fields":[{"id":"f1","label":"tok","type":"CONCEALED","value":"x","section":{"id":"s1","label":"add more"}}]}`

func TestBuildProfileEntries_OldFormRefReusesName(t *testing.T) {
	e, _ := buildOne(t, sectionItemJSON, []profileEntry{{"FOO", "op://Work/a/tok"}})
	if fmt.Sprint(e) != "[{FOO op://Work/a/add more/tok}]" {
		t.Errorf("entries = %v", e)
	}
}

func TestBuildProfileEntries_NewFormRefBeatsOldForm(t *testing.T) {
	existing := []profileEntry{{"OLD", "op://Work/a/tok"}, {"NEW", "op://Work/a/add more/tok"}}
	e, _ := buildOne(t, sectionItemJSON, existing)
	if fmt.Sprint(e) != "[{NEW op://Work/a/add more/tok}]" {
		t.Errorf("entries = %v", e)
	}
}

func TestBuildProfileEntries_OldFormLookupSkippedWhenAmbiguous(t *testing.T) {
	cases := []struct {
		name, json string
		existing   profileEntry
		wantRef    string
	}{
		{
			"same label in a section",
			`{"id":"a","title":"Test","fields":[{"id":"f0","label":"password","type":"CONCEALED","value":""},{"id":"f1","label":"password","type":"CONCEALED","value":"x","section":{"id":"s1","label":"Backup"}}]}`,
			profileEntry{"MAIN", "op://Work/a/password"}, "op://Work/a/Backup/f1",
		},
		{
			"non-concealed field with the same label",
			`{"id":"a","title":"Test","fields":[{"id":"f0","label":"token","type":"STRING","value":"pub"},{"id":"f1","label":"token","type":"CONCEALED","value":"x","section":{"id":"s1","label":"API"}}]}`,
			profileEntry{"PUB", "op://Work/a/token"}, "op://Work/a/API/f1",
		},
		{
			"label differing only in case",
			`{"id":"a","title":"Test","fields":[{"id":"f0","label":"Password","type":"CONCEALED","value":""},{"id":"f1","label":"password","type":"CONCEALED","value":"x","section":{"id":"s1","label":"Backup"}}]}`,
			profileEntry{"MAIN", "op://Work/a/password"}, "op://Work/a/Backup/f1",
		},
		{
			"another field's ID equals the label",
			`{"id":"a","title":"Test","fields":[{"id":"password","label":"PIN","type":"CONCEALED","value":""},{"id":"f1","label":"password","type":"CONCEALED","value":"x","section":{"id":"s1","label":"Backup"}}]}`,
			profileEntry{"MAIN", "op://Work/a/password"}, "op://Work/a/Backup/f1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, w := buildOne(t, tc.json, []profileEntry{tc.existing})
			if len(e) != 1 || e[0].Ref != tc.wantRef || e[0].Name == tc.existing.Name {
				t.Errorf("entries = %v, warnings = %q; want a separate entry with %s", e, w, tc.wantRef)
			}
		})
	}
}

// The line an earlier init wrote for a field whose label is shared names that
// field through its section: it is recognised and rewritten in place.
func TestBuildProfileEntries_SectionedLabelRefReusesName(t *testing.T) {
	const itemJSON = `{"id":"a","title":"Test","fields":[{"id":"f0","label":"password","type":"CONCEALED","value":""},{"id":"f1","label":"password","type":"CONCEALED","value":"x","section":{"id":"s1","label":"Backup"}}]}`
	writeTestProfile(t, "# mine", "MAIN=op://Work/a/password", "SPARE=op://Work/a/Backup/password", "LAST=op://Work/z/credential")
	path := os.Getenv("OPLOAD_PROFILE")
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		if args[1] == "list" {
			return []byte(`[{"id":"a","title":"Test","category":"LOGIN"}]`), nil
		}
		return []byte(itemJSON), nil
	})
	if err := runInit([]string{"--vault", "Work", "--items", "a"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := "# mine\nMAIN=op://Work/a/password\nSPARE=op://Work/a/Backup/f1\nLAST=op://Work/z/credential\n"
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("profile = %q, %v; want %q", got, err, want)
	}
}

// buildTitled builds the entry for one item titled title (ref op://Work/a/credential).
func buildTitled(t *testing.T, title string, existing []profileEntry) (entries []profileEntry, stderr string) {
	t.Helper()
	items := []itemSummary{{ID: "a", Title: title, Category: "LOGIN"}}
	opItemListStub(t, items)
	var errOut strings.Builder
	e, _ := buildProfileEntries(workVault, items, []string{"a"}, existing, &errOut)
	return e, errOut.String()
}

// A title whose derived name opload never exports gets an OP_ prefix, with a
// note that names the title and the new name.
func TestBuildProfileEntries_DeniedTitleGetsOPPrefix(t *testing.T) {
	cases := []struct{ title, want string }{
		{"Path", "OP_PATH"},
		{"Opload Profile", "OP_OPLOAD_PROFILE"},
	}
	for _, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			e, w := buildTitled(t, tc.title, nil)
			if fmt.Sprint(e) != "[{"+tc.want+" op://Work/a/credential}]" {
				t.Errorf("entries = %v, want %s", e, tc.want)
			}
			if !strings.Contains(w, `"`+tc.title+`"`) || !strings.Contains(w, "never exports") || !strings.Contains(w, tc.want) {
				t.Errorf("stderr = %q, want a note naming the title and %s", w, tc.want)
			}
			if n := strings.Count(w, "\n"); n != 1 {
				t.Errorf("stderr has %d lines, want 1: %q", n, w)
			}
		})
	}
}

func TestBuildProfileEntries_DeniedTitleDedupAppliesToPrefixedName(t *testing.T) {
	e, _ := buildTitled(t, "Path", []profileEntry{{"OP_PATH", "op://Work/other/credential"}})
	if fmt.Sprint(e) != "[{OP_PATH_2 op://Work/a/credential}]" {
		t.Errorf("entries = %v, want OP_PATH_2", e)
	}
}

// A hand-written entry that already holds the ref keeps its name, even when
// that name is denied: init renames only names it derives itself.
func TestBuildProfileEntries_ExistingDeniedNameNotRenamed(t *testing.T) {
	e, w := buildTitled(t, "Path", []profileEntry{{"PATH", "op://Work/a/credential"}})
	if fmt.Sprint(e) != "[{PATH op://Work/a/credential}]" {
		t.Errorf("entries = %v, want PATH kept", e)
	}
	if w != "" {
		t.Errorf("unexpected stderr %q", w)
	}
}

func TestBuildProfileEntries_OrdinaryTitleNoRenameNote(t *testing.T) {
	e, w := buildTitled(t, "Jira PAT", nil)
	if fmt.Sprint(e) != "[{JIRA_PAT op://Work/a/credential}]" || w != "" {
		t.Errorf("entries = %v, stderr = %q", e, w)
	}
}

// The note names the entry that is finally written, after de-duplication.
func TestBuildProfileEntries_DeniedTitleNoteNamesFinalName(t *testing.T) {
	e, w := buildTitled(t, "Path", []profileEntry{{"OP_PATH", "op://Work/other/credential"}})
	if fmt.Sprint(e) != "[{OP_PATH_2 op://Work/a/credential}]" {
		t.Fatalf("entries = %v", e)
	}
	if !strings.Contains(w, "OP_PATH_2") || strings.Count(w, "\n") != 1 {
		t.Errorf("stderr = %q, want one note naming OP_PATH_2", w)
	}
}

// De-duplication must not turn an allowed base into a denied name.
func TestBuildProfileEntries_DedupNeverYieldsDeniedName(t *testing.T) {
	cases := []struct{ title, taken, want string }{
		{"LD", "LD", "OP_LD"},
		{"Opload", "OPLOAD", "OP_OPLOAD"},
		{"LC", "LC", "OP_LC"},
	}
	for _, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			e, w := buildTitled(t, tc.title, []profileEntry{{tc.taken, "op://Work/other/credential"}})
			if fmt.Sprint(e) != "[{"+tc.want+" op://Work/a/credential}]" {
				t.Errorf("entries = %v, want %s", e, tc.want)
			}
			if !strings.Contains(w, tc.want) || !strings.Contains(w, "never exports") || strings.Count(w, "\n") != 1 {
				t.Errorf("stderr = %q, want one note naming %s", w, tc.want)
			}
		})
	}
}

// Two new items with the same denied-after-dedup title get OP_ names with the
// usual suffix.
func TestBuildProfileEntries_RepeatedDeniedDedupGetsPrefixedSuffix(t *testing.T) {
	items := []itemSummary{{ID: "a", Title: "LD", Category: "LOGIN"}, {ID: "b", Title: "LD", Category: "LOGIN"}}
	opItemListStub(t, items)
	e, _ := buildProfileEntries(workVault, items, []string{"a", "b"}, []profileEntry{{"LD", "op://Work/other/credential"}}, io.Discard)
	if fmt.Sprint(e) != "[{OP_LD op://Work/a/credential} {OP_LD_2 op://Work/b/credential}]" {
		t.Errorf("entries = %v", e)
	}
}

func TestBuildProfileEntries_NewNameNeverDenied(t *testing.T) {
	titles := []string{"Path", "LD", "Ld Audit", "Opload", "Opload Profile", "LC", "Histfile", "PS0", "Rprompt", "Jira PAT"}
	for _, title := range titles {
		base := sanitizeEnvName(title)
		for _, existing := range [][]profileEntry{
			nil,
			{{base, "op://Work/x/credential"}},
			{{base, "op://Work/x/credential"}, {base + "_2", "op://Work/y/credential"}},
			{{"OP_" + base, "op://Work/x/credential"}},
		} {
			e, _ := buildTitled(t, title, existing)
			if len(e) != 1 || deniedEnvName(e[0].Name) {
				t.Errorf("title %q with %d existing: entries = %v", title, len(existing), e)
			}
		}
	}
}

// A long title gives a name that `add` and `rename` take too, also when it has to
// be told from others.
func TestBuildProfileEntries_LongTitle(t *testing.T) {
	for _, title := range []string{strings.Repeat("Token ", 60), "LD " + strings.Repeat("x", 300)} {
		first, _ := buildTitled(t, title, nil)
		second, _ := buildTitled(t, title, []profileEntry{{first[0].Name, "op://Work/x/credential"}})
		for _, e := range append(first, second...) {
			if checkEntryName(agentRequest{Name: e.Name}) != "" || strings.HasSuffix(e.Name, "_") {
				t.Errorf("%d characters: %s", len(e.Name), e.Name)
			}
		}
		if first[0].Name == second[0].Name {
			t.Errorf("the name %s is given twice", first[0].Name)
		}
	}
}

// Another writer adds JIRA_PAT for another item after init chose that name: init
// must not repoint it.
func TestRunInit_EntryAddedWhileChoosingIsKept(t *testing.T) {
	writeTestProfile(t, "KEEP=op://Work/k/credential")
	path := os.Getenv("OPLOAD_PROFILE")
	const added = "JIRA_PAT=op://Work/other/credential\n"
	var before []byte
	stubInit(t, "Work", func(args ...string) ([]byte, error) {
		if args[1] == "list" {
			return []byte(`[{"id":"id1","title":"Jira PAT","category":"API_CREDENTIAL"}]`), nil
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := f.WriteString(added); err != nil {
			return nil, err
		}
		if before, err = os.ReadFile(path); err != nil {
			return nil, err
		}
		return opItemJSON(t, "id1", "Jira PAT", "credential", "x"), nil
	})
	var errOut strings.Builder
	err := runInit([]string{"--vault", "Work", "--items", "id1"}, io.Discard, &errOut)
	if err == nil {
		t.Error("init succeeded")
	} else {
		for _, want := range []string{"JIRA_PAT", "changed while you were choosing", "nothing was written", "`opload init` again"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %q in it", err, want)
			}
		}
	}
	if strings.Contains(errOut.String(), "wrote ") {
		t.Errorf("stderr claims a write: %q", errOut.String())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), added) || string(got) != string(before) {
		t.Errorf("profile = %q, want %q", got, before)
	}
}

// One reference under two names is legal: init updates the first, every time.
func TestRunInit_ReferenceUnderTwoNames(t *testing.T) {
	writeTestProfile(t, "FIRST='op://Work/c/credential'", "SECOND='op://Work/c/credential'")
	path := os.Getenv("OPLOAD_PROFILE")
	opItemListStub(t, []itemSummary{{ID: "c", Title: "Foo", Category: "LOGIN"}})
	for run := 1; run <= 2; run++ {
		var errOut strings.Builder
		if err := runInit([]string{"--vault", "Work", "--items", "c"}, io.Discard, &errOut); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if !strings.Contains(errOut.String(), "0 added, 1 updated") {
			t.Errorf("run %d: stderr = %q", run, errOut.String())
		}
		// Only the rewritten line loses its quotes.
		want := "FIRST=op://Work/c/credential\nSECOND='op://Work/c/credential'\n"
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("run %d: profile = %q, %v; want %q", run, got, err, want)
		}
	}
}

// Reading such a field gives the seed of all codes; `add` refuses it too.
func TestBuildProfileEntries_OneTimePasswordSeedSkipped(t *testing.T) {
	for _, value := range []string{"otpauth://totp/x?secret=LEAK-MARKER", " OTPAuth://totp/x?secret=LEAK-MARKER"} {
		stubInit(t, "Work", func(...string) ([]byte, error) { return opItemJSON(t, "i1", "ACME", "secret", value), nil })
		var warnings strings.Builder
		entries, _ := buildProfileEntries(workVault, []itemSummary{{ID: "i1", Title: "ACME", Category: "LOGIN"}}, []string{"i1"}, nil, &warnings)
		if len(entries) != 0 {
			t.Errorf("entries = %v, want none", entries)
		}
		if w := warnings.String(); !strings.Contains(w, `"ACME"`) || !strings.Contains(w, "one-time password") || strings.Contains(w, "LEAK-MARKER") {
			t.Errorf("warnings = %q", w)
		}
	}
}

// init derives no name that `add` refuses.
func TestBuildProfileEntries_SteeringTitleGetsOPPrefix(t *testing.T) {
	for title, want := range map[string]string{
		"Git SSH Command": "OP_GIT_SSH_COMMAND", "HTTPS Proxy": "OP_HTTPS_PROXY", "Pager": "OP_PAGER",
		"no proxy": "OP_NO_PROXY", "SSL Cert File": "OP_SSL_CERT_FILE",
		"OP Connect Token": "OP_OP_CONNECT_TOKEN", "op session work": "OP_OP_SESSION_WORK",
	} {
		e, w := buildTitled(t, title, nil)
		if fmt.Sprint(e) != "[{"+want+" op://Work/a/credential}]" {
			t.Errorf("%s: entries = %v, want %s", title, e, want)
		}
		if !strings.Contains(w, want) || strings.Count(w, "\n") != 1 {
			t.Errorf("%s: stderr = %q, want one note", title, w)
		}
	}
}

// The profile is the user's: a name written by hand stays in use.
func TestSteeringNames_ExistingEntriesKeepWorking(t *testing.T) {
	entries := []profileEntry{{"GIT_SSH_COMMAND", "op://Work/a/f"}, {"HTTPS_PROXY", "op://Work/b/f"}}
	var out, errOut strings.Builder
	if err := emitEnvStubs(&out, &errOut, entries); err != nil {
		t.Fatal(err)
	}
	if err := printExports(&out, &errOut, []exportPair{{Name: "GIT_SSH_COMMAND", Value: "v"}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"git_ssh_command()", "https_proxy()", "export GIT_SSH_COMMAND='v'"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %s in the output", want)
		}
	}
	if strings.Contains(errOut.String(), "skipping") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// Without an account init asks for one, writes it to agent.env and goes on with
// a new agent.
func TestRunInit_AsksForTheAccount(t *testing.T) {
	writeTestProfile(t, "KEEP=op://Work/k/credential")
	checkAgentSettings(t, "")
	stubAgentDown(t)
	connects := 0
	op := script(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "vault" {
			return []byte(`[{"id":"v1","name":"Work"}]`), nil
		}
		return []byte(`[]`), nil
	}).fake()
	op.connectFn = func(context.Context) error {
		connects++
		if connects == 1 {
			return errNoAccount
		}
		return nil
	}
	stubOnePassword(t, op)
	srv := newAgentServer(context.Background(), io.Discard)
	agents := 1
	dialAgent = func() (net.Conn, error) { // restored by stubAgentDown
		if srv.stopping.Load() {
			srv = newAgentServer(context.Background(), io.Discard)
			agents++
		}
		c1, c2 := net.Pipe()
		go srv.handleConn(c2)
		return c1, nil
	}

	var errOut strings.Builder
	vaults, err := initVaults(bufio.NewReader(strings.NewReader("my team\n")), &errOut, true)
	if err != nil || len(vaults) != 1 || agents != 2 {
		t.Fatalf("vaults %v, %v, %d agents", vaults, err, agents)
	}
	if !strings.Contains(errOut.String(), "1Password account") {
		t.Errorf("stderr = %q", errOut.String())
	}
	path, err := settingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := storedSetting(path, keyAccount); err != nil || got != "my team" {
		t.Errorf("stored %q, %v", got, err)
	}
	// with nobody to ask it says what to do
	connects = 0
	if _, err := initVaults(bufio.NewReader(strings.NewReader("")), io.Discard, false); err == nil ||
		!strings.Contains(err.Error(), keyAccount) {
		t.Errorf("err = %v", err)
	}
}

// Two vaults of one name: only the ID says which, on the command line, in the
// picker and in the reference that is written.
func TestVaultsOfOneName(t *testing.T) {
	vaults := markShared([]vault{{ID: "v1", Name: "Work"}, {ID: "v2", Name: "work"}, {ID: "v3", Name: "Home"}})
	if !vaults[0].Shared || !vaults[1].Shared || vaults[2].Shared {
		t.Fatalf("vaults = %+v", vaults)
	}
	if got, err := findVault(vaults, "v2"); err != nil || got.ID != "v2" {
		t.Errorf("by ID: %+v, %v", got, err)
	}
	if got, err := findVault(vaults, "home"); err != nil || got.ID != "v3" {
		t.Errorf("by its own name: %+v, %v", got, err)
	}
	if _, err := findVault(vaults, "Work"); err == nil || !strings.Contains(err.Error(), "v1, v2") {
		t.Errorf("by the shared name: %v", err)
	}
	if _, err := findVault(vaults, "ghost"); err == nil {
		t.Error("a vault that is not there was found")
	}
	picked, err := pickVaultPlain(vaults, bufio.NewReader(strings.NewReader("2\n")))
	if err != nil || picked != "v2" {
		t.Errorf("picked %q, %v", picked, err)
	}
	if got := vaultLabel(vaults[1]); got != "work (v2)" {
		t.Errorf("label = %q", got)
	}
	it := &item{ID: "itm", Fields: []itemField{{ID: "f", Label: "token", Type: fieldTypeConcealed}}}
	ref, err := secretRefFor(vaults[1], it, &it.Fields[0])
	if err != nil || ref != "op://v2/itm/token" {
		t.Errorf("ref = %q, %v", ref, err)
	}
	if refNamesField("op://Work/itm/token", vaults[1], it, &it.Fields[0]) {
		t.Error("the shared name counts as this vault")
	}
}

func TestRunInit_VaultByIDAmongNamesakes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	stubOp(t, func(args ...string) ([]byte, error) {
		switch {
		case args[0] == "vault":
			return []byte(`[{"id":"v1","name":"Work"},{"id":"v2","name":"Work"}]`), nil
		case args[1] == "list" && args[3] == "v2":
			return []byte(`[{"id":"id1","title":"Jira PAT","category":"API_CREDENTIAL"}]`), nil
		case args[1] == "get" && args[4] == "v2":
			return opItemJSON(t, "id1", "Jira PAT", "credential", "x"), nil
		}
		return nil, fmt.Errorf("the wrong vault: %v", args)
	})
	stubAgent(t, newAgentServer(context.Background(), io.Discard))
	if err := runInit([]string{"--vault", "v2", "--items", "id1"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "op://v2/id1/credential") {
		t.Errorf("profile = %q, %v", data, err)
	}
}

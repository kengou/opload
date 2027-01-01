package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// refNamesFieldItem has a plain login, a unique field in a section and three
// fields that share the label "password".
const refNamesFieldItem = `{"id":"itm","title":"T","fields":[
	{"id":"u","label":"username"},
	{"id":"f0","label":"password"},
	{"id":"f1","label":"Password","section":{"id":"s1","label":"Backup"}},
	{"id":"f2","label":"password","section":{"id":"s2","label":"API"}},
	{"id":"f3","label":"tok","section":{"id":"s1","label":"Backup"}},
	{"id":"f4","label":"a/b","section":{"id":"s3","label":"x/y"}},
	{"id":"f5","label":"dup","section":{"id":"s1","label":"Backup"}},
	{"id":"f6","label":"dup","section":{"id":"s1","label":"Backup"}}]}`

func secretRefParse(t *testing.T, data string) *item {
	t.Helper()
	var it item
	if err := json.Unmarshal([]byte(data), &it); err != nil {
		t.Fatal(err)
	}
	return &it
}

func secretRefField(t *testing.T, it *item, id string) *itemField {
	t.Helper()
	for i := range it.Fields {
		if it.Fields[i].ID == id {
			return &it.Fields[i]
		}
	}
	t.Fatalf("no field %q", id)
	return nil
}

func TestSecretRefFor(t *testing.T) {
	work := vault{ID: "v1", Name: "Work"}
	cases := []struct {
		name  string
		v     vault
		field string
		want  string
	}{
		{"label", work, "u", "op://Work/itm/username"},
		{"shared label uses the field id", work, "f0", "op://Work/itm/f0"},
		{"shared label in a section", work, "f1", "op://Work/itm/Backup/f1"},
		{"label in a section", work, "f3", "op://Work/itm/Backup/tok"},
		{"unusable names use ids", work, "f4", "op://Work/itm/s3/f4"},
		{"unusable vault name", vault{ID: "v1", Name: "Team/Prod"}, "u", "op://v1/itm/username"},
		{"vault without a name", vault{ID: "v1"}, "u", "op://v1/itm/username"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := secretRefParse(t, refNamesFieldItem)
			f := secretRefField(t, it, tc.field)
			got, err := secretRefFor(tc.v, it, f)
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
			if !refNamesField(got, tc.v, it, f) {
				t.Errorf("refNamesField does not recognise %q", got)
			}
		})
	}
}

func TestSecretRefFor_ErrorNamesUnusablePart(t *testing.T) {
	cases := []struct {
		part, json string
		v          vault
	}{
		{"vault", `{"id":"a","fields":[{"id":"f","label":"t"}]}`, vault{Name: "a/b"}},
		{"item ID", `{"id":"a/b","fields":[{"id":"f","label":"t"}]}`, vault{Name: "W"}},
		{"section", `{"id":"a","fields":[{"id":"f","label":"t","section":{"id":"a/b","label":"?"}}]}`, vault{Name: "W"}},
		{"field", `{"id":"a","fields":[{"id":"x?attribute=otp","label":"a/b"}]}`, vault{Name: "W"}},
		{"field", `{"id":"a","fields":[{"id":"a/b","label":"t"},{"id":"g","label":"t"}]}`, vault{Name: "W"}},
	}
	for _, tc := range cases {
		it := secretRefParse(t, tc.json)
		ref, err := secretRefFor(tc.v, it, &it.Fields[0])
		if err == nil || ref != "" || !strings.Contains(err.Error(), "no usable "+tc.part+" ") {
			t.Errorf("%s: got %q, %v", tc.part, ref, err)
		}
	}
}

func TestRefNamesField(t *testing.T) {
	cases := []struct {
		name, ref, field string
		want             bool
	}{
		{"by labels", "op://Work/itm/Backup/tok", "f3", true},
		{"by ids", "op://v1/itm/s1/f3", "f3", true},
		{"case differs", "op://WORK/ITM/backup/TOK", "f3", true},
		{"older form without the section", "op://Work/itm/tok", "f3", true},
		{"older form by id", "op://Work/itm/f1", "f1", true},
		{"shared label told apart by the section", "op://Work/itm/Backup/password", "f1", true},
		{"same, asked for the other field", "op://Work/itm/Backup/password", "f2", false},
		{"shared label without a section", "op://Work/itm/password", "f0", false},
		{"shared label within one section", "op://Work/itm/Backup/dup", "f5", false},
		{"another field", "op://Work/itm/username", "f3", false},
		{"another vault", "op://Home/itm/Backup/tok", "f3", false},
		{"another item", "op://Work/other/Backup/tok", "f3", false},
		{"another section", "op://Work/itm/API/tok", "f3", false},
		{"section of a field that has none", "op://Work/itm/Backup/username", "u", false},
		{"query string", "op://Work/itm/Backup/tok?attribute=type", "f3", false},
		{"too many parts", "op://Work/itm/Backup/tok/x", "f3", false},
		{"too few parts", "op://Work/itm", "f3", false},
		{"no scheme", "Work/itm/Backup/tok", "f3", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := secretRefParse(t, refNamesFieldItem)
			if got := refNamesField(tc.ref, vault{ID: "v1", Name: "Work"}, it, secretRefField(t, it, tc.field)); got != tc.want {
				t.Errorf("refNamesField(%q) = %v, want %v", tc.ref, got, tc.want)
			}
		})
	}
}

// Data op left empty must not match an empty part of a reference.
func TestRefNamesField_EmptyPartsNeverMatch(t *testing.T) {
	it := secretRefParse(t, `{"id":"","fields":[{"id":"","label":"","section":{"id":"","label":""}}]}`)
	for _, ref := range []string{"op:////", "op://///", "op://W//x"} {
		if refNamesField(ref, vault{Name: "W"}, it, &it.Fields[0]) || refNamesField(ref, vault{}, it, &it.Fields[0]) {
			t.Errorf("%q matched", ref)
		}
	}
}

// "?" starts a query string even when a label contains the same text.
func TestRefNamesField_QueryStringNeverPartOfLabel(t *testing.T) {
	it := secretRefParse(t, `{"id":"itm","fields":[{"id":"f","label":"tok?x"}]}`)
	v := vault{ID: "v1", Name: "Work"}
	if refNamesField("op://Work/itm/tok?x", v, it, &it.Fields[0]) {
		t.Error("a reference with a query string was taken to name the field")
	}
	if !refNamesField("op://Work/itm/f", v, it, &it.Fields[0]) {
		t.Error("the field's ID does not name it")
	}
}

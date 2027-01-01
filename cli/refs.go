// refs.go — building the secret reference of an item's field, and telling
// whether an existing reference means that field.
package main

import (
	"fmt"
	"strings"
)

// secretRefFor returns op://vault/item-ID/[section/]field for field f of it,
// which must point into it.Fields. Vault, section and field are written as
// their name when 1Password allows that in a reference and as their ID
// otherwise; a field whose label is shared within the item, and a vault whose name
// another vault has too, are always written as their ID. The error names the part that has no usable form.
func secretRefFor(v vault, it *item, f *itemField) (string, error) {
	type component struct{ kind, value string }
	comps := []component{
		{"vault", refComponent(v.refName(), v.ID)},
		{"item ID", it.ID},
	}
	if f.Section != nil && f.Section.ID != "" {
		comps = append(comps, component{"section", refComponent(f.Section.Label, f.Section.ID)})
	}
	field := refComponent(f.Label, f.ID)
	if fieldKeyShared(it, f) {
		field = f.ID
	}
	comps = append(comps, component{"field", field})

	parts := make([]string, len(comps))
	for i, c := range comps {
		if !usableRefComponent(c.value) {
			return "", fmt.Errorf("no usable %s for a reference (names and IDs may use only letters, digits, - _ . and spaces)", c.kind)
		}
		parts[i] = c.value
	}
	ref := "op://" + strings.Join(parts, "/")
	if err := validateSecretRef(ref); err != nil {
		return "", err
	}
	return ref, nil
}

// refNamesField reports whether ref means field f of it (f must point into
// it.Fields) in vault v, whichever mix of names and IDs it is written with. A
// reference without a section, as earlier versions wrote them, is compared with
// every field of the item. One that fits several fields means none of them: it
// may point at another one on purpose.
func refNamesField(ref string, v vault, it *item, f *itemField) bool {
	path, ok := strings.CutPrefix(ref, "op://")
	if !ok || strings.Contains(path, "?") {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) != 3 && len(parts) != 4 {
		return false
	}
	if !refPartIs(parts[0], v.refName(), v.ID) || !refPartIs(parts[1], it.ID) {
		return false
	}
	var match *itemField
	for i := range it.Fields {
		g := &it.Fields[i]
		if !refPartIs(parts[len(parts)-1], g.Label, g.ID) {
			continue
		}
		if len(parts) == 4 && (g.Section == nil || !refPartIs(parts[2], g.Section.Label, g.Section.ID)) {
			continue
		}
		if match != nil {
			return false
		}
		match = g
	}
	return match == f
}

// refPartIs reports whether part is one of the names, compared the way
// 1Password does: without regard to case. An empty part matches nothing.
func refPartIs(part string, names ...string) bool {
	for _, n := range names {
		if part != "" && strings.EqualFold(part, n) {
			return true
		}
	}
	return false
}

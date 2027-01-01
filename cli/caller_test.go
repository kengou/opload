package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanLabel(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "release.sh", "release.sh"},
		{"non-ASCII letters stay", "Dávid's töol 日本", "Dávid's töol 日本"},
		{"C0, DEL and C1", "a\x1b[31m\t\n\x7f\u0085b", "a?[31m????b"},
		{"zero width", "a\u200b\u200f\u2060\u206f\ufeffb", "a?????b"},
		{"separators and bidi", "a\u2028\u202a\u202eb", "a???b"},
		{"soft hyphen and Arabic letter mark", "a\u00adb\u061cc", "a?b?c"},
		{"neighbours of the ranges stay", "\u2010\u2027\u202f\u2070", "\u2010\u2027\u202f\u2070"},
		{"invalid UTF-8", "a\xffb\ufffd", "a?b?"},
	} {
		if got := cleanLabel(tc.in); got != tc.want {
			t.Errorf("%s: cleanLabel(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestCleanLabelCutsTo64Characters(t *testing.T) {
	got := cleanLabel("\x1b\u202e" + strings.Repeat("é", 100))
	if n := utf8.RuneCountInString(got); n != 64 {
		t.Errorf("length = %d characters, want 64", n)
	}
	if strings.ContainsAny(got, "\x1b\u202e") {
		t.Errorf("control characters survived: %q", got)
	}
	if want := "??" + strings.Repeat("é", 62); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// No character that shows nothing may leave a name that reads like another one.
func TestCleanLabelShowsInvisibleCharacters(t *testing.T) {
	for _, r := range []rune{
		0x034f, 0x0600, 0x115f, 0x1160, 0x17b4, 0x180b, 0x180e, 0x180f, 0x2065, 0x2800, 0x3164, 0xfe00, 0xfe0f,
		0xffa0, 0xfff9, 0x1d173, 0xe0001, 0xe0020, 0xe007f, 0xe0100, 0xe01ef,
	} {
		if got := cleanLabel("you" + string(r)); got != "you?" {
			t.Errorf("U+%04X: %q, want you?", r, got)
		}
	}
	const visible = "Zoë 日本 ไทย हिन्दी 🔑"
	if got := cleanLabel(visible); got != visible {
		t.Errorf("visible text changed: %q", got)
	}
}

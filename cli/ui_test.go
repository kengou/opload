package main

import (
	"bufio"
	"strings"
	"testing"
)

func TestTermWidth(t *testing.T) {
	t.Run("COLUMNS override", func(t *testing.T) {
		t.Setenv("COLUMNS", "120")
		if got := termWidth(); got != 120 {
			t.Errorf("got %d, want 120", got)
		}
	})
	t.Run("invalid COLUMNS falls back to a positive width", func(t *testing.T) {
		for _, v := range []string{"abc", "-5", "0"} {
			t.Setenv("COLUMNS", v)
			if got := termWidth(); got <= 0 {
				t.Errorf("COLUMNS=%q: got %d, want > 0", v, got)
			}
		}
	})
}

// Ctrl-D at the plain prompts must cancel like empty input rather than
// surfacing a raw EOF error (the reader returns io.EOF with no data).
func TestPickVaultPlain_EOFCancels(t *testing.T) {
	vaults := []vault{{ID: "v1", Name: "Work"}, {ID: "v2", Name: "Personal"}}

	t.Run("EOF with no input cancels", func(t *testing.T) {
		r := bufio.NewReader(strings.NewReader(""))
		got, err := pickVaultPlain(vaults, r)
		if err != nil {
			t.Fatalf("EOF should cancel, not error: %v", err)
		}
		if got != "" {
			t.Errorf("got %q, want empty (cancelled)", got)
		}
	})

	t.Run("partial line before EOF is honored", func(t *testing.T) {
		r := bufio.NewReader(strings.NewReader("2")) // no trailing newline
		got, err := pickVaultPlain(vaults, r)
		if err != nil {
			t.Fatal(err)
		}
		if got != "v2" {
			t.Errorf("got %q, want %q", got, "v2")
		}
	})
}

func TestPickItemsPlain_EOFCancels(t *testing.T) {
	items := []itemSummary{
		{ID: "id1", Title: "Alpha"},
		{ID: "id2", Title: "Beta"},
	}

	t.Run("EOF with no input cancels", func(t *testing.T) {
		r := bufio.NewReader(strings.NewReader(""))
		got, err := pickItemsPlain("Work", items, r)
		if err != nil {
			t.Fatalf("EOF should cancel, not error: %v", err)
		}
		if got != nil {
			t.Errorf("got %v, want nil (cancelled)", got)
		}
	})

	t.Run("partial line before EOF is honored", func(t *testing.T) {
		r := bufio.NewReader(strings.NewReader("1")) // no trailing newline
		got, err := pickItemsPlain("Work", items, r)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0] != "id1" {
			t.Errorf("got %v, want [id1]", got)
		}
	})
}

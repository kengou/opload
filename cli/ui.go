// ui.go — interactive selection and terminal display: the huh TUI pickers,
// the accessible plain-mode numbered prompts, and label/width helpers.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/mattn/go-runewidth"
	"golang.org/x/term"
)

// truncateLabel elides a label to fit width (in terminal columns), with a
// trailing "..." indicator. Uses display-width-aware truncation to handle CJK
// and multi-byte characters correctly. The indicator is ASCII (not the U+2026
// ellipsis) so it renders and is announced consistently on limited terminals,
// braille displays, and screen readers, which also read the --plain output.
func truncateLabel(s string, width int) string {
	if width <= 0 || runewidth.StringWidth(s) <= width {
		return s
	}
	const ellipsis = "..."
	if width <= len(ellipsis) {
		return runewidth.Truncate(s, width, ".")
	}
	return runewidth.Truncate(s, width, ellipsis)
}

func termWidth() int {
	if cols := os.Getenv("COLUMNS"); cols != "" {
		if n, err := strconv.Atoi(cols); err == nil && n > 0 {
			return n
		}
	}
	for _, fd := range []uintptr{os.Stderr.Fd(), os.Stdout.Fd(), os.Stdin.Fd()} {
		if w, _, err := term.GetSize(int(fd)); err == nil && w > 0 {
			return w
		}
	}
	return 80
}

// formatItemLabel builds a display label from an item title and category,
// truncating to maxWidth if positive and > 10.
func formatItemLabel(title, category string, maxWidth int) string {
	label := title
	if category != "" {
		label = fmt.Sprintf("%s  [%s]", title, strings.ToLower(category))
	}
	if maxWidth > 10 {
		label = truncateLabel(label, maxWidth)
	}
	return label
}

func buildItemOptions(items []itemSummary, width int) []huh.Option[string] {
	const reserveForUI = 8 // "[x] " marker + padding
	maxLabel := width - reserveForUI
	opts := make([]huh.Option[string], 0, len(items))
	for _, it := range items {
		opts = append(opts, huh.NewOption(formatItemLabel(it.Title, it.Category, maxLabel), it.ID))
	}
	return opts
}

// vaultLabel is the vault's name, with its ID when another one has the name too.
func vaultLabel(v vault) string {
	if v.Shared {
		return fmt.Sprintf("%s (%s)", v.Name, v.ID)
	}
	return v.Name
}

// pickVaultTUI returns the ID of the vault that was picked, as pickVaultPlain does.
func pickVaultTUI(vaults []vault) (string, error) {
	if len(vaults) == 0 {
		return "", errors.New("no vaults available")
	}
	opts := make([]huh.Option[string], 0, len(vaults))
	for _, v := range vaults {
		opts = append(opts, huh.NewOption(vaultLabel(v), v.ID))
	}
	var selected string
	form := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Pick a 1Password vault").
			Description("Up/Down: move | /: filter | Enter: select | Ctrl-C: cancel").
			Options(opts...).
			Value(&selected),
	))
	if err := form.Run(); err != nil {
		return "", err
	}
	return selected, nil
}

func pickItemsTUI(vaultName string, items []itemSummary) ([]string, error) {
	opts := buildItemOptions(items, termWidth())
	var selected []string
	form := huh.NewForm(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title(fmt.Sprintf("Secrets in %q", vaultName)).
			Description("Up/Down: move | Space: toggle | /: filter | Ctrl-A: all | Enter: confirm | Ctrl-C: cancel").
			Options(opts...).
			Filterable(true).
			Value(&selected),
	))
	if err := form.Run(); err != nil {
		return nil, err
	}
	return selected, nil
}

func pickVaultPlain(vaults []vault, in *bufio.Reader) (string, error) {
	if len(vaults) == 0 {
		return "", errors.New("no vaults available")
	}
	for i, v := range vaults {
		fmt.Fprintf(os.Stderr, "%3d) %s\n", i+1, vaultLabel(v))
	}
	fmt.Fprintf(os.Stderr, "Pick a vault (1-%d, or empty to cancel): ", len(vaults))
	line, err := in.ReadString('\n')
	// Ctrl-D (EOF) cancels like empty input instead of surfacing a raw "EOF"
	// error; a partial line before EOF is still honored as a choice.
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", nil
	}
	n, err := strconv.Atoi(line)
	if err != nil || n < 1 || n > len(vaults) {
		return "", fmt.Errorf("invalid choice %q: enter a number from 1 to %d", line, len(vaults))
	}
	return vaults[n-1].ID, nil
}

func pickItemsPlain(vaultName string, items []itemSummary, in *bufio.Reader) ([]string, error) {
	reserveForUI := len(strconv.Itoa(len(items))) + 5
	maxLabel := termWidth() - reserveForUI
	fmt.Fprintf(os.Stderr, "Items in %q:\n", vaultName)
	for i, it := range items {
		fmt.Fprintf(os.Stderr, "%3d) %s\n", i+1, formatItemLabel(it.Title, it.Category, maxLabel))
	}
	fmt.Fprintf(os.Stderr, "Pick items (1-%d), comma/space separated, 'all', or empty to cancel: ", len(items))
	line, err := in.ReadString('\n')
	// Ctrl-D (EOF) cancels like empty input instead of surfacing a raw "EOF"
	// error; a partial line before EOF is still honored as a choice.
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, nil
	}
	if strings.EqualFold(line, "all") {
		ids := make([]string, len(items))
		for i, it := range items {
			ids[i] = it.ID
		}
		return ids, nil
	}
	parts := strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' })
	ids := make([]string, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > len(items) {
			return nil, fmt.Errorf("invalid choice %q: enter a number from 1 to %d", p, len(items))
		}
		ids = append(ids, items[n-1].ID)
	}
	return ids, nil
}

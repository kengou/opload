// e2e_test.go — opload from the outside, as the menu bar app and a shell use it:
// from the account setting to the value in a shell.
//
// Without OPLOAD_TEST_BIN, OPLOAD_TEST_ACCOUNT and OPLOAD_TEST_VAULT, the opload
// under test is this test binary with a simulated 1Password. With them it is a
// real opload with the real 1Password, which e2e-remote.sh runs on another Mac.
//
// The tests read secrets of one vault only. They ask for no value before they
// have seen that the vault holds the test items and nothing else, and they fail
// when the audit log names another vault. The list of vaults, which finding that
// one needs, is not printed.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/1password/onepassword-sdk-go"
	"golang.org/x/text/unicode/norm"
)

type e2eItem struct{ title, password, name string }

// e2eItems are the Login items of the test vault. docs/development.md lists them too. The
// second one has what a shell could trip over.
var e2eItems = []e2eItem{
	{"E2E plain", "dummy-plain-value", "E2E_PLAIN"},
	{"E2E special", `dummy $HOME 'one' "two" \three äö€`, "E2E_SPECIAL"},
}

// Entries written into the profile by hand.
const (
	e2eByName  = "E2E_BY_NAME" // names vault and item instead of their IDs
	e2eMissing = "E2E_MISSING" // an item the vault does not have
)

// e2eApprovalWait is for the person who approves the prompt.
const e2eApprovalWait = 5 * time.Minute

type e2e struct {
	bin, account, vault  string
	simulated            bool
	dir, runDir, profile string
	env                  []string
	vaultID              string
	itemIDs              map[string]string // by title
}

func TestE2E(t *testing.T) {
	e := newE2E(t)
	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"the account is saved", e.saveAccount},
		{"the agent starts", e.startAgent},
		{"the vault holds only the test items", e.checkVault},
		{"secrets are added", e.addSecrets},
		{"a changed profile waits for a yes", e.changeProfile},
		{"secrets load, a missing one fails alone", e.load},
		{"each value is right and comes from memory", e.readFromMemory},
		{"zsh gets the values", func(t *testing.T) { e.shell(t, "/bin/zsh", "-f") }},
		{"bash gets the values", func(t *testing.T) { e.shell(t, "/bin/bash", "--noprofile", "--norc") }},
		{"cleared values are gone and load again", e.clear},
		{"reload reads all again", func(t *testing.T) { e.opload(t, "reload") }},
		{"a wrong account is refused with a hint", e.wrongAccount},
		{"no value is on disk", e.noValueOnDisk},
		{"no other vault was read", e.noOtherVault},
	} {
		if !t.Run(step.name, step.run) {
			t.FailNow() // each step builds on the ones before
		}
	}
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	e := &e2e{
		bin: os.Getenv("OPLOAD_TEST_BIN"), account: os.Getenv("OPLOAD_TEST_ACCOUNT"), vault: os.Getenv("OPLOAD_TEST_VAULT"),
		itemIDs: map[string]string{},
	}
	switch unset := []bool{e.bin == "", e.account == "", e.vault == ""}; {
	case !slices.Contains(unset, false):
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		e.bin, e.account, e.vault, e.simulated = self, simulatedAccount, simulatedVault.Name, true
	case slices.Contains(unset, true):
		t.Fatal("set OPLOAD_TEST_BIN, OPLOAD_TEST_ACCOUNT and OPLOAD_TEST_VAULT, or none of them")
	}

	dir, err := os.MkdirTemp("/tmp", "ople") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	e.dir, e.runDir = dir, filepath.Join(dir, "rt")
	e.profile = filepath.Join(dir, "cfg", "opload", "profile.env")
	// Only what launchd may pass on, or the agent would not start through it.
	e.env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		keyRuntimeDir + "=" + e.runDir,
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "cfg"),
		"XDG_STATE_HOME=" + filepath.Join(dir, "state"),
	}
	for _, name := range []string{"HOME", "USER", "LOGNAME", envTmpDir} {
		e.env = append(e.env, name+"="+os.Getenv(name))
	}
	if e.simulated {
		e.env = append(e.env, "OPLOAD_TEST_HELPER="+e2eHelperMode)
	}
	t.Cleanup(func() {
		if t.Failed() {
			log, err := os.ReadFile(filepath.Join(e.runDir, agentLogName))
			t.Logf("agent log (%v):\n%s", err, log)
		}
		if err := e.command(e.bin, "agent", "stop").Run(); err != nil {
			t.Errorf("stop the agent: %v", err)
		}
		if !e.simulated {
			// Not through runLaunchctl, which is a stub in every test.
			err := runBounded("/bin/launchctl", "bootout", launchdDomain()+"/"+launchdJobLabel(e.runDir))
			if err != nil && !t.Failed() {
				t.Errorf("remove the launchd job: %v", err)
			}
		}
		os.RemoveAll(dir)
	})
	return e
}

func (e *e2e) command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = e.env
	return cmd
}

// opload runs the command and returns its output.
func (e *e2e) opload(t *testing.T, args ...string) string {
	t.Helper()
	var stderr bytes.Buffer
	cmd := e.command(e.bin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("opload %s: %v\n%s", args[0], err, stderr.String())
	}
	return string(out)
}

// ask sends one request to the agent as the app does. An answer that is a
// failure is returned like any other.
func (e *e2e) ask(t *testing.T, req agentRequest) *agentResponse {
	t.Helper()
	conn, err := net.Dial("unix", filepath.Join(e.runDir, agentSockName))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req.Profile = e.profile
	resp, err := exchange(conn, req, e2eApprovalWait)
	if err != nil {
		t.Fatalf("%s: %v", req.Op, err)
	}
	return resp
}

func (e *e2e) mustAsk(t *testing.T, req agentRequest) *agentResponse {
	t.Helper()
	resp := e.ask(t, req)
	if !resp.OK {
		t.Fatalf("%s: %s (%s)", req.Op, resp.Error, resp.ErrorCode)
	}
	return resp
}

// The app hands the name on with its accents split off, which 1Password does not
// recognise.
func (e *e2e) saveAccount(t *testing.T) {
	split := norm.NFD.String(e.account)
	if split == norm.NFC.String(e.account) {
		t.Log("the account name has no accent, so this run cannot show that one works")
	}
	e.opload(t, "config", "set", keyAccount, split)
}

func (e *e2e) startAgent(t *testing.T) {
	var res startResult
	if err := json.Unmarshal([]byte(e.opload(t, "agent", "start", "--detached")), &res); err != nil {
		t.Fatal(err)
	}
	// Started otherwise, 1Password asks for approval in another program's name.
	want := startMethodLaunchd
	if e.simulated {
		want = startMethodDirect
	}
	if !res.OK || res.Method != want {
		t.Fatalf("ok = %v, method = %q, want %q; %s", res.OK, res.Method, want, res.Error)
	}
}

func (e *e2e) checkVault(t *testing.T) {
	began := time.Now()
	vaults := *e.mustAsk(t, agentRequest{Op: agentOpVaults}).Vaults
	t.Logf("1Password answered the first request after %s", time.Since(began).Round(time.Millisecond))
	named := slices.DeleteFunc(slices.Clone(vaults), func(v vaultInfo) bool { return v.Name != e.vault })
	if len(named) != 1 {
		t.Fatalf("%d vaults are called %q, want 1", len(named), e.vault)
	}
	e.vaultID = named[0].ID

	strangers := 0
	for _, it := range *e.mustAsk(t, agentRequest{Op: agentOpItems, Vault: e.vaultID}).Items {
		known := slices.ContainsFunc(e2eItems, func(want e2eItem) bool { return want.title == it.Title })
		if !known || e.itemIDs[it.Title] != "" {
			strangers++
			continue
		}
		e.itemIDs[it.Title] = it.ID
	}
	if strangers > 0 || len(e.itemIDs) != len(e2eItems) {
		var want strings.Builder
		for _, it := range e2eItems {
			fmt.Fprintf(&want, "  Login %q with the password: %s\n", it.title, it.password)
		}
		t.Fatalf("the vault %q has %d of the %d test items and %d others; no secret was read. It must hold only these:\n%s",
			e.vault, len(e.itemIDs), len(e2eItems), strangers, want.String())
	}
}

func (e *e2e) addSecrets(t *testing.T) {
	for _, it := range e2eItems {
		id := e.itemIDs[it.title]
		resp := e.mustAsk(t, agentRequest{Op: agentOpFields, Vault: e.vaultID, Item: id})
		i := slices.IndexFunc(*resp.Fields, func(f fieldInfo) bool { return f.Suggested })
		if i < 0 || (*resp.Fields)[i].ID != "password" || resp.SuggestedName != it.name {
			t.Fatalf("%s: field %d of %d is suggested, as %s; want the password, as %s",
				it.title, i, len(*resp.Fields), resp.SuggestedName, it.name)
		}
		added := e.mustAsk(t, agentRequest{
			Op: agentOpAdd, Vault: e.vaultID, Item: id, Field: (*resp.Fields)[i].ID, Name: it.name,
		}).Added
		if added == nil || !*added {
			t.Fatalf("%s was not added", it.name)
		}
	}
}

// changeProfile adds entries to the file by hand. The agent has its list since it
// asked for the vaults, so it takes them in only when it is told to and the user
// confirms.
func (e *e2e) changeProfile(t *testing.T) {
	profile, err := os.ReadFile(e.profile)
	if err != nil {
		t.Fatal(err)
	}
	byHand := fmt.Sprintf("%s=op://%s/%s/password\n%s=op://%s/E2E missing/password\n",
		e2eByName, e.vault, e2eItems[0].title, e2eMissing, e.vault)
	if err := os.WriteFile(e.profile, append(profile, byHand...), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := loadProfileAt(e.profile)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(e2eItems)+2 {
		t.Fatalf("the profile has %d entries, want %d", len(entries), len(e2eItems)+2)
	}
	for _, entry := range entries {
		if !e.isTestVault(refVault(entry.Ref)) {
			t.Fatalf("%s names another vault", entry.Name)
		}
	}

	c := e.mustAsk(t, agentRequest{Op: agentOpStatus}).Status.ProfileChange
	if c == nil || !slices.Equal(c.Added, []string{e2eByName, e2eMissing}) {
		t.Fatalf("status says %v is changed", c)
	}
	if resp := e.ask(t, agentRequest{Op: agentOpGet, Name: e2eByName}); resp.OK || resp.ErrorCode != codeUnknownName {
		t.Fatalf("%s before the yes: ok = %v, code = %q", e2eByName, resp.OK, resp.ErrorCode)
	}
	e.mustAsk(t, agentRequest{Op: agentOpUseProfile})
}

func (e *e2e) isTestVault(vault string) bool { return refPartIs(vault, e.vault, e.vaultID) }

// values are the secrets of the profile, once the missing one is out of it.
func (e *e2e) values() map[string]string {
	values := map[string]string{e2eByName: e2eItems[0].password}
	for _, it := range e2eItems {
		values[it.name] = it.password
	}
	return values
}

func (e *e2e) load(t *testing.T) {
	e.mustAsk(t, agentRequest{Op: agentOpClear, Source: clearManual}) // what a read before loaded
	resp := e.ask(t, agentRequest{Op: agentOpWarm})
	if !resp.OK || resp.Warmed != len(e.values()) || resp.Failed != 1 {
		t.Fatalf("ok = %v, %d loaded, %d failed, want %d and 1; %s %v",
			resp.OK, resp.Warmed, resp.Failed, len(e.values()), resp.Error, resp.Errors)
	}
	want := refErrorTexts[onepassword.ResolveReferenceErrorTypeVariantItemNotFound]
	if got := resp.Errors[e2eMissing]; got != want {
		t.Errorf("the missing item: %q, want %q", got, want)
	}
	if removed := e.mustAsk(t, agentRequest{Op: agentOpRemove, Name: e2eMissing}).Removed; removed == nil || !*removed {
		t.Errorf("%s was not removed", e2eMissing)
	}
}

// checkValue does not print a value: with a changed item it need not be a dummy.
func checkValue(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: a wrong value of %d bytes, want one of %d", name, len(got), len(want))
	}
}

func (e *e2e) audit(t *testing.T, args ...string) []auditEntry {
	t.Helper()
	var rows []auditEntry
	for line := range strings.Lines(e.opload(t, append([]string{"audit", "--json"}, args...)...)) {
		var row auditEntry
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return rows
}

func (e *e2e) readFromMemory(t *testing.T) {
	for name, want := range e.values() {
		checkValue(t, name, e.opload(t, cmdGet, name), want)
	}
	if n := len(e.audit(t, "--mode", agentOpGet)); n != len(e.values()) {
		t.Errorf("the audit log has %d reads, want %d", n, len(e.values()))
	}
	if n := len(e.audit(t, "--mode", agentOpGet, "--uncached")); n != 0 {
		t.Errorf("1Password was asked for %d values that were loaded", n)
	}
}

// shell takes every value both ways: from its function and exported by
// opload-warm.
func (e *e2e) shell(t *testing.T, path string, flags ...string) {
	script := `eval "$("$0" env 2>/dev/null)"` + "\n"
	var names []string
	for _, it := range e2eItems {
		script += fmt.Sprintf("printf '%%s\\0' \"$(%s)\"\n", strings.ToLower(it.name))
		names = append(names, it.name+" from its function")
	}
	script += "opload-warm || exit 1\n"
	for _, it := range e2eItems {
		script += fmt.Sprintf("printf '%%s\\0' \"$%s\"\n", it.name)
		names = append(names, it.name+" exported")
	}
	var stderr bytes.Buffer
	cmd := e.command(path, append(flags, "-c", script, e.bin)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(got) != len(names) {
		t.Fatalf("%d values, want %d\n%s", len(got), len(names), stderr.String())
	}
	for i, name := range names {
		checkValue(t, name, got[i], e2eItems[i%len(e2eItems)].password)
	}
}

func (e *e2e) clear(t *testing.T) {
	if n := e.mustAsk(t, agentRequest{Op: agentOpClear, Source: clearManual}).Cleared; n == nil || *n != len(e.values()) {
		t.Errorf("cleared = %v, want %d", n, len(e.values()))
	}
	status := e.mustAsk(t, agentRequest{Op: agentOpStatus}).Status
	if status.CachedValues != 0 || slices.ContainsFunc(status.Entries, func(s entryStatus) bool { return s.Fresh }) {
		t.Errorf("%d values are left", status.CachedValues)
	}
	first := e2eItems[0]
	checkValue(t, first.name, e.opload(t, cmdGet, first.name), first.password)
	if n := len(e.audit(t, "--mode", agentOpGet, "--uncached")); n != 1 {
		t.Errorf("1Password was asked by %d reads, want 1", n)
	}
}

func (e *e2e) wrongAccount(t *testing.T) {
	e.opload(t, "agent", "stop")
	e.opload(t, "config", "set", keyAccount, "opload-e2e-no-such-account")
	e.startAgent(t)
	if resp := e.ask(t, agentRequest{Op: agentOpWarm}); resp.OK || !strings.Contains(resp.Error, errRefused.Error()) {
		t.Errorf("ok = %v, error = %q, want %q", resp.OK, resp.Error, errRefused)
	}
	e.opload(t, "agent", "stop")
}

func (e *e2e) noValueOnDisk(t *testing.T) {
	files, dir := 0, os.DirFS(e.dir)
	err := fs.WalkDir(dir, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		files++
		data, err := fs.ReadFile(dir, path)
		for _, it := range e2eItems {
			if bytes.Contains(data, []byte(it.password)) {
				t.Errorf("%s holds the value of %s", path, it.name)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 3 {
		t.Errorf("only %d files were looked at; settings, profile and audit log are missing", files)
	}
}

func (e *e2e) noOtherVault(t *testing.T) {
	rows := e.audit(t)
	if len(rows) == 0 {
		t.Fatal("the audit log is empty")
	}
	for _, row := range rows {
		if row.Vault != "" && !e.isTestVault(row.Vault) {
			t.Errorf("a %s of %s asked for another vault", row.Mode, row.Item)
		}
	}
}

// docs/development.md tells which items to create.
func TestE2E_DocsListTheItems(t *testing.T) {
	docs, err := os.ReadFile("../docs/development.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range e2eItems {
		if !bytes.Contains(docs, []byte("| `"+it.title+"` | `"+it.password+"` |")) {
			t.Errorf("docs/development.md does not list %s with its password", it.title)
		}
	}
}

// The simulated 1Password. Its second vault is there to be left alone.
const (
	e2eHelperMode    = "e2e-opload"
	simulatedAccount = "Tést Account"
)

var simulatedVault = vault{ID: "vlt1", Name: "Opload E2E"}

func init() {
	// The test binary as `opload` itself. The agent it starts inherits the mode.
	testHelperModes[e2eHelperMode] = func() int {
		onePasswordClient = simulatedOnePassword()
		main()
		return 0
	}
}

func simulatedOnePassword() *fakeOnePassword {
	itemID := func(i int) string { return fmt.Sprintf("itm%d", i) }
	fields := []itemField{{ID: "username", Label: "username", Type: "STRING"}, {ID: "password", Label: "password", Type: "CONCEALED"}}
	return &fakeOnePassword{
		connectFn: func(context.Context) error {
			if accountName(os.Getenv) != simulatedAccount {
				return sdkError(errors.New(sdkTextNoReason))
			}
			return nil
		},
		resolveFn: func(_ context.Context, refs []string) (map[string]secret, error) {
			got := make(map[string]secret, len(refs))
			for _, ref := range refs {
				got[ref] = secret{err: refError(onepassword.ResolveReferenceErrorTypeVariantItemNotFound)}
				parts := strings.Split(strings.TrimPrefix(ref, "op://"), "/")
				for i, it := range e2eItems {
					if refPartIs(parts[0], simulatedVault.ID, simulatedVault.Name) && refPartIs(parts[1], itemID(i), it.title) && parts[2] == "password" {
						got[ref] = secret{value: it.password}
					}
				}
			}
			return got, nil
		},
		vaultsFn: func(context.Context) ([]vault, error) {
			return []vault{{ID: "vlt2", Name: "Private"}, simulatedVault}, nil
		},
		itemsFn: func(_ context.Context, vaultID string) ([]itemSummary, error) {
			if vaultID != simulatedVault.ID {
				return nil, errNoFake
			}
			var items []itemSummary
			for i, it := range e2eItems {
				items = append(items, itemSummary{ID: itemID(i), Title: it.title, Category: "LOGIN", Vault: simulatedVault})
			}
			return items, nil
		},
		fieldsFn: func(_ context.Context, vaultID, id string) (*item, error) {
			for i, it := range e2eItems {
				if vaultID == simulatedVault.ID && id == itemID(i) {
					return &item{ID: id, Title: it.title, Category: "LOGIN", Vault: vault{ID: vaultID}, Fields: slices.Clone(fields)}, nil
				}
			}
			return nil, errNoFake
		},
	}
}

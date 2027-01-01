package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeOnePassword is 1Password in a test. A call whose function is unset fails,
// so that no test reaches anything it did not ask for.
type fakeOnePassword struct {
	connectFn func(ctx context.Context) error
	resolveFn func(ctx context.Context, refs []string) (map[string]secret, error)
	vaultsFn  func(ctx context.Context) ([]vault, error)
	itemsFn   func(ctx context.Context, vaultID string) ([]itemSummary, error)
	fieldsFn  func(ctx context.Context, vaultID, itemID string) (*item, error)
	dropFn    func()
}

var errNoFake = errors.New("test: no 1Password here")

func (f *fakeOnePassword) connect(ctx context.Context) error {
	if f.connectFn == nil {
		return nil
	}
	return f.connectFn(ctx)
}

func (f *fakeOnePassword) resolve(ctx context.Context, refs []string) (map[string]secret, error) {
	if f.resolveFn == nil {
		return nil, errNoFake
	}
	return f.resolveFn(ctx, refs)
}

func (f *fakeOnePassword) vaults(ctx context.Context) ([]vault, error) {
	if f.vaultsFn == nil {
		return nil, errNoFake
	}
	return f.vaultsFn(ctx)
}

func (f *fakeOnePassword) items(ctx context.Context, vaultID string) ([]itemSummary, error) {
	if f.itemsFn == nil {
		return nil, errNoFake
	}
	return f.itemsFn(ctx, vaultID)
}

func (f *fakeOnePassword) fields(ctx context.Context, vaultID, itemID string) (*item, error) {
	if f.fieldsFn == nil {
		return nil, errNoFake
	}
	return f.fieldsFn(ctx, vaultID, itemID)
}

func (f *fakeOnePassword) drop() {
	if f.dropFn != nil {
		f.dropFn()
	}
}

// stubOnePassword replaces 1Password. Tests using it must NOT use t.Parallel()
// (package-level var swap), and a call they block must be released before they
// end.
func stubOnePassword(t *testing.T, op onePassword) {
	t.Helper()
	old := onePasswordClient
	onePasswordClient = op
	t.Cleanup(func() { onePasswordClient = old })
}

// script answers a call described by words: "read REF" per reference of a
// resolve, "vault list", "item list --vault ID", "item get ID --vault ID". A
// list or an item is JSON, a value ends with a newline.
type script func(ctx context.Context, args ...string) ([]byte, error)

func stubOp(t *testing.T, fn func(args ...string) ([]byte, error)) {
	t.Helper()
	stubOpCtx(t, func(_ context.Context, args ...string) ([]byte, error) { return fn(args...) })
}

// stubOpCtx is stubOp for scripts that need the call's context.
func stubOpCtx(t *testing.T, fn script) {
	t.Helper()
	stubOnePassword(t, fn.fake())
}

// fake runs the script behind the interface. A failure that is about 1Password
// as a whole fails the whole resolve, any other only its reference.
func (run script) fake() *fakeOnePassword {
	decode := func(ctx context.Context, into any, args ...string) error {
		out, err := run(ctx, args...)
		if err != nil {
			return err
		}
		return json.Unmarshal(out, into)
	}
	return &fakeOnePassword{
		resolveFn: func(ctx context.Context, refs []string) (map[string]secret, error) {
			got := map[string]secret{}
			for _, ref := range refs {
				if ctx.Err() != nil {
					return nil, context.Cause(ctx)
				}
				out, err := run(ctx, "read", ref)
				switch {
				case err != nil && abortsBatch(err):
					return nil, err
				case err != nil:
					got[ref] = secret{err: err}
				default:
					got[ref] = secret{value: strings.TrimSuffix(string(out), "\n")}
				}
			}
			return got, nil
		},
		vaultsFn: func(ctx context.Context) ([]vault, error) {
			var v []vault
			err := decode(ctx, &v, "vault", "list")
			return v, err
		},
		itemsFn: func(ctx context.Context, vaultID string) ([]itemSummary, error) {
			var items []itemSummary
			err := decode(ctx, &items, "item", "list", "--vault", vaultID)
			return items, err
		},
		fieldsFn: func(ctx context.Context, vaultID, itemID string) (*item, error) {
			var got scriptedItem
			if err := decode(ctx, &got, "item", "get", itemID, "--vault", vaultID); err != nil {
				return nil, err
			}
			it := got.item()
			it.Vault.ID = cmp.Or(it.Vault.ID, vaultID)
			return it, nil
		},
	}
}

// scriptedItem is an item with its values, as a script gives it.
type scriptedItem struct {
	ID, Title, Category string
	Vault               vault
	Fields              []struct {
		ID, Label, Type, Value string
		Section                *itemSection
	}
}

func (s scriptedItem) item() *item {
	it := &item{ID: s.ID, Title: s.Title, Category: s.Category, Vault: vault{ID: s.Vault.ID}}
	for _, f := range s.Fields {
		if f.Section != nil && f.Section.ID == "" {
			f.Section = nil // as describeItem has it
		}
		it.Fields = append(it.Fields, itemField{ID: f.ID, Label: f.Label, Type: f.Type, Section: f.Section, Empty: f.Value == "", Seed: isOTPSeed(f.Value)})
	}
	return it
}

// waitForCall returns once no call to 1Password is out, an abandoned one that
// was released included.
func waitForCall(srv *agentServer) {
	srv.mu.Lock()
	call := srv.call
	srv.mu.Unlock()
	if call != nil {
		<-call.done
	}
}

// countResolves counts the calls that resolve references, however many each.
func countResolves(t *testing.T) *atomic.Int32 {
	t.Helper()
	calls := new(atomic.Int32)
	old, ok := onePasswordClient.(*fakeOnePassword)
	if !ok {
		t.Fatal("no fake to count")
	}
	counted := *old
	counted.resolveFn = func(ctx context.Context, refs []string) (map[string]secret, error) {
		calls.Add(1)
		return old.resolveFn(ctx, refs)
	}
	stubOnePassword(t, &counted)
	return calls
}

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// newTestServer returns an agentServer plus a profile on disk with the given
// entries. Audit output goes to a temp dir.
func newTestServer(t testing.TB, entries ...string) *agentServer {
	t.Helper()
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	path := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", path)
	if err := os.WriteFile(path, []byte(strings.Join(entries, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return newAgentServer(context.Background(), os.Stderr)
}

func TestAgentShutdownUnblocksUnreadReply(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.logOut = io.Discard
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv.ctx = ctx
	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleConn(server)
	}()
	if _, err := io.WriteString(client, "{\"op\":\"status\"}\n"); err != nil {
		t.Fatal(err)
	}
	// A pipe has no buffer. Reading one byte leaves the write blocked.
	var first [1]byte
	if _, err := client.Read(first[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("an unread reply held up shutdown")
	}
}

// stubOpReads records `op read` invocations and serves canned values.
func stubOpReads(t *testing.T, values map[string]string) *[]string {
	t.Helper()
	var calls []string
	stubOp(t, func(args ...string) ([]byte, error) {
		if len(args) != 2 || args[0] != "read" {
			return nil, fmt.Errorf("unexpected op args: %v", args)
		}
		calls = append(calls, args[1])
		v, ok := values[args[1]]
		if !ok {
			return nil, fmt.Errorf("no such ref %q", args[1])
		}
		return []byte(v + "\n"), nil
	})
	return &calls
}

func TestAgentGet_BatchWarmsWholeProfile(t *testing.T) {
	srv := newTestServer(t,
		"A=op://W/a/f",
		"B=op://W/b/f",
		"C=op://W/c/f",
	)
	calls := stubOpReads(t, map[string]string{
		"op://W/a/f": "val-a",
		"op://W/b/f": "val-b",
		"op://W/c/f": "val-c",
	})

	resp := srv.handle(agentRequest{Op: agentOpGet, Name: "B"})
	if !resp.OK || resp.Value != "val-b" {
		t.Fatalf("get B: %+v", resp)
	}
	// The single get fetched ALL profile entries (the whole point: one
	// approval covers the batch).
	if len(*calls) != 3 {
		t.Errorf("op read called %d times, want 3 (batch warm): %v", len(*calls), *calls)
	}

	// Second get: pure memory hit, no further op calls.
	resp = srv.handle(agentRequest{Op: agentOpGet, Name: "A"})
	if !resp.OK || resp.Value != "val-a" {
		t.Fatalf("get A: %+v", resp)
	}
	if len(*calls) != 3 {
		t.Errorf("cache hit still called op: %v", *calls)
	}
}

func TestAgentGet_TTLExpiryRefetches(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.ttl = time.Second
	calls := stubOpReads(t, map[string]string{"op://W/a/f": "v"})

	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	// Simulate age > TTL.
	srv.values["op://W/a/f"] = cachedValue{value: "v", fetchedAt: time.Now().Add(-2 * time.Second)}
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if len(*calls) != 2 {
		t.Errorf("op read called %d times, want 2 (expiry refetch)", len(*calls))
	}
}

func TestAgentGet_UnknownName(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	stubOpReads(t, nil)
	resp := srv.handle(agentRequest{Op: agentOpGet, Name: "NOPE"})
	if resp.OK || !strings.Contains(resp.Error, "not in the profile") {
		t.Errorf("resp = %+v", resp)
	}
}

func TestAgentGet_WantedFailsOthersSurvive(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	stubOpReads(t, map[string]string{"op://W/b/f": "val-b"}) // A's ref missing

	resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"})
	if resp.OK || !strings.Contains(resp.Error, "resolve A") {
		t.Errorf("get A should fail: %+v", resp)
	}
	// A's own read failed: one uncached get row carrying the error.
	aRows := getRows(auditRows(t), "A")
	if len(aRows) != 1 || aRows[0].Cached == nil || *aRows[0].Cached || aRows[0].Error == "" {
		t.Errorf("get A audit rows = %+v, want one cached=false with error", aRows)
	}
	// B was still warmed by the batch.
	respB := srv.handle(agentRequest{Op: agentOpGet, Name: "B"})
	if !respB.OK || respB.Value != "val-b" {
		t.Errorf("get B after failed A: %+v", respB)
	}
}

func TestAgentWarmRefreshExportStatus(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	calls := stubOpReads(t, map[string]string{"op://W/a/f": "va", "op://W/b/f": "vb"})

	resp := srv.handle(agentRequest{Op: agentOpWarm})
	if !resp.OK || resp.Warmed != 2 || resp.Failed != 0 {
		t.Fatalf("warm: %+v", resp)
	}
	second := srv.handle(agentRequest{Op: agentOpWarm})
	if !second.OK || second.Warmed != 0 {
		t.Fatalf("second warm should be a no-op: %+v", second)
	}
	if len(*calls) != 2 {
		t.Fatalf("op calls = %v", *calls)
	}

	resp = srv.handle(agentRequest{Op: agentOpExport})
	if !resp.OK || resp.Values["A"] != "va" || resp.Values["B"] != "vb" {
		t.Fatalf("export: %+v", resp)
	}
	if len(*calls) != 2 {
		t.Fatalf("export should be all hits, op calls = %v", *calls)
	}

	resp = srv.handle(agentRequest{Op: agentOpStatus})
	if !resp.OK || resp.Status == nil || len(resp.Status.Entries) != 2 {
		t.Fatalf("status: %+v", resp)
	}
	for _, e := range resp.Status.Entries {
		if !e.Fresh {
			t.Errorf("entry %s not fresh after warm", e.Name)
		}
	}

	// refresh rereads every entry even though both are fresh.
	resp = srv.handle(agentRequest{Op: agentOpRefresh})
	if !resp.OK || resp.Warmed != 2 || resp.Failed != 0 {
		t.Errorf("refresh = %+v, want 2 refreshed", resp)
	}
	if len(*calls) != 4 {
		t.Errorf("op calls after refresh = %v, want 4", *calls)
	}
}

func TestAgentUnknownOp(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	if resp := srv.handle(agentRequest{Op: "gimme"}); resp.OK || !strings.Contains(resp.Error, "unknown op") {
		t.Errorf("resp = %+v", resp)
	}
}

// keepEnv restores the environment as it is now when the test ends. The daemon
// changes the environment of its process, which here is the test's. Call it
// before the cleanup that ends the daemon is registered, so it runs after it.
func keepEnv(t *testing.T) {
	t.Helper()
	env := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range env {
			name, value, _ := strings.Cut(kv, "=")
			if err := os.Setenv(name, value); err != nil { //nolint:usetesting // t.Setenv cannot be used in a cleanup
				t.Errorf("restore %s: %v", name, err)
			}
		}
	})
}

// startTestDaemon runs the real daemon in a goroutine on a real socket in a
// fresh runtime dir, with a one-entry profile (TOKEN=op://W/t/f). daemonErr
// yields the daemon's exit error.
func startTestDaemon(t *testing.T) (sock string, daemonErr <-chan error) {
	t.Helper()
	keepEnv(t)
	for _, key := range settingsKeys {
		t.Setenv(key, os.Getenv(key)) // undoes what the daemon sets
	}
	// Unix socket paths must stay under ~104 bytes on macOS; t.TempDir() is
	// too deep, so use a short-lived dir under /tmp.
	runDir, err := os.MkdirTemp("/tmp", "oplt") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runDir) })
	t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())

	profile := filepath.Join(t.TempDir(), "profile.env")
	t.Setenv("OPLOAD_PROFILE", profile)
	if err := os.WriteFile(profile, []byte("TOKEN=op://W/t/f\n"), 0600); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- runAgentDaemon(os.Stderr) }()

	sock = filepath.Join(runDir, agentSockName)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if conn, err := net.Dial("unix", sock); err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent socket never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return sock, errCh
}

// TestAgentEndToEnd runs the real daemon on a real socket and drives it
// through agentCall — spawn-free (the daemon runs in a goroutine).
func TestAgentEndToEnd(t *testing.T) {
	stubOpReads(t, map[string]string{"op://W/t/f": "s3cret"})
	sock, daemonErr := startTestDaemon(t)

	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "TOKEN"}, false)
	if err != nil {
		t.Fatalf("get over socket: %v", err)
	}
	if resp.Value != "s3cret" {
		t.Errorf("value = %q", resp.Value)
	}

	if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := <-daemonErr; err != nil {
		t.Errorf("daemon exit: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("socket not cleaned up: %v", err)
	}
}

// A hung `op read` (e.g. an ignored approval prompt) must not block other
// clients: status answers and stop shuts the agent down, killing the op call.
func TestAgentSlowOpDoesNotBlockStatusOrStop(t *testing.T) {
	entered := make(chan struct{})
	stubOpCtx(t, func(ctx context.Context, args ...string) ([]byte, error) {
		close(entered)
		<-ctx.Done() // hangs until the agent cancels it
		return nil, ctx.Err()
	})
	sock, daemonErr := startTestDaemon(t)

	getErr := make(chan error, 1)
	go func() {
		_, err := agentCall(agentRequest{Op: agentOpGet, Name: "TOKEN"}, false)
		getErr <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("op was never invoked")
	}

	within := func(what string, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s blocked behind the hung op call", what)
		}
	}
	within("status", func() error {
		_, err := agentCall(agentRequest{Op: agentOpStatus}, false)
		return err
	})
	within("stop", func() error {
		_, err := agentCall(agentRequest{Op: agentOpStop}, false)
		return err
	})
	within("daemon exit", func() error { return <-daemonErr })

	if err := <-getErr; err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("in-flight get err = %v, want cancellation", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("socket not cleaned up: %v", err)
	}
}

// Concurrent cache-miss gets for the same entry share one `op read`.
func TestAgentGet_ConcurrentMissesFetchOnce(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	var calls atomic.Int32
	stubOp(t, func(args ...string) ([]byte, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return []byte("v\n"), nil
	})

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); !resp.OK || resp.Value != "v" {
				t.Errorf("get: %+v", resp)
			}
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("op read called %d times, want 1", n)
	}
}

// The TTL is wall-clock age: time the machine spent asleep counts. The cache
// stamp must carry no monotonic reading (which pauses during sleep).
func TestAgentGet_TTLIsWallClock(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	calls := stubOpReads(t, map[string]string{"op://W/a/f": "v"})

	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if at := srv.values["op://W/a/f"].fetchedAt; strings.Contains(at.String(), "m=") {
		t.Errorf("fetchedAt %v carries a monotonic reading", at)
	}

	stubNow(t, time.Now().Add(30*time.Hour)) // past the 24h default TTL
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "A"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if len(*calls) != 2 {
		t.Errorf("op read called %d times, want 2 (30h-old entry is stale)", len(*calls))
	}
}

// One dead profile entry must not sink export: the rest are returned and the
// failure is reported per entry.
func TestAgentExport_SkipsFailedEntries(t *testing.T) {
	srv := newTestServer(t, "GOOD1=op://W/g1/f", "BAD=op://W/bad/f", "GOOD2=op://W/g2/f")
	stubOpReads(t, map[string]string{"op://W/g1/f": "v1", "op://W/g2/f": "v2"})

	resp := srv.handle(agentRequest{Op: agentOpExport})
	if !resp.OK {
		t.Fatalf("export: %+v", resp)
	}
	if len(resp.Values) != 2 || resp.Values["GOOD1"] != "v1" || resp.Values["GOOD2"] != "v2" {
		t.Errorf("values = %v", resp.Values)
	}
	if resp.Failed != 1 || len(resp.Errors) != 1 || !strings.Contains(resp.Errors["BAD"], "no such ref") {
		t.Errorf("failed = %d, errors = %v", resp.Failed, resp.Errors)
	}
}

func TestAgentExport_AllFailedIsError(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	stubOpReads(t, nil)
	resp := srv.handle(agentRequest{Op: agentOpExport})
	if resp.OK || !strings.Contains(resp.Error, "resolve A") || len(resp.Errors) != 2 {
		t.Errorf("resp = %+v", resp)
	}
}

// While op is signed out, a batch stops at the first failure instead of
// spawning one doomed `op read` (and audit line) per profile entry.
func TestAgentBatch_NotSignedInStopsAfterOneOpCall(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport} {
		t.Run(op, func(t *testing.T) {
			srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f", "D=op://W/d/f")
			calls := 0
			stubOp(t, func(args ...string) ([]byte, error) {
				calls++
				return nil, fmt.Errorf("%w\n  op said: you are not currently signed in", errNotSignedIn)
			})
			resp := srv.handle(agentRequest{Op: op, Name: "C"})
			if resp.OK || !strings.Contains(resp.Error, errNotSignedIn.Error()) {
				t.Errorf("resp = %+v, want not-signed-in error", resp)
			}
			if calls != 1 {
				t.Errorf("op invoked %d times, want 1", calls)
			}
		})
	}
}

func TestAgentBatch_SkippedEntriesNameTheStoppingEntry(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
	stubOp(t, func(...string) ([]byte, error) { return nil, errNotSignedIn })
	skipped := "not fetched — batch stopped at A: " + errNotSignedIn.Error()

	get := srv.handle(agentRequest{Op: agentOpGet, Name: "C"})
	if get.Error != "resolve C: "+skipped {
		t.Errorf("get C error = %q, want %q", get.Error, "resolve C: "+skipped)
	}

	exp := srv.handle(agentRequest{Op: agentOpExport})
	if exp.Errors["A"] != errNotSignedIn.Error() {
		t.Errorf("export: A (the first entry) error = %q, want its own cause", exp.Errors["A"])
	}
	for _, name := range []string{"B", "C"} {
		if exp.Errors[name] != skipped {
			t.Errorf("export: %s error = %q, want %q", name, exp.Errors[name], skipped)
		}
	}
}

// A directory with group/other bits is refused, not repaired: it may be one
// the user shares, and someone else may have planted its contents. This
// replaces TestRuntimeDir_RejectsGroupWritable, which expected the old auto-chmod.
func TestRuntimeDir_LooseModeIsAnErrorAndLeftAlone(t *testing.T) {
	for _, mode := range []os.FileMode{0755, 0770, 0701} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("OPLOAD_RUNTIME_DIR", dir)
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			_, err := runtimeDir()
			if err == nil {
				t.Fatal("runtimeDir accepted a directory with group/other access")
			}
			octal := fmt.Sprintf("%o", mode)
			for _, want := range []string{dir, octal, "chmod 700 " + dir} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Errorf("mode changed to %04o, want it left at %04o", info.Mode().Perm(), mode)
			}
		})
	}
}

// `agent status` against such a directory fails and leaves the mode alone.
func TestAgentStatus_LooseRuntimeDirFailsUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPLOAD_RUNTIME_DIR", dir)
	writeTestProfile(t, "A=op://W/a/f")
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"agent", "status"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "chmod 700 "+dir) {
		t.Errorf("agent status err = %v, want the chmod 700 fix", err)
	}
	info, statErr := os.Stat(dir)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Mode().Perm() != 0755 {
		t.Errorf("agent status changed the directory to %04o", info.Mode().Perm())
	}
}

// A directory opload creates itself is 0700.
func TestRuntimeDir_CreatesMissingDirPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	t.Setenv("OPLOAD_RUNTIME_DIR", dir)
	got, err := runtimeDir()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(got)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0700 {
		t.Errorf("created mode = %04o, want 0700", info.Mode().Perm())
	}
}

// Agent audit entries must carry the vault from the ref (so `--vault` and the
// VAULT column work) and a refresh must leave a "reload" record per entry
// naming the client that asked for it.
func TestAgentAudit_VaultAndRefresh(t *testing.T) {
	srv := newTestServer(t, "JIRA_PAT=op://Work/abc/credential")
	stubOpReads(t, map[string]string{"op://Work/abc/credential": "tok"})
	client := agentRequest{ClientPID: 4242, ClientPPID: 4241, ClientPName: "zsh"}

	for _, op := range []string{agentOpWarm, agentOpGet, agentOpRefresh, agentOpExport} {
		req := client
		req.Op, req.Name = op, "JIRA_PAT"
		if resp := srv.handle(req); !resp.OK {
			t.Fatalf("%s: %+v", op, resp)
		}
	}

	entries := readAuditEntries(t, os.Getenv("OPLOAD_AUDIT_LOG"))
	modes := map[string]bool{}
	for _, e := range entries {
		modes[e.Mode] = true
		if e.PID != 4242 || e.PName != "zsh" {
			t.Errorf("%s entry has client identity %d/%q, want 4242/zsh", e.Mode, e.PID, e.PName)
		}
		if e.Vault != "Work" || e.Item != "JIRA_PAT" {
			t.Errorf("%s entry vault/item = %q/%q, want Work/JIRA_PAT", e.Mode, e.Vault, e.Item)
		}
	}
	for _, m := range []string{agentOpGet, "reload", agentOpWarm, agentOpExport} {
		if !modes[m] {
			t.Errorf("no %s audit entry; got %+v", m, entries)
		}
	}

	var out strings.Builder
	if err := runAudit([]string{"--vault", "work", "--json"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), `"vault":"Work"`); n != 4 {
		t.Errorf("--vault work matched %d entries, want 4 (warm, get, reload, export):\n%s", n, out.String())
	}
}

// Clients send their own profile path, made absolute (the agent's cwd is not
// the client's), on every request that reads the profile.
func TestAgentCall_SendsAbsoluteProfile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("OPLOAD_PROFILE", "work.env")
	var got []agentRequest
	old := dialAgent
	dialAgent = func() (net.Conn, error) {
		c1, c2 := net.Pipe()
		go func() {
			defer c2.Close()
			var req agentRequest
			if line, err := bufio.NewReader(c2).ReadBytes('\n'); err == nil && json.Unmarshal(line, &req) == nil {
				got = append(got, req)
			}
			c2.Write([]byte(`{"ok":true}` + "\n")) //nolint:errcheck // test pipe
		}()
		return c1, nil
	}
	t.Cleanup(func() { dialAgent = old })

	for _, op := range []string{agentOpGet, agentOpWarm, agentOpExport, agentOpStatus, agentOpRefresh} {
		if _, err := agentCall(agentRequest{Op: op, Name: "TOKEN"}, false); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
	want := filepath.Join(dir, "work.env")
	for _, req := range got {
		if req.Profile != want {
			t.Errorf("%s sent profile %q, want %q", req.Op, req.Profile, want)
		}
	}
	if len(got) != 5 {
		t.Errorf("captured %d requests, want 5", len(got))
	}
}

// refreshOps scripts `op read` for the refresh tests: per-ref results, with
// every call recorded in order.
type refreshOps struct {
	mu    sync.Mutex
	calls []string
	read  func(ref string) (string, error)
}

func stubRefreshOps(t *testing.T, read func(ref string) (string, error)) *refreshOps {
	t.Helper()
	r := &refreshOps{read: read}
	stubOp(t, func(args ...string) ([]byte, error) {
		r.mu.Lock()
		r.calls = append(r.calls, args[1])
		r.mu.Unlock()
		v, err := r.read(args[1])
		return []byte(v + "\n"), err
	})
	return r
}

func (r *refreshOps) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// A read in flight when a refresh arrives must not leave its pre-rotation
// value in the cache: refresh waits for the batch to hand on the turn, then rereads.
func TestAgentRefresh_InFlightReadCannotLeaveStaleValue(t *testing.T) {
	s := newTestServer(t, "TOKEN=op://W/a/f")
	var calls atomic.Int32
	captured, release := make(chan struct{}), make(chan struct{})
	stubOp(t, func(...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(captured)
			<-release
			return []byte("before\n"), nil
		}
		return []byte("after\n"), nil
	})
	req := agentRequest{Op: agentOpGet, Name: "TOKEN"}
	getDone := make(chan agentResponse, 1)
	go func() { getDone <- s.handle(req) }()
	select {
	case <-captured:
	case <-time.After(5 * time.Second):
		t.Fatal("initial read did not start")
	}
	refreshDone := make(chan agentResponse, 1)
	go func() { refreshDone <- s.handle(agentRequest{Op: agentOpRefresh}) }()
	clearWaitQueued(t, "handleRefresh")
	close(release)
	if resp := <-getDone; !resp.OK {
		t.Fatalf("get: %+v", resp)
	}
	if resp := <-refreshDone; !resp.OK || resp.Warmed != 1 || resp.Failed != 0 {
		t.Fatalf("refresh: %+v", resp)
	}
	if got := s.handle(req); !got.OK || got.Value != "after" {
		t.Errorf("next get = %+v, want value after", got)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("op calls = %d, want 2", n)
	}
}

// Signed out: nothing is refreshed, the cache (values and ages) is untouched.
func TestAgentRefresh_SignedOutKeepsCache(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	signedOut := false
	ops := stubRefreshOps(t, func(ref string) (string, error) {
		if signedOut {
			return "", errNotSignedIn
		}
		return "old-" + ref, nil
	})
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK {
		t.Fatalf("warm: %+v", resp)
	}
	before := srv.values["op://W/a/f"].fetchedAt
	beforeB := srv.values["op://W/b/f"].fetchedAt
	signedOut = true

	resp := srv.handle(agentRequest{Op: agentOpRefresh})
	if resp.OK || resp.Failed != 2 || resp.Warmed != 0 {
		t.Fatalf("refresh = %+v, want not-OK with Failed 2", resp)
	}
	if !strings.HasPrefix(resp.Error, "reload failed for all 2 entries: ") ||
		!strings.Contains(resp.Error, errNotSignedIn.Error()) ||
		!strings.HasSuffix(resp.Error, "; cached values kept") {
		t.Errorf("error = %q", resp.Error)
	}
	if n := ops.callCount(); n != 3 { // 2 warm + 1 aborted refresh
		t.Errorf("op calls = %d, want 3 (refresh aborts after the first)", n)
	}
	if !srv.values["op://W/a/f"].fetchedAt.Equal(before) {
		t.Error("failed refresh changed fetchedAt")
	}
	if !srv.values["op://W/b/f"].fetchedAt.Equal(beforeB) {
		t.Error("refresh changed fetchedAt of the entry skipped after the abort")
	}
	for name, want := range map[string]string{"A": "old-op://W/a/f", "B": "old-op://W/b/f"} {
		got := srv.handle(agentRequest{Op: agentOpGet, Name: name})
		if !got.OK || got.Value != want {
			t.Errorf("get %s after failed refresh = %+v, want %q", name, got, want)
		}
	}
	if n := ops.callCount(); n != 3 {
		t.Errorf("get after failed refresh called op (%d calls)", n)
	}
}

// One entry fails with an ordinary error: the other is refreshed, the failed
// one keeps serving its old value, and both attempts are audited.
func TestAgentRefresh_PartialFailureKeepsOldValue(t *testing.T) {
	srv := newTestServer(t, "GOOD=op://W/good/f", "BAD=op://W/bad/f")
	phase2 := false
	ops := stubRefreshOps(t, func(ref string) (string, error) {
		if !phase2 {
			return "old", nil
		}
		if ref == "op://W/bad/f" {
			return "", errors.New("item not found")
		}
		return "new", nil
	})
	if resp := srv.handle(agentRequest{Op: agentOpWarm}); !resp.OK {
		t.Fatalf("warm: %+v", resp)
	}
	phase2 = true

	resp := srv.handle(agentRequest{Op: agentOpRefresh})
	if !resp.OK || resp.Warmed != 1 || resp.Failed != 1 {
		t.Fatalf("refresh = %+v, want OK, Warmed 1, Failed 1", resp)
	}
	if n := ops.callCount(); n != 4 {
		t.Errorf("op calls = %d, want 4", n)
	}
	for name, want := range map[string]string{"GOOD": "new", "BAD": "old"} {
		got := srv.handle(agentRequest{Op: agentOpGet, Name: name})
		if !got.OK || got.Value != want {
			t.Errorf("get %s = %+v, want %q", name, got, want)
		}
	}
	rows := map[string]auditEntry{}
	for _, e := range readAuditEntries(t, os.Getenv("OPLOAD_AUDIT_LOG")) {
		if e.Mode == "reload" {
			rows[e.Item] = e
		}
	}
	if len(rows) != 2 || rows["GOOD"].Error != "" || !strings.Contains(rows["BAD"].Error, "item not found") {
		t.Errorf("reload audit rows = %+v", rows)
	}
	for name, e := range rows {
		if e.Cached == nil || *e.Cached {
			t.Errorf("%s reload row cached = %v, want false", name, e.Cached)
		}
	}
}

// A batch-aborting failure stops the refresh: one op call, one audit row.
func TestAgentRefresh_AbortStopsBatch(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f", "C=op://W/c/f")
	ops := stubRefreshOps(t, func(string) (string, error) { return "", errNotSignedIn })

	resp := srv.handle(agentRequest{Op: agentOpRefresh})
	if resp.OK || resp.Failed != 3 {
		t.Fatalf("refresh = %+v, want not-OK with Failed 3", resp)
	}
	if n := ops.callCount(); n != 1 {
		t.Errorf("op calls = %d, want 1", n)
	}
	if rows := readAuditEntries(t, os.Getenv("OPLOAD_AUDIT_LOG")); len(rows) != 1 || rows[0].Mode != "reload" || rows[0].Error == "" {
		t.Errorf("audit rows = %+v, want one reload row with an error", rows)
	}
}

// A ref shared by two entries is read once per refresh.
func TestAgentRefresh_SharedRefReadOnce(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "A2=op://W/a/f", "B=op://W/b/f")
	ops := stubRefreshOps(t, func(string) (string, error) { return "v", nil })

	resp := srv.handle(agentRequest{Op: agentOpRefresh})
	if !resp.OK || resp.Warmed != 3 || resp.Failed != 0 {
		t.Fatalf("refresh = %+v, want 3 refreshed", resp)
	}
	if n := ops.callCount(); n != 2 {
		t.Errorf("op calls = %d (%v), want 2", n, ops.calls)
	}
}

// A shared ref whose read fails is read once, fails for both entries, and
// is audited once.
func TestAgentRefresh_SharedRefFailureCountsBoth(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "A2=op://W/a/f")
	ops := stubRefreshOps(t, func(string) (string, error) { return "", errors.New("item not found") })

	resp := srv.handle(agentRequest{Op: agentOpRefresh})
	if resp.OK || resp.Warmed != 0 || resp.Failed != 2 {
		t.Fatalf("refresh = %+v, want not-OK with Failed 2", resp)
	}
	if n := ops.callCount(); n != 1 {
		t.Errorf("op calls = %d, want 1", n)
	}
	if rows := readAuditEntries(t, os.Getenv("OPLOAD_AUDIT_LOG")); len(rows) != 1 {
		t.Errorf("audit rows = %+v, want 1", rows)
	}
}

// auditRows returns the audit rows written so far for the test's audit dir.
func auditRows(t *testing.T) []auditEntry {
	t.Helper()
	return readAuditEntries(t, os.Getenv("OPLOAD_AUDIT_LOG"))
}

// getRows returns the audit rows of mode "get" for item.
func getRows(rows []auditEntry, item string) []auditEntry {
	var out []auditEntry
	for _, r := range rows {
		if r.Mode == agentOpGet && r.Item == item {
			out = append(out, r)
		}
	}
	return out
}

func countUncached(rows []auditEntry) int {
	n := 0
	for _, r := range rows {
		if r.Cached != nil && !*r.Cached {
			n++
		}
	}
	return n
}

// A TTL shorter than the batch takes must not turn a successful read into an
// error: get answers with the value its own read returned.
func TestAgentGet_ShortTTLSlowBatchStillAnswers(t *testing.T) {
	s := newTestServer(t, "TOKEN=op://W/a/f", "OTHER=op://W/b/f")
	s.ttl = time.Second
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := nowFunc
	t.Cleanup(func() { nowFunc = old })
	nowFunc = func() time.Time { return clock }
	stubOp(t, func(a ...string) ([]byte, error) {
		if a[1] == "op://W/b/f" {
			clock = clock.Add(2 * time.Second)
			return []byte("other-val\n"), nil
		}
		return []byte("token-val\n"), nil
	})

	r := s.handle(agentRequest{Op: agentOpGet, Name: "TOKEN"})
	if !r.OK || r.Value != "token-val" {
		t.Fatalf("get TOKEN = %+v, want OK token-val", r)
	}
	rows := getRows(auditRows(t), "TOKEN")
	if len(rows) != 1 || rows[0].Cached == nil || *rows[0].Cached || rows[0].Error != "" {
		t.Errorf("get TOKEN audit rows = %+v, want one cached=false without error", rows)
	}
}

// When the batch stops at A (signed out), B is never read: one op call must
// yield one --uncached row, and B's get row carries the error without a
// cached field.
func TestAgentGet_SkippedEntryIsNotAnOpCall(t *testing.T) {
	s := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	n := 0
	stubOp(t, func(...string) ([]byte, error) { n++; return nil, errNotSignedIn })

	r := s.handle(agentRequest{Op: agentOpGet, Name: "B"})
	if r.OK || !strings.Contains(r.Error, "resolve B") || !strings.Contains(r.Error, "batch stopped at A") {
		t.Errorf("response = %+v, want error naming B and the stop at A", r)
	}
	if n != 1 {
		t.Errorf("op calls = %d, want 1", n)
	}
	rows := getRows(auditRows(t), "B")
	if len(rows) != 1 || rows[0].Cached != nil || !strings.Contains(rows[0].Error, "batch stopped at A") {
		t.Fatalf("get B audit rows = %+v, want one with error and nil cached", rows)
	}
	if got := countUncached(auditRows(t)); got != n {
		t.Errorf("cached=false rows = %d, want %d (one per op call)", got, n)
	}
	// The query itself must agree: --uncached lists A's warm row, not B's get row.
	if out := runAuditToString(t, "--uncached", "--json"); !strings.Contains(out, `"item":"A"`) || strings.Contains(out, `"item":"B"`) {
		t.Errorf("--uncached output should list only A:\n%s", out)
	}
	if errs := runAuditToString(t, "--errors", "--json"); strings.Count(errs, "\n") != 2 {
		t.Errorf("--errors should list A's warm row and B's get row:\n%s", errs)
	}
}

// A get that waited for the turn while another request's batch filled its
// entry made no op call, so it is a hit.
//
// Ordering without sleeps: only B has a cached (stale) value, so the first
// nowFunc call anywhere is request 2's fast-path freshness check. Request 1's
// first read waits for that call, so B cannot be refilled before request 2
// has missed and gone on to wait for the turn.
func TestAgentGet_FilledWhileWaitingIsAHit(t *testing.T) {
	s := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	now := time.Now()
	s.values["op://W/b/f"] = cachedValue{value: "old", fetchedAt: now.Add(-48 * time.Hour)}
	checked := make(chan struct{})
	var once sync.Once
	old := nowFunc
	t.Cleanup(func() { nowFunc = old })
	nowFunc = func() time.Time { once.Do(func() { close(checked) }); return now }
	var calls atomic.Int32
	started := make(chan struct{})
	stubOp(t, func(a ...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-checked: // request 2 has seen B stale on its fast path
			case <-time.After(5 * time.Second):
				t.Error("request 2 never checked B's freshness on its fast path")
			}
		}
		return []byte("v-" + a[1] + "\n"), nil
	})

	first := make(chan agentResponse, 1)
	go func() { first <- s.handle(agentRequest{Op: agentOpGet, Name: "A"}) }()
	<-started // request 1 has the turn, paused inside its first read
	second := make(chan agentResponse, 1)
	go func() { second <- s.handle(agentRequest{Op: agentOpGet, Name: "B"}) }()

	r1, r2 := <-first, <-second
	if !r1.OK || r1.Value != "v-op://W/a/f" || !r2.OK || r2.Value != "v-op://W/b/f" {
		t.Fatalf("responses = %+v / %+v", r1, r2)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("op calls = %d, want 2", got)
	}
	rows := auditRows(t)
	if got := countUncached(rows); got != 2 {
		t.Errorf("cached=false rows = %d, want 2: %+v", got, rows)
	}
	bRows := getRows(rows, "B")
	if len(bRows) != 1 || bRows[0].Cached == nil || !*bRows[0].Cached || bRows[0].Error != "" {
		t.Errorf("get B rows = %+v, want one cached=true", bRows)
	}
}

// Two entries sharing a ref: the batch reads it once (under A), and get B
// finds it fresh — a hit, not a second uncached row.
func TestAgentGet_SharedRefReadUnderOtherNameIsAHit(t *testing.T) {
	s := newTestServer(t, "A=op://W/a/f", "B=op://W/a/f")
	calls := stubOpReads(t, map[string]string{"op://W/a/f": "shared"})

	r := s.handle(agentRequest{Op: agentOpGet, Name: "B"})
	if !r.OK || r.Value != "shared" {
		t.Fatalf("get B = %+v", r)
	}
	if len(*calls) != 1 {
		t.Errorf("op calls = %v, want 1", *calls)
	}
	rows := auditRows(t)
	bRows := getRows(rows, "B")
	if len(bRows) != 1 || bRows[0].Cached == nil || !*bRows[0].Cached {
		t.Errorf("get B rows = %+v, want one cached=true", bRows)
	}
	if got := countUncached(rows); got != 1 {
		t.Errorf("cached=false rows = %d, want 1: %+v", got, rows)
	}
}

// The requested entry is the first stale one and its own read stops the
// batch: op was called for it, so its get row is cached=false (not omitted).
func TestAgentGet_WantedAbortsBatchIsAnOpCall(t *testing.T) {
	s := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	n := 0
	stubOp(t, func(...string) ([]byte, error) { n++; return nil, errNotSignedIn })
	r := s.handle(agentRequest{Op: agentOpGet, Name: "A"})
	if r.OK || !strings.HasPrefix(r.Error, "resolve A: "+errNotSignedIn.Error()) {
		t.Errorf("response = %+v", r)
	}
	rows := getRows(auditRows(t), "A")
	if n != 1 || len(rows) != 1 || rows[0].Cached == nil || *rows[0].Cached || rows[0].Error == "" {
		t.Errorf("op calls = %d, get A rows = %+v, want 1 and one cached=false with error", n, rows)
	}
}

// replyWipeConn records what is written: a copy, and the slice itself.
type replyWipeConn struct {
	net.Conn
	copied, kept []byte
	err          error
}

func (c *replyWipeConn) Write(p []byte) (int, error) {
	c.copied, c.kept = bytes.Clone(p), p
	return len(p), c.err
}

// reply overwrites the encoded line and the buffer it was marshalled into, also
// when appending the newline moved the line to another buffer.
func TestReplyWipe(t *testing.T) {
	resp := agentResponse{OK: true, Value: "dummy-value"}
	sent := resp
	sent.Proto = protoVersion
	want, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	for _, tc := range []struct {
		name  string
		spare int
		err   error
	}{
		{"line moves", 0, nil},
		{"line stays", 64, nil},
		{"line moves, write fails", 0, errors.New("broken pipe")},
		{"line stays, write fails", 64, errors.New("broken pipe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var marshalled []byte
			old := marshalReply
			t.Cleanup(func() { marshalReply = old })
			marshalReply = func(v any) ([]byte, error) {
				data, err := json.Marshal(v)
				marshalled = bytes.Repeat([]byte{'x'}, len(data)+tc.spare)
				copy(marshalled, data)
				return marshalled[:len(data)], err
			}
			conn := &replyWipeConn{err: tc.err}
			(&agentServer{logOut: io.Discard}).reply(conn, resp)

			if !bytes.Equal(conn.copied, want) {
				t.Errorf("written = %q, want %q", conn.copied, want)
			}
			if moved := &conn.kept[0] != &marshalled[0]; moved != (tc.spare == 0) {
				t.Fatalf("the line moved: %v", moved)
			}
			for name, buf := range map[string][]byte{"marshalled": marshalled, "written": conn.kept} {
				buf = buf[:cap(buf)]
				if left := len(buf) - bytes.Count(buf, []byte{0}); left != 0 {
					t.Errorf("%s buffer: %d of %d bytes are not 0", name, left, len(buf))
				}
			}
		})
	}
}

func TestLastErrorText_ReplacesInvisibleCharacters(t *testing.T) {
	for _, r := range []rune{0x00ad, 0x061c, 0x200b, 0x200f, 0x202e, 0x2066, 0xfeff} {
		if got := lastErrorText("a" + string(r) + "b"); got != "a?b" {
			t.Errorf("U+%04X: %q, want a?b", r, got)
		}
	}
	if got := lastErrorText("élan 日本"); got != "élan 日本" {
		t.Errorf("text = %q", got)
	}
}

// runDaemonAtLock starts the daemon where it cannot get agent.lock and returns
// what it printed and its error. It must end at once.
func runDaemonAtLock(t *testing.T) (stderr string, err error) {
	t.Helper()
	for _, key := range settingsKeys {
		t.Setenv(key, os.Getenv(key)) // undoes what the daemon sets
	}
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runAgentDaemon(&out) }()
	select {
	case err := <-done:
		return out.String(), err
	case <-time.After(time.Second):
		t.Fatal("the daemon did not end within 1s")
		return "", nil
	}
}

// Only a lock that is held means that another agent runs.
func TestAgentDaemon_LockIsNoRegularFile(t *testing.T) {
	for kind, create := range map[string]func(path string) error{
		"FIFO":      func(path string) error { return syscall.Mkfifo(path, 0600) },
		"directory": func(path string) error { return os.Mkdir(path, 0700) },
		"socket": func(path string) error {
			l, err := net.Listen("unix", path)
			if err == nil {
				t.Cleanup(func() { l.Close() })
			}
			return err
		},
		"symlink to a FIFO": func(path string) error {
			if err := syscall.Mkfifo(path+".fifo", 0600); err != nil {
				return err
			}
			return os.Symlink(path+".fifo", path)
		},
	} {
		t.Run(kind, func(t *testing.T) {
			dir := agentStartRuntimeDir(t)
			path := filepath.Join(dir, agentLockName)
			if err := create(path); err != nil {
				t.Fatal(err)
			}
			stderr, err := runDaemonAtLock(t)
			if err == nil || !strings.HasPrefix(err.Error(), "open agent lock: ") ||
				!strings.Contains(err.Error(), path+" is not a regular file") {
				t.Errorf("err = %v, want one that names the reason", err)
			}
			if strings.Contains(stderr, "already running") {
				t.Errorf("stderr = %q", stderr)
			}
			if _, err := os.Lstat(filepath.Join(dir, agentSockName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the socket was created (stat error %v)", err)
			}
		})
	}
}

func TestAgentDaemon_LockHeldExitsQuietly(t *testing.T) {
	agentStartHoldLock(t, agentStartRuntimeDir(t), agentLockName)
	stderr, err := runDaemonAtLock(t)
	if err != nil || stderr != "opload agent already running; exiting\n" {
		t.Errorf("stderr = %q, err = %v", stderr, err)
	}
}

// A FIFO at the day log's path holds up neither a reply nor the end of the agent,
// which would keep its values.
func TestAgentDaemon_DayLogIsFIFO(t *testing.T) {
	stubOpReads(t, map[string]string{"op://W/t/f": "s3cret"})
	stubNow(t, goldenTime)
	doctorAgentFailedWrites(t, 0)
	sock, daemonErr := startTestDaemon(t)
	fifo := filepath.Join(os.Getenv("OPLOAD_AUDIT_LOG"), "access-2026-01-02.log")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}

	replies := make(chan map[string]any, 1)
	go func() {
		replies <- rawCall(t, sock, map[string]any{"op": "get", "name": "TOKEN", "profile": os.Getenv("OPLOAD_PROFILE")})
	}()
	select {
	case reply := <-replies:
		if reply["ok"] != true || reply["value"] != "s3cret" {
			t.Errorf("get: ok = %v, error = %v; want the value", reply["ok"], reply["error"])
		}
	case <-time.After(time.Second):
		t.Error("no reply within 1s")
	}
	if status, detail := checkAuditWrite(); status != statusFail || !strings.HasPrefix(detail, "1 ") {
		t.Errorf("doctor: %s, %s; want one failed write", status, detail)
	}

	if reply := rawCall(t, sock, map[string]any{"op": "stop"}); reply["ok"] != true {
		t.Errorf("stop: %v", reply["error"])
	}
	select {
	case err := <-daemonErr:
		if err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("the agent still runs 1s after stop")
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			if err := <-daemonErr; err != nil {
				t.Errorf("daemon exit: %v", err)
			}
		}()
		releaseFIFO(fifo, ended)
	}
}

func TestOpenAgentLog_NoRegularFile(t *testing.T) {
	for kind, create := range notRegularFiles {
		t.Run(kind, func(t *testing.T) {
			dir := shortTempDir(t)
			path := filepath.Join(dir, agentLogName)
			if err := create(t, path); err != nil {
				t.Fatal(err)
			}
			withinASecond(t, path, func() {
				f, err := openAgentLog(dir)
				if err == nil {
					f.Close()
				}
				if want := path + " is not a regular file"; err == nil || err.Error() != want {
					t.Errorf("err = %v, want %q", err, want)
				}
			})
		})
	}
}

const agentLogHelperMode = "agentlog-exit"

func init() {
	// Stands in for the agent and ends at once.
	testHelperModes[agentLogHelperMode] = func() int { return 0 }
}

func TestSpawnAgent_LogIsFIFO(t *testing.T) {
	path := filepath.Join(agentStartRuntimeDir(t), agentLogName)
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	// Were the log accepted, the child would be this test binary.
	t.Setenv("OPLOAD_TEST_HELPER", agentLogHelperMode)
	withinASecond(t, path, func() {
		err := spawnAgent(startConfig{})
		if want := "open agent log: " + path + " is not a regular file"; err == nil || err.Error() != want {
			t.Errorf("err = %v, want %q", err, want)
		}
	})
}

// The agent inherits the log: it must be a blocking,
// private file that is appended to, behind a symlink too.
func TestOpenAgentLog_RegularFile(t *testing.T) {
	for _, linked := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, agentLogName)
		if linked {
			target := filepath.Join(dir, "elsewhere")
			if err := os.WriteFile(target, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
		for _, line := range []string{"one\n", "two\n"} {
			f, err := openAgentLog(dir)
			if err != nil {
				t.Fatal(err)
			}
			flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
			if errno != 0 || flags&syscall.O_NONBLOCK != 0 || flags&syscall.O_APPEND == 0 {
				t.Errorf("symlink %v: flags = %#x (%v), want blocking and append", linked, flags, errno)
			}
			if _, err := f.WriteString(line); err != nil {
				t.Error(err)
			}
			f.Close()
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "one\ntwo\n" {
			t.Errorf("symlink %v: log = %q, %v", linked, data, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode() != 0600 {
			t.Errorf("symlink %v: mode = %v, %v; want 0600", linked, info.Mode(), err)
		}
	}
}

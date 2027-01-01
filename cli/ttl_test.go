package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubSpawn replaces spawnAgentFn so a test can never start the test binary as
// an agent. It returns a pointer to the number of spawn attempts; the stub
// fails, so a call that reaches it returns an error instead of waiting for a
// socket.
func stubSpawn(t *testing.T) *int {
	t.Helper()
	n := new(int)
	old := spawnAgentFn
	spawnAgentFn = func(startConfig) error { *n++; return errors.New("stub: spawn refused") }
	t.Cleanup(func() { spawnAgentFn = old })
	return n
}

func TestAgentStop_IgnoresInvalidClientTTL(t *testing.T) {
	stubAgentDown(t)
	t.Setenv("OPLOAD_CACHE_TTL", "bogus")
	if err := run([]string{"agent", "stop"}, io.Discard, io.Discard); err != nil {
		t.Errorf("agent stop with a bad OPLOAD_CACHE_TTL: %v", err)
	}
}

func TestAgentStatus_IgnoresInvalidClientTTL(t *testing.T) {
	stubAgentDown(t)
	t.Setenv("OPLOAD_CACHE_TTL", "bogus")
	var out strings.Builder
	if err := run([]string{"agent", "status"}, &out, io.Discard); err != nil {
		t.Errorf("agent status with a bad OPLOAD_CACHE_TTL: %v", err)
	}
	if !strings.Contains(out.String(), "not running") {
		t.Errorf("status = %q, want the not-running line", out.String())
	}
}

func TestAgentGet_RunningAgentIgnoresInvalidClientTTL(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	stubOpReads(t, map[string]string{"op://W/a/f": "va"})
	stubAgent(t, srv)
	spawns := stubSpawn(t)
	t.Setenv("OPLOAD_CACHE_TTL", "bogus")

	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, true)
	if err != nil {
		t.Fatalf("get against a running agent with a bad OPLOAD_CACHE_TTL: %v", err)
	}
	if resp.Value != "va" {
		t.Errorf("value = %q, want va", resp.Value)
	}
	if *spawns != 0 {
		t.Errorf("spawn attempts = %d, want 0", *spawns)
	}
}

func TestAgentCall_InvalidTTLBlocksSpawn(t *testing.T) {
	stubAgentDown(t)
	spawns := stubSpawn(t)
	t.Setenv("OPLOAD_CACHE_TTL", "bogus")
	writeTestProfile(t, "A=op://W/a/f")

	_, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, true)
	if err == nil || !strings.Contains(err.Error(), "OPLOAD_CACHE_TTL") {
		t.Fatalf("err = %v, want one naming OPLOAD_CACHE_TTL", err)
	}
	if *spawns != 0 {
		t.Errorf("spawn attempts = %d, want 0 for an invalid TTL", *spawns)
	}
}

// Control for the test above: with a valid TTL the same call does reach the
// spawn, so the check is in front of it and not a blanket refusal.
func TestAgentCall_ValidTTLReachesSpawn(t *testing.T) {
	stubAgentDown(t)
	spawns := stubSpawn(t)
	t.Setenv("OPLOAD_CACHE_TTL", "5m")
	writeTestProfile(t, "A=op://W/a/f")

	_, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, true)
	if err == nil || !strings.Contains(err.Error(), "spawn refused") {
		t.Fatalf("err = %v, want the stub spawn error", err)
	}
	if *spawns != 1 {
		t.Errorf("spawn attempts = %d, want 1", *spawns)
	}
}

func TestRunAgentDaemon_InvalidTTLFailsBeforeBinding(t *testing.T) {
	keepEnv(t)
	runDir, err := os.MkdirTemp("/tmp", "oplt") //nolint:usetesting // socket path length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runDir) })
	t.Setenv("OPLOAD_RUNTIME_DIR", runDir)
	t.Setenv("OPLOAD_CACHE_TTL", "bogus")

	done := make(chan error, 1)
	go func() { done <- runAgentDaemon(io.Discard) }()
	select {
	case err = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runAgentDaemon kept running with an invalid OPLOAD_CACHE_TTL")
	}
	if err == nil || !strings.Contains(err.Error(), "OPLOAD_CACHE_TTL") {
		t.Fatalf("runAgentDaemon err = %v, want one naming OPLOAD_CACHE_TTL", err)
	}
	if _, statErr := os.Stat(filepath.Join(runDir, agentSockName)); !os.IsNotExist(statErr) {
		t.Errorf("socket exists after a failed start: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(runDir, agentLockName)); !os.IsNotExist(statErr) {
		t.Errorf("lock file exists after a failed start: %v", statErr)
	}
}

func TestAgentTTL_ServerTTLBeatsLongClientEnv(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.ttl = time.Second
	calls := stubOpReads(t, map[string]string{"op://W/a/f": "v"})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stubNow(t, now)
	srv.values["op://W/a/f"] = cachedValue{value: "stale", fetchedAt: now.Add(-2 * time.Second)}
	stubAgent(t, srv)
	t.Setenv("OPLOAD_CACHE_TTL", "720h")

	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Value != "v" || len(*calls) != 1 {
		t.Errorf("value = %q, op calls = %v; want a refetch of the 2 s old value", resp.Value, *calls)
	}
}

func TestAgentTTL_ServerTTLBeatsShortClientEnv(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f") // default 24h
	calls := stubOpReads(t, map[string]string{"op://W/a/f": "new"})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stubNow(t, now)
	srv.values["op://W/a/f"] = cachedValue{value: "cached", fetchedAt: now.Add(-time.Hour)}
	stubAgent(t, srv)
	t.Setenv("OPLOAD_CACHE_TTL", "1s")

	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Value != "cached" || len(*calls) != 0 {
		t.Errorf("value = %q, op calls = %v; want the cached value, no read", resp.Value, *calls)
	}
}

// An expired value must not become fresh again because a later client asks
// with a longer TTL: the first request after expiry refetches, and a request
// with a long TTL in its environment right after it is just a hit on the new
// value.
func TestAgentTTL_ExpiredValueNotRevivedByLaterLongClientTTL(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.ttl = time.Second
	reads := 0
	stubOp(t, func(...string) ([]byte, error) { reads++; return fmt.Appendf(nil, "read-%d\n", reads), nil })
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stubNow(t, clock)
	stubAgent(t, srv)

	t.Setenv("OPLOAD_CACHE_TTL", "1s")
	if resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, false); err != nil || resp.Value != "read-1" {
		t.Fatalf("first get = %+v, %v", resp, err)
	}
	stubNow(t, clock.Add(5*time.Second))
	t.Setenv("OPLOAD_CACHE_TTL", "720h")
	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "A"}, false)
	if err != nil || resp.Value != "read-2" {
		t.Errorf("get after expiry = %+v, %v; want the refetched read-2", resp, err)
	}
}

func TestEvictExpired(t *testing.T) {
	srv := newTestServer(t, "FRESH=op://W/fresh/f", "OLD=op://W/old/f") // GONE is in no profile
	srv.ttl = time.Hour
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stubNow(t, now)
	srv.values["op://W/fresh/f"] = cachedValue{value: "f", fetchedAt: now.Add(-time.Hour)} // exactly ttl: still fresh
	srv.values["op://W/old/f"] = cachedValue{value: "o", fetchedAt: now.Add(-time.Hour - time.Second)}
	srv.values["op://W/gone/f"] = cachedValue{value: "g", fetchedAt: now.Add(-48 * time.Hour)}

	srv.evictExpired()
	if len(srv.values) != 1 {
		t.Fatalf("values after evict = %v, want only the fresh ref", srv.values)
	}
	if _, ok := srv.values["op://W/fresh/f"]; !ok {
		t.Errorf("fresh ref was evicted: %v", srv.values)
	}
	srv.evictExpired()
	if len(srv.values) != 1 {
		t.Errorf("second evictExpired changed the cache: %v", srv.values)
	}
}

// The real daemon runs the eviction ticker: a value older than the agent's
// TTL disappears from the cache without any request touching it.
func TestAgentDaemon_EvictsExpiredValues(t *testing.T) {
	oldInterval := evictInterval
	evictInterval = 10 * time.Millisecond
	t.Cleanup(func() { evictInterval = oldInterval })
	t.Setenv("OPLOAD_CACHE_TTL", "40ms")
	stubOpReads(t, map[string]string{"op://W/t/f": "s3cret"})
	_, daemonErr := startTestDaemon(t)
	t.Cleanup(func() {
		if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
			t.Errorf("stop: %v", err)
		}
		if err := <-daemonErr; err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	})

	resp, err := agentCall(agentRequest{Op: agentOpGet, Name: "TOKEN"}, false)
	if err != nil || resp.Value != "s3cret" {
		t.Fatalf("get = %+v, %v", resp, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st, err := agentCall(agentRequest{Op: agentOpStatus}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Status.Entries) != 1 {
			t.Fatalf("status entries = %+v", st.Status.Entries)
		}
		if st.Status.Entries[0].CachedAt == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("value still cached after 2s with a 40ms TTL: %+v", st.Status.Entries[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAgentStatus_CarriesTTL(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	srv.ttl = 90 * time.Second
	resp := srv.handle(agentRequest{Op: agentOpStatus})
	if !resp.OK || resp.Status == nil || resp.Status.TTLSeconds != 90 {
		t.Fatalf("status = %+v, want ttl_seconds 90", resp)
	}
	stubAgent(t, srv)
	var out strings.Builder
	if err := run([]string{"agent", "status"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "\nttl: 1m30s\n") {
		t.Errorf("status output lacks the ttl line:\n%s", out.String())
	}
}

func TestAgentStatus_PrintsTTLAfterProfile(t *testing.T) {
	writeTestProfile(t, "A=op://W/a/f")
	t.Setenv("OPLOAD_AUDIT_LOG", t.TempDir())
	stubAgent(t, newAgentServer(context.Background(), io.Discard))
	var out strings.Builder
	if err := run([]string{"agent", "status"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[1], "profile: ") || lines[2] != "ttl: 24h0m0s" {
		t.Errorf("status lines = %q, want profile: then ttl: 24h0m0s", lines)
	}
}

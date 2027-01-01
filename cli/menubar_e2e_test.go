package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptMenuBar answers the calls the menu bar flow needs: one vault holding one
// API credential.
func scriptMenuBar(t *testing.T) {
	t.Helper()
	const (
		vaultJSON = `{"id":"vlt1","name":"Work"}`
		itemJSON  = `"id":"itm1","title":"GitLab deploy token","category":"API_CREDENTIAL","vault":` + vaultJSON
		fieldJSON = `{"id":"credential","label":"token","type":"CONCEALED","value":"dummy-value"}`
	)
	t.Setenv(keyAccount, "work")
	stubOpCtx(t, func(_ context.Context, args ...string) ([]byte, error) {
		cmd := strings.Join(args[:min(2, len(args))], " ")
		switch {
		case cmd == "vault list":
			return []byte("[" + vaultJSON + "]"), nil
		case cmd == "item list":
			return []byte("[{" + itemJSON + "}]"), nil
		case cmd == "item get":
			return []byte("{" + itemJSON + `,"fields":[` + fieldJSON + "]}"), nil
		case len(args) == 2 && args[0] == "read":
			return []byte("dummy-value\n"), nil
		default:
			return nil, fmt.Errorf("fake: unexpected command %q", args[0])
		}
	})
}

// rawCall sends one JSON request to the agent and decodes its one-line answer,
// without the Go client types, so a test sees the wire format.
func rawCall(t *testing.T, sock string, req map[string]any) map[string]any {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial agent: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		t.Fatalf("%v: write request: %v", req["op"], err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("%v: read response: %v", req["op"], err)
	}
	var resp map[string]any
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("%v: decode response: %v", req["op"], err)
	}
	return resp
}

// TestMenuBarAgentEndToEnd drives the real daemon the way the menu bar app
// does: raw JSON over the socket.
func TestMenuBarAgentEndToEnd(t *testing.T) {
	scriptMenuBar(t)
	sock, daemonErr := startTestDaemon(t)
	t.Cleanup(func() {
		if _, err := agentCall(agentRequest{Op: agentOpStop}, false); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
		if err := <-daemonErr; err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	})
	profile := os.Getenv("OPLOAD_PROFILE")

	resp := rawCall(t, sock, map[string]any{"op": "status"})
	if resp["proto"] != float64(2) {
		t.Errorf("status: proto = %v, want 2", resp["proto"])
	}

	resp = rawCall(t, sock, map[string]any{
		"op": "add", "vault": "vlt1", "item": "itm1", "field": "credential",
		"name": "GITLAB_TOKEN", "profile": profile,
	})
	if resp["ok"] != true || resp["added"] != true {
		t.Errorf("add: ok = %v, added = %v, error = %v", resp["ok"], resp["added"], resp["error"])
	}

	resp = rawCall(t, sock, map[string]any{
		"op": "get", "name": "GITLAB_TOKEN", "profile": profile,
		"client_pid": 999999, "client_ppid": 999998, "client_pname": "liar",
	})
	if resp["value"] != "dummy-value" {
		t.Errorf("get: value is not the added field's, error = %v", resp["error"])
	}

	checkKernelCaller(t, os.Getenv("OPLOAD_AUDIT_LOG"))

	resp = rawCall(t, sock, map[string]any{"op": "clear", "source": "manual"})
	if cleared, _ := resp["cleared"].(float64); resp["ok"] != true || cleared < 1 {
		t.Errorf("clear: ok = %v, cleared = %v, error = %v", resp["ok"], resp["cleared"], resp["error"])
	}

	resp = rawCall(t, sock, map[string]any{"op": "status", "profile": profile})
	status, _ := resp["status"].(map[string]any)
	entries, _ := status["entries"].([]any)
	if len(entries) == 0 {
		t.Errorf("status after clear: no entries, error = %v", resp["error"])
	}
	for _, e := range entries {
		if entry, _ := e.(map[string]any); entry["fresh"] == true {
			t.Errorf("status after clear: %v is still fresh", entry["name"])
		}
	}
}

// checkKernelCaller reads the audit row of the `get` above and requires the
// identity of this process, not the one the request claimed.
func checkKernelCaller(t *testing.T, auditDir string) {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(auditDir, "access-*.log"))
	if err != nil {
		t.Fatalf("list audit logs: %v", err)
	}
	for _, path := range logs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read audit log: %v", err)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var row map[string]any
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatalf("decode audit line: %v", err)
			}
			if row["mode"] != "get" || row["item"] != "GITLAB_TOKEN" {
				continue
			}
			if row["pid"] != float64(os.Getpid()) {
				t.Errorf("audit: pid = %v, want %d", row["pid"], os.Getpid())
			}
			if actor, _ := row["actor"].(string); actor == "" {
				t.Errorf("audit: no actor")
			}
			if row["trace"] != "traced" && row["trace"] != "partly" {
				t.Errorf("audit: trace = %v, want traced or partly", row["trace"])
			}
			return
		}
	}
	t.Errorf("audit: no get row for GITLAB_TOKEN")
}

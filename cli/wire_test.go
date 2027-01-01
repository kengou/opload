package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// wireCall sends one raw request line to srv and returns the decoded reply.
func wireCall(t *testing.T, srv *agentServer, line string) map[string]any {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	go srv.handleConn(server)
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, line+"\n"); err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	data, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	var reply map[string]any
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return reply
}

func TestErrorCodeOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"not signed in", errNotSignedIn, "not_signed_in"},
		{"timeout", context.DeadlineExceeded, "timeout"},
		{"no profile", errNoProfile, "no_profile"},
		{"bad profile", badProfileError{errors.New("line 3")}, "bad_profile"},
		{"empty profile", errEmptyProfile, "empty_profile"},
		{"app missing", errAppMissing, "app_missing"},
		{"app unreachable", errAppUnreachable, "app_unreachable"},
		{"no account", errNoAccount, "no_account"},
		{"prompt open", errPromptOpen, "prompt_open"},
		{"bad settings", errBadSettings, "bad_settings"},
		{"start error", &startError{"some_code", errors.New("why")}, "some_code"},
		// its own code wins over what it wraps
		{"start error around a known one", &startError{startCodeBadSettings, errAppMissing}, "bad_settings"},
		{"shutdown", context.Canceled, "op_failed"},
		{"clear", errCleared, "cleared"},
		{"cancel", errCancelled, "cancelled"},
		{"cancel of a failed read", errors.Join(errNotSignedIn, errCancelled), "cancelled"},
		{"anything else", errors.New("no such item"), "op_failed"},
	} {
		if got := errorCodeOf(tc.err); got != tc.want {
			t.Errorf("%s: code = %q, want %q", tc.name, got, tc.want)
		}
		if got := errorCodeOf(fmt.Errorf("resolve A: %w", tc.err)); got != tc.want {
			t.Errorf("%s, wrapped: code = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Every request that needs a profile says by code why there is none.
func TestErrorCode_Profile(t *testing.T) {
	for _, op := range []string{agentOpGet, agentOpWarm, agentOpRefresh, agentOpExport} {
		for content, want := range map[string]string{
			"":                  "no_profile", // the file is removed
			"# nothing":         "empty_profile",
			"A=not-a-reference": "bad_profile",
		} {
			srv := newTestServer(t, content)
			if content == "" {
				if err := os.Remove(os.Getenv("OPLOAD_PROFILE")); err != nil {
					t.Fatal(err)
				}
			}
			resp := srv.handle(agentRequest{Op: op, Name: "A"})
			if resp.OK || resp.Error == "" || resp.ErrorCode != want {
				t.Errorf("%s: ok = %v, error = %q, code = %q, want %q", op, resp.OK, resp.Error, resp.ErrorCode, want)
			}
		}
	}
}

// The cause of a failed read reaches the client as a code, in the reply and per
// entry.
func TestErrorCode_FailedRead(t *testing.T) {
	for want, cause := range map[string]error{
		"not_signed_in": errNotSignedIn,
		"timeout":       fmt.Errorf("op read: no answer: %w", context.DeadlineExceeded),
		"app_missing":   errAppMissing,
		"op_failed":     errors.New("no such item"),
	} {
		stubOp(t, func(...string) ([]byte, error) { return nil, cause })
		for _, op := range []string{agentOpGet, agentOpWarm, agentOpRefresh, agentOpExport} {
			srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
			srv.logOut = io.Discard
			resp := srv.handle(agentRequest{Op: op, Name: "A"})
			if resp.OK || resp.ErrorCode != want || !strings.Contains(resp.Error, cause.Error()) {
				t.Errorf("%s: ok = %v, error = %q, code = %q, want %q", op, resp.OK, resp.Error, resp.ErrorCode, want)
			}
			if op == agentOpGet {
				continue
			}
			if resp.Failed != 2 {
				t.Errorf("%s: failed = %d, want 2", op, resp.Failed)
			}
			for _, name := range []string{"A", "B"} {
				if resp.ErrorCodes[name] != want || !strings.Contains(resp.Errors[name], cause.Error()) {
					t.Errorf("%s: %s: code = %q, error = %q, want %q", op, name, resp.ErrorCodes[name], resp.Errors[name], want)
				}
			}
		}
	}
}

func TestErrorCode_UnknownNameAndOp(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f")
	if resp := srv.handle(agentRequest{Op: agentOpGet, Name: "NOPE"}); resp.ErrorCode != "unknown_name" {
		t.Errorf("get NOPE: code = %q", resp.ErrorCode)
	}
	if resp := srv.handle(agentRequest{Op: "frobnicate"}); resp.ErrorCode != "unknown_op" {
		t.Errorf("frobnicate: code = %q", resp.ErrorCode)
	}
}

// Entries a batch skipped are reported too, naming the entry that stopped it.
func TestErrorCode_PartialBatchListsEveryFailure(t *testing.T) {
	stubOp(t, func(args ...string) ([]byte, error) {
		if args[1] == "op://W/good/f" {
			return []byte("dummy-value\n"), nil
		}
		return nil, errors.New("no such item")
	})
	for _, op := range []string{agentOpWarm, agentOpRefresh, agentOpExport} {
		srv := newTestServer(t, "GOOD=op://W/good/f", "GONE=op://W/gone/f", "LOST=op://W/lost/f")
		srv.logOut = io.Discard
		resp := srv.handle(agentRequest{Op: op})
		if !resp.OK || resp.Error != "" || resp.ErrorCode != "" || resp.Failed != 2 {
			t.Errorf("%s: ok = %v, error = %q, code = %q, failed = %d", op, resp.OK, resp.Error, resp.ErrorCode, resp.Failed)
		}
		if len(resp.Errors) != 2 || len(resp.ErrorCodes) != 2 {
			t.Errorf("%s: errors = %v, codes = %v, want the two failed entries", op, resp.Errors, resp.ErrorCodes)
		}
		for _, name := range []string{"GONE", "LOST"} {
			if resp.ErrorCodes[name] != "op_failed" || resp.Errors[name] != "no such item" {
				t.Errorf("%s: %s: code = %q, error = %q", op, name, resp.ErrorCodes[name], resp.Errors[name])
			}
		}
	}
}

// When every read fails, the reply names the cause instead of guessing at the
// sign-in: the failure that stopped the batch, else the first one.
func TestErrorCode_WarmAllFailedNamesTheCause(t *testing.T) {
	srv := newTestServer(t, "A=op://W/a/f", "B=op://W/b/f")
	srv.logOut = io.Discard
	stubOp(t, func(args ...string) ([]byte, error) { return nil, errors.New("no such item " + args[1]) })
	resp := srv.handle(agentRequest{Op: agentOpWarm})
	if want := "loading failed for all 2 entries: no such item op://W/a/f"; resp.OK || resp.Error != want {
		t.Errorf("error = %q, want %q", resp.Error, want)
	}
	if resp.ErrorCode != "op_failed" {
		t.Errorf("code = %q, want op_failed", resp.ErrorCode)
	}

	stubOp(t, func(args ...string) ([]byte, error) {
		if args[1] == "op://W/b/f" {
			return nil, errNotSignedIn
		}
		return nil, errors.New("no such item")
	})
	for _, op := range []string{agentOpWarm, agentOpRefresh} {
		resp = srv.handle(agentRequest{Op: op})
		if resp.ErrorCode != "not_signed_in" || !strings.Contains(resp.Error, errNotSignedIn.Error()) {
			t.Errorf("%s: error = %q, code = %q, want the failure that stopped the batch", op, resp.Error, resp.ErrorCode)
		}
	}
}

func TestWire_EveryReplyHasProtoAndCounts(t *testing.T) {
	stubOpReads(t, map[string]string{"op://W/a/f": "dummy-value"})
	for line, wantCode := range map[string]any{
		`{"op":"get","name":"A"}`:    nil,
		`{"op":"get","name":"NOPE"}`: "unknown_name",
		`{"op":"warm"}`:              nil,
		`{"op":"export"}`:            nil,
		`{"op":"status"}`:            nil,
		`{"op":"refresh"}`:           nil,
		`{"op":"cancel"}`:            nil,
		`{"op":"stop"}`:              nil,
		`{"op":"remove"}`:            "bad_request",
		`{"op":"rename"}`:            "bad_request",
		`{"op":"frobnicate"}`:        "unknown_op",
		`{"op":`:                     "bad_request",
		`{"op":7}`:                   "bad_request",
	} {
		srv := newTestServer(t, "A=op://W/a/f")
		reply := wireCall(t, srv, line)
		if reply["proto"] != float64(2) {
			t.Errorf("%s: proto = %v, want 2", line, reply["proto"])
		}
		if reply["error_code"] != wantCode {
			t.Errorf("%s: error_code = %v, want %v", line, reply["error_code"], wantCode)
		}
		for _, field := range []string{"warmed", "failed"} {
			if _, ok := reply[field].(float64); !ok {
				t.Errorf("%s: no %s", line, field)
			}
		}
	}
}

// The line sent when a reply cannot be encoded has the shape of any other.
func TestWire_MarshalFailureReply(t *testing.T) {
	want, err := json.Marshal(agentResponse{Proto: protoVersion, Error: "marshal response failed", ErrorCode: "internal"})
	if err != nil {
		t.Fatal(err)
	}
	if marshalFailureReply != string(want) {
		t.Errorf("reply = %s, want %s", marshalFailureReply, want)
	}
}

// The restart hint goes by the code; only an agent without codes is judged by
// its text.
func TestWire_UnknownOpHint(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		wantHint    bool
	}{
		{"version 1", `{"ok":false,"error":"unknown op \"x\""}`, true},
		{"version 1, other error", `{"ok":false,"error":"no such thing"}`, false},
		{"version 2", `{"ok":false,"proto":2,"error":"reworded","error_code":"unknown_op"}`, true},
		{"version 2, other code", `{"ok":false,"proto":2,"error":"unknown op in a title","error_code":"op_failed"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := dialAgent
			t.Cleanup(func() { dialAgent = old })
			dialAgent = func() (net.Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					if _, err := bufio.NewReader(server).ReadBytes('\n'); err == nil {
						io.WriteString(server, tc.reply+"\n") //nolint:errcheck // test pipe
					}
				}()
				return client, nil
			}
			_, err := agentCall(agentRequest{Op: "x"}, false)
			if err == nil {
				t.Fatal("no error")
			}
			if got := strings.Contains(err.Error(), "opload agent stop"); got != tc.wantHint {
				t.Errorf("err = %v, want hint = %v", err, tc.wantHint)
			}
		})
	}
}

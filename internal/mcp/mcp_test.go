package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

func TestMain(m *testing.M) {
	if os.Getenv("FAKE_MCP") == "fail_stderr" {
		fmt.Fprintln(os.Stderr, "missing API token")
		os.Exit(1)
	}
	if os.Getenv("FAKE_MCP") == "1" { // the test binary doubles as a stdio MCP server
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			var req map[string]any
			json.Unmarshal(sc.Bytes(), &req)
			if out := fakeReply(req); out != nil {
				os.Stdout.Write(append(out, '\n'))
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeReply(req map[string]any) []byte {
	id, ok := req["id"]
	if !ok {
		return nil
	}
	var result any
	switch req["method"] {
	case "initialize":
		result = map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
	case "tools/list":
		result = map[string]any{"tools": []any{map[string]any{
			"name": "echo", "description": "Echo text",
			"inputSchema": map[string]any{"type": "object", "required": []string{"text"}, "properties": map[string]any{"text": map[string]any{"type": "string"}}},
			"annotations": map[string]any{"readOnlyHint": true},
		}}}
	case "tools/call":
		args := req["params"].(map[string]any)["arguments"].(map[string]any)
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": fmt.Sprint("echo: ", args["text"])}}}
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	return out
}

func checkEchoTool(t *testing.T, ts []*tools.Tool) {
	t.Helper()
	if len(ts) != 1 || ts[0].Name != "mcp__fake__echo" || !ts[0].ReadOnly {
		t.Fatalf("tools: %+v", ts)
	}
	for _, raw := range []string{`{}`, `{"text":null}`, `{"text":false}`} {
		if _, err := ts[0].Prepare(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted invalid tool arguments: %s", raw)
		}
	}
	call, err := ts[0].Prepare(json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := call.Run(t.Context())
	if err != nil || out != "echo: hi" {
		t.Fatalf("call: %q %v", out, err)
	}
}

func TestStdio(t *testing.T) {
	c, ts, err := Connect(context.Background(), "fake", Server{Command: os.Args[0], Env: map[string]string{"FAKE_MCP": "1"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkEchoTool(t, ts)
}

func TestHTTP(t *testing.T) {
	var deleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted.Store(r.Header.Get("Mcp-Session-Id") == "s1")
			return
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["method"] != "initialize" && r.Header.Get("Mcp-Session-Id") != "s1" {
			http.Error(w, "missing session", 400)
			return
		}
		w.Header().Set("Mcp-Session-Id", "s1")
		out := fakeReply(req)
		switch {
		case out == nil:
			w.WriteHeader(http.StatusAccepted)
		case req["method"] == "tools/call": // answer over SSE, preceded by a notification
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", out)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write(out)
		}
	}))
	defer srv.Close()
	c, ts, err := Connect(context.Background(), "fake", Server{URL: srv.URL}, "test")
	if err != nil {
		t.Fatal(err)
	}
	checkEchoTool(t, ts)
	c.Close()
	c.Close() // idempotent
	if !deleted.Load() {
		t.Error("Close did not end the HTTP session")
	}
}

func TestConnectValidationAndToolDedupe(t *testing.T) {
	if _, _, err := Connect(context.Background(), "empty", Server{}, "test"); err == nil {
		t.Error("expected error when both command and url are empty")
	}
	seen := map[string]bool{}
	long := "mcp__srv__" + strings.Repeat("a", 80)
	n1 := UniqueToolName(long, seen)
	n2 := UniqueToolName(long, seen)
	if len(n1) != 64 || len(n2) != 64 || n1 == n2 {
		t.Errorf("dedupe failed: %q vs %q", n1, n2)
	}
}

func TestPaginationCycleGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			w.Write(fakeReply(req))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			out, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"tools": []any{}, "nextCursor": "same-cursor"},
			})
			w.Write(out)
		}
	}))
	defer srv.Close()
	if _, _, err := Connect(context.Background(), "loopy", Server{URL: srv.URL}, "test"); err == nil || !strings.Contains(err.Error(), "repeated pagination cursor") {
		t.Errorf("expected cycle error, got %v", err)
	}
}

func TestStdioStderrIncludedOnExit(t *testing.T) {
	_, _, err := Connect(context.Background(), "bad", Server{Command: os.Args[0], Env: map[string]string{"FAKE_MCP": "fail_stderr"}}, "test")
	if err == nil || !strings.Contains(err.Error(), "missing API token") {
		t.Errorf("expected stderr diagnostics in error, got %v", err)
	}
}

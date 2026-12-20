// Package llmtest provides a scripted fake chat completions server for tests.
package llmtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/llm"
)

// SSE encodes chunks as a server-sent event stream terminated by [DONE].
func SSE(chunks ...any) string {
	var b strings.Builder
	for _, c := range chunks {
		data, _ := json.Marshal(c)
		fmt.Fprintf(&b, "data: %s\n\n", data)
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func TextDelta(s string) any {
	return map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": s}}}}
}

func ToolDelta(i int, id, name, args string) any {
	call := map[string]any{"index": i, "id": id, "function": map[string]any{"name": name, "arguments": args}}
	return map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{call}}}}}
}

// Server serves scripted streaming responses; handle gets the 1-based request number.
func Server(t testing.TB, handle func(n int, req llm.ChatRequest) string) *llm.Client {
	return StreamServer(t, func(n int, req llm.ChatRequest, w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, handle(n, req))
	})
}

// StreamServer allows a fixture to flush individual events and await cancellation.
func StreamServer(t testing.TB, handle func(n int, req llm.ChatRequest, w http.ResponseWriter, r *http.Request)) *llm.Client {
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.ChatRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		n++
		i := n
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		handle(i, req, w, r)
	}))
	t.Cleanup(srv.Close)
	return &llm.Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 2}
}

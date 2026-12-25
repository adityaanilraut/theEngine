package llm

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestModelRedirectStaysOnOriginalServer(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("forwarded a model request to another origin")
	}))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/local/chat/completions":
			http.Redirect(w, r, "/model", http.StatusTemporaryRedirect)
		case "/model":
			if r.Header.Get("Authorization") != "Bearer dummy-key" || r.Method != http.MethodPost {
				t.Error("same-origin redirect lost credentials or method")
			}
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
		default:
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	c := &Client{BaseURL: server.URL, APIKey: "dummy-key"}
	if _, _, err := c.ChatStream(t.Context(), ChatRequest{}, nil, nil); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("expected a rejected redirect, got %v", err)
	}
	c.BaseURL += "/local"
	if msg, _, err := c.ChatStream(t.Context(), ChatRequest{}, nil, nil); err != nil || msg.Content != "ok" {
		t.Fatalf("same-origin redirect: msg=%q err=%v", msg.Content, err)
	}
}

func TestRetry(t *testing.T) {
	prevBase := retryBase
	retryBase = time.Millisecond
	t.Cleanup(func() { retryBase = prevBase })
	var mu sync.Mutex
	calls, failWith := 0, 503
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if failWith != 0 {
			http.Error(w, "failed", failWith)
			if failWith == 503 {
				failWith = 0
			}
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 3}
	msg, _, err := c.ChatStream(context.Background(), ChatRequest{}, nil, nil)
	if err != nil || msg.Content != "ok" || calls != 2 {
		t.Fatalf("msg=%q err=%v calls=%d", msg.Content, err, calls)
	}
	mu.Lock()
	calls, failWith = 0, 400 // client errors are not retried
	mu.Unlock()
	if _, _, err := c.ChatStream(context.Background(), ChatRequest{}, nil, nil); err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestParseRetryAfter(t *testing.T) {
	if d := parseRetryAfter(" 7 "); d != 7*time.Second {
		t.Errorf("seconds: %v", d)
	}
	if d := parseRetryAfter("-5"); d != 0 {
		t.Errorf("negative seconds: %v", d)
	}
	if d := parseRetryAfter(time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)); d < 59*time.Minute {
		t.Errorf("date: %v", d)
	}
	if d := parseRetryAfter(""); d != 0 {
		t.Errorf("empty: %v", d)
	}
}

func TestStreamToolCallsReusedAndSparseIndex(t *testing.T) {
	sse := "" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"","function":{"arguments":"\"a.go\"}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c2","function":{"name":"bash","arguments":"{\"command\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"","function":{"arguments":"\"ls\"}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":999999,"id":"c3","function":{"name":"list_dir","arguments":"{}"}}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	msg, _, err := readStreamProgress(strings.NewReader(sse), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.ToolCalls) != 3 {
		t.Fatalf("got %d tool calls: %+v", len(msg.ToolCalls), msg.ToolCalls)
	}
	if msg.ToolCalls[0].ID != "c1" || msg.ToolCalls[0].Function.Arguments != `{"path":"a.go"}` {
		t.Errorf("call 0 corrupted: %+v", msg.ToolCalls[0])
	}
	if msg.ToolCalls[1].ID != "c2" || msg.ToolCalls[1].Function.Arguments != `{"command":"ls"}` {
		t.Errorf("call 1 corrupted: %+v", msg.ToolCalls[1])
	}
	if msg.ToolCalls[2].ID != "c3" || msg.ToolCalls[2].Function.Name != "list_dir" {
		t.Errorf("call 2 corrupted: %+v", msg.ToolCalls[2])
	}
}

func TestGeneratedToolIDDoesNotCollide(t *testing.T) {
	sse := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{}"}},{"index":1,"id":"call_0","function":{"name":"read","arguments":"{}"}}]}}]}` + "\n\ndata: [DONE]\n\n"
	msg, _, err := readStreamProgress(strings.NewReader(sse), nil, nil, nil)
	if err != nil || len(msg.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v, %v", msg.ToolCalls, err)
	}
	if msg.ToolCalls[0].ID == "" || msg.ToolCalls[0].ID == msg.ToolCalls[1].ID || msg.ToolCalls[1].ID != "call_0" {
		t.Fatalf("tool IDs are missing, ambiguous or changed: %+v", msg.ToolCalls)
	}
}

func TestStreamDoneLeavesBodyUnread(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
	trailing := strings.NewReader("unrelated trailing bytes")
	msg, _, err := readStreamProgress(io.MultiReader(strings.NewReader(sse), trailing), nil, nil, nil)
	if err != nil || msg.Content != "ok" {
		t.Fatalf("completion = %q, %v", msg.Content, err)
	}
	if int64(trailing.Len()) != trailing.Size() {
		t.Error("stream reader continued reading after [DONE]")
	}
}

func TestStreamFinishReasonAllowsEOFWithoutDone(t *testing.T) {
	sse := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}` + "\n\n"
	msg, usage, err := readStreamProgress(strings.NewReader(sse), nil, nil, nil)
	if err != nil || msg.Content != "ok" || msg.FinishReason != "stop" || usage.CompletionTokens != 2 {
		t.Fatalf("completion = %+v, usage = %+v, error = %v", msg, usage, err)
	}
}

func TestHTTP200JSONResponse(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if mode == "err" {
			io.WriteString(w, `{"error":{"message":"upstream failed"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hello json"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 0}
	var streamed string
	msg, usage, err := c.ChatStream(context.Background(), ChatRequest{}, func(s string) { streamed += s }, nil)
	if err != nil || msg.Content != "hello json" || streamed != "hello json" || usage.PromptTokens != 5 {
		t.Fatalf("json completion: msg=%+v usage=%+v streamed=%q err=%v", msg, usage, streamed, err)
	}
	mode = "err"
	if _, _, err := c.ChatStream(context.Background(), ChatRequest{}, nil, nil); err == nil {
		t.Fatal("expected error for HTTP 200 JSON error body")
	}
}

func TestReasoningEffortNoneFallback(t *testing.T) {
	var mu sync.Mutex
	var efforts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		efforts = append(efforts, req.ReasoningEffort)
		mu.Unlock()
		if len(req.Tools) > 0 && req.ReasoningEffort != "none" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Function tools with reasoning_effort are not supported for gpt-6-luna in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'.","type":"invalid_request_error","param":"reasoning_effort"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi!\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 0}
	req := ChatRequest{Model: "gpt-6-luna", Tools: []ToolDef{{Type: "function", Function: FunctionDef{Name: "read"}}}}
	msg, _, err := c.ChatStream(context.Background(), req, nil, nil)
	if err != nil || msg.Content != "hi!" {
		t.Fatalf("first call: msg=%q err=%v", msg.Content, err)
	}
	// Second call should proactively send reasoning_effort="none" without another 400.
	msg, _, err = c.ChatStream(context.Background(), req, nil, nil)
	if err != nil || msg.Content != "hi!" {
		t.Fatalf("second call: msg=%q err=%v", msg.Content, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(efforts, ","); got != ",none,none" {
		t.Errorf("reasoning_effort sequence = %q, want %q", got, ",none,none")
	}
}

func TestStreamOptionsFallback(t *testing.T) {
	var mu sync.Mutex
	var hadOpts []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		json.NewDecoder(r.Body).Decode(&raw)
		_, ok := raw["stream_options"]
		mu.Lock()
		hadOpts = append(hadOpts, ok)
		mu.Unlock()
		if ok {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Unknown parameter: 'stream_options'"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 0}
	for range 2 {
		msg, _, err := c.ChatStream(context.Background(), ChatRequest{Model: "m"}, nil, nil)
		if err != nil || msg.Content != "ok" {
			t.Fatalf("ChatStream = %q, %v", msg.Content, err)
		}
	}
	if len(hadOpts) != 3 || !hadOpts[0] || hadOpts[1] || hadOpts[2] {
		t.Errorf("stream_options sequence = %v, want [true false false]", hadOpts)
	}
}

func TestStreamReasoningContentAndFinishReason(t *testing.T) {
	sse := "" +
		`data: {"choices":[{"delta":{"reasoning_content":"think "}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"reasoning_content":"more","content":"ans"},"finish_reason":"length"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	var streamed, reasoned strings.Builder
	msg, _, err := readStreamProgress(strings.NewReader(sse), func(s string) { streamed.WriteString(s) }, func(s string) { reasoned.WriteString(s) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != "ans" || streamed.String() != "ans" || reasoned.String() != "think more" || msg.ReasoningContent != "think more" || msg.FinishReason != "length" {
		t.Errorf("unexpected stream parse: %+v streamed=%q reasoned=%q", msg, streamed.String(), reasoned.String())
	}
}

func TestPromptCacheKeyFallbackAndCachedTokens(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		json.NewDecoder(r.Body).Decode(&raw)
		k, _ := raw["prompt_cache_key"].(string)
		mu.Lock()
		keys = append(keys, k)
		mu.Unlock()
		if k != "" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Unknown parameter: 'prompt_cache_key'"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":800}}}`+"\n\n"+
			"data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 0}
	for range 2 {
		msg, usage, err := c.ChatStream(context.Background(), ChatRequest{Model: "m", PromptCacheKey: "sess-1"}, nil, nil)
		if err != nil || msg.Content != "ok" || usage.CachedTokens() != 800 {
			t.Fatalf("ChatStream = %q, usage=%+v, err=%v", msg.Content, usage, err)
		}
	}
	if got := strings.Join(keys, ","); got != "sess-1,," {
		t.Errorf("prompt_cache_key sequence = %q, want %q", got, "sess-1,,")
	}
	if u := (Usage{PromptCacheHitTokens: 512}); u.CachedTokens() != 512 {
		t.Errorf("DeepSeek fallback CachedTokens() = %d, want 512", u.CachedTokens())
	}
}

func TestMessageMultimodalJSON(t *testing.T) {
	// Plain text message marshals content as a string.
	plain := Message{Role: "user", Content: "hello"}
	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"content":"hello"`) {
		t.Fatalf("expected string content, got: %s", raw)
	}
	var plainOut Message
	if err := json.Unmarshal(raw, &plainOut); err != nil {
		t.Fatal(err)
	}
	if plainOut.Content != "hello" || len(plainOut.Images) != 0 {
		t.Fatalf("plain round-trip = %+v", plainOut)
	}

	// Message with images marshals content as an OpenAI content-part array.
	multi := Message{
		Role:    "user",
		Content: "describe this",
		Images:  []Image{{MIMEType: "image/png", Data: "iVBORw0KGgo="}},
	}
	raw, err = json.Marshal(multi)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"type":"image_url"`) || !strings.Contains(string(raw), `"data:image/png;base64,iVBORw0KGgo="`) {
		t.Fatalf("expected multimodal content parts, got: %s", raw)
	}
	var multiOut Message
	if err := json.Unmarshal(raw, &multiOut); err != nil {
		t.Fatal(err)
	}
	if multiOut.Content != "describe this" || len(multiOut.Images) != 1 || multiOut.Images[0].MIMEType != "image/png" || multiOut.Images[0].Data != "iVBORw0KGgo=" {
		t.Fatalf("multimodal round-trip = %+v", multiOut)
	}
}

func TestRequestErrorSummaries(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&apiError{status: 429}, "rate limiting"},
		{&apiError{status: 400, body: "context_length_exceeded"}, "Context too large"},
		{&apiError{status: 400, body: "unsupported option"}, "model settings"},
		{&url.Error{Err: x509.UnknownAuthorityError{}}, "TLS verification failed"},
		{&url.Error{Err: &net.DNSError{Name: "invalid"}}, "DNS"},
		{&url.Error{Err: context.DeadlineExceeded}, "timed out"},
	} {
		if got, ok := ErrorSummary(tc.err); !ok || !strings.Contains(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTLSErrorNotRetried(t *testing.T) {
	calls := 0
	c := &Client{
		BaseURL:    "https://example.invalid/v1",
		MaxRetries: 3,
		HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return nil, x509.UnknownAuthorityError{}
		})},
	}
	if _, _, err := c.ChatStream(t.Context(), ChatRequest{Model: "m"}, nil, nil); err == nil {
		t.Fatal("expected TLS error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retries on x509 error)", calls)
	}
}

func TestOpenRouterRateLimits(t *testing.T) {
	reset := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
	for _, tc := range []struct {
		name, body, retryAfter, want string
		retries                      int
	}{
		{"daily", `{"error":{"message":"Rate limit exceeded: free-models-per-day"}}`, "", "daily free-model quota", 3},
		{"upstream", `{"error":{"metadata":{"raw":"private data temporarily rate-limited upstream"}}}`, "", "/model openrouter/free", 0},
		{"reset", `{"error":{"metadata":{"headers":{"X-RateLimit-Reset":"` + reset + `"}}}}`, "", "Retry in ", 3},
		{"retry after", "private data", "120", "Retry in 2m", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Client{BaseURL: "https://openrouter.ai/api/v1", MaxRetries: tc.retries,
				HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {tc.retryAfter}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})}}
			ctx := WithRetryCallback(t.Context(), func(int, time.Duration, error) { t.Fatal("unexpected retry") })
			_, _, err := c.ChatStream(ctx, ChatRequest{Model: "test:free"}, nil, nil)
			got, ok := ErrorSummary(err)
			if !ok || !strings.Contains(got, tc.want) || strings.Contains(got, "private data") {
				t.Fatalf("summary %q, want %q", got, tc.want)
			}
		})
	}
}

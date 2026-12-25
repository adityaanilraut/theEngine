package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func lunaRequest(effort string) ChatRequest {
	return ChatRequest{
		Model: "gpt-6-luna", ReasoningEffort: effort, PromptCacheKey: "session", MaxTokens: 1024,
		Messages: []Message{{Role: "system", Content: "help"}, {Role: "user", Content: "hi"}},
		Tools: []ToolDef{{Type: "function", Function: FunctionDef{
			Name: "read", Description: "Read a file", Parameters: map[string]any{"type": "object"},
		}}},
	}
}

func TestLunaThinkingWithTools(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/v1/chat/completions" {
			var req ChatRequest
			json.NewDecoder(r.Body).Decode(&req)
			if req.ReasoningEffort != "none" {
				http.Error(w, `{"error":{"message":"Function tools with reasoning_effort are not supported for gpt-6-luna in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'."}}`, 400)
				return
			}
			io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"hi"}}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		var req struct {
			Reasoning   map[string]string
			Tools       []map[string]any
			Input       []map[string]any
			Stream      bool
			Store       *bool
			Cache       string `json:"prompt_cache_key"`
			Limit       int    `json:"max_output_tokens"`
			ChatOptions any    `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if !req.Stream || req.Store == nil || *req.Store || req.Limit != 1024 || req.Cache != "session" || req.ChatOptions != nil ||
			len(req.Tools) != 1 || req.Tools[0]["name"] != "read" || req.Tools[0]["strict"] != false || req.Tools[0]["parameters"] == nil {
			t.Errorf("bad responses request: %+v", req)
		}
		if len(req.Input) == 2 {
			if req.Reasoning["effort"] != "low" || req.Input[1]["content"] != "hi" {
				t.Errorf("lost thinking or prompt: %+v", req)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"type":"response.output_item.added","item":{"type":"function_call"}}

data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","summary":[],"encrypted_content":"opaque"},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{}"}],"usage":{"input_tokens":123,"input_tokens_details":{"cached_tokens":42},"output_tokens":9}}}

`)
			return
		}
		if req.Reasoning["effort"] != "low" || len(req.Input) != 5 || req.Input[2]["encrypted_content"] != "opaque" || req.Input[3]["call_id"] != "call_1" ||
			req.Input[4]["type"] != "function_call_output" || req.Input[4]["call_id"] != "call_1" || req.Input[4]["output"] != "result" {
			t.Errorf("lost tool history: %+v", req)
		}
		io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}

`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", HTTP: srv.Client()}
	if _, _, err := c.ChatStream(t.Context(), lunaRequest("none"), nil, nil); err != nil {
		t.Fatal(err)
	}
	req := lunaRequest("low")
	starts := 0
	msg, usage, err := c.ChatStream(WithToolStart(t.Context(), func() { starts++ }), req, nil, nil)
	if err != nil || starts != 1 || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "call_1" ||
		usage.PromptTokens != 123 || usage.CachedTokens() != 42 || usage.CompletionTokens != 9 {
		t.Fatalf("tool call = %+v starts=%d usage=%+v err=%v", msg, starts, usage, err)
	}
	req.Messages = append(req.Messages, msg, Message{Role: "tool", ToolCallID: "call_1", Content: "result"})
	var streamed string
	msg, _, err = c.ChatStream(t.Context(), req, func(s string) { streamed += s }, nil)
	if err != nil || msg.Content != "ok" || streamed != "ok" {
		t.Fatalf("reply = %+v streamed=%q err=%v", msg, streamed, err)
	}
	if _, _, err := c.ChatStream(t.Context(), lunaRequest("none"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths, ","); got != "/v1/chat/completions,/v1/chat/completions,/v1/responses,/v1/responses,/v1/chat/completions" {
		t.Fatalf("unexpected request sequence: %s", got)
	}
}

func TestLunaOpenAIRouting(t *testing.T) {
	c := &Client{BaseURL: "https://api.openai.com/v1/"}
	for _, tc := range []struct {
		model, effort string
		tools         bool
		want          string
	}{
		{"gpt-6-luna", "", true, "/responses"},
		{"gpt-6-luna", "none", true, "/chat/completions"},
		{"gpt-6-luna", "low", true, "/responses"},
		{"gpt-6-luna", "medium", true, "/responses"},
		{"gpt-6-luna", "high", true, "/responses"},
		{"gpt-6-luna", "low", false, "/chat/completions"},
		{"gpt-6.1-terra", "", true, "/responses"},
		{"gpt-6.1-terra", "medium", true, "/responses"},
		{"gpt-6.1-terra", "none", true, "/chat/completions"},
		{"gpt-6.1-terra", "medium", false, "/chat/completions"},
		{"gpt-6", "low", true, "/responses"},
		{"gpt-60-other", "low", true, "/chat/completions"},
		{"other", "low", true, "/chat/completions"},
	} {
		req := modelRequest{ChatRequest: lunaRequest(tc.effort), path: "/chat/completions"}
		req.Model = tc.model
		if !tc.tools {
			req.Tools = nil
		}
		c.applyCompat(&req)
		if req.path != tc.want || req.ReasoningEffort != tc.effort {
			t.Errorf("%+v: path %s, effort %q", tc, req.path, req.ReasoningEffort)
		}
	}
}

func TestResponsesHistoryFromChat(t *testing.T) {
	req := lunaRequest("medium")
	req.Messages[1].Images = []Image{{MIMEType: "image/png", Data: "abc"}}
	req.Messages = append(req.Messages,
		Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Function: FunctionCall{Name: "read", Arguments: "{}"}}}},
		Message{Role: "tool", ToolCallID: "c1", Content: "result"},
		Message{Role: "assistant", Content: "ok"},
		Message{Role: "user", Content: "next"},
	)
	body, err := responsesBody(req, true)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct{ Input []map[string]any }
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	in := wire.Input
	if len(in) != 6 || in[2]["type"] != "function_call" || in[2]["call_id"] != "c1" || in[2]["name"] != "read" ||
		in[3]["call_id"] != "c1" || in[4]["content"] != "ok" || in[5]["content"] != "next" ||
		!strings.Contains(string(body), `"image_url":"data:image/png;base64,abc"`) {
		t.Fatalf("bad chat history conversion: %s", body)
	}
}

func TestResponsesIncompleteCallsNeverRun(t *testing.T) {
	for _, data := range []string{
		`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"c","name":"write","arguments":"{}"}}`,
		`data: {"type":"response.failed","response":{"status":"failed","error":{"message":"bad request"}}}`,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","name":"write","arguments":"{}"}]}}`,
	} {
		msg, _, err := readResponse(strings.NewReader(data), false, nil, nil)
		if err == nil || len(msg.ToolCalls) > 0 {
			t.Errorf("accepted invalid response: %s", data)
		}
	}
	data := `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"c","name":"write","arguments":"{}"}]}`
	msg, _, err := readResponse(strings.NewReader(data), true, nil, nil)
	if err != nil || msg.FinishReason != "length" || len(msg.ToolCalls) > 0 {
		t.Fatalf("truncated response = %+v, %v", msg, err)
	}
}

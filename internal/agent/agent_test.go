package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func last(msgs []llm.Message) llm.Message { return msgs[len(msgs)-1] }

func TestToolLoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.txt")
	quoted, _ := json.Marshal(path)
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(
				llmtest.TextDelta("Working"),
				llmtest.ToolDelta(0, "c1", "write_file", `{"path":`+string(quoted)+`,`),
				llmtest.ToolDelta(0, "", "", `"content":"hi"}`),
				llmtest.ToolDelta(1, "c2", "bash", `{"command":"echo hello"}`),
				map[string]any{"choices": []any{}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 10}},
			)
		default:
			msgs := req.Messages
			a, b := msgs[len(msgs)-2], msgs[len(msgs)-1]
			if a.ToolCallID != "c1" || !strings.Contains(a.Content, "wrote 2 bytes") {
				t.Errorf("bad write_file result: %+v", a)
			}
			if b.ToolCallID != "c2" || strings.TrimSpace(b.Content) != "hello" {
				t.Errorf("bad bash result: %+v", b)
			}
			return llmtest.SSE(llmtest.TextDelta("do"), llmtest.TextDelta("ne"))
		}
	})
	var streamed strings.Builder
	a := &Agent{LLM: client, Model: "m", Tools: tools.Native(), Perm: &permissions.Permissions{Mode: permissions.Allow},
		Messages: []llm.Message{{Role: "system", Content: "sys"}}, OnEvent: func(e Event) {
			if e.Kind == TextDelta {
				streamed.WriteString(e.Text)
			}
		}}
	out, err := a.Run(context.Background(), "go")
	if err != nil || out != "done" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if streamed.String() != "Workingdone" {
		t.Errorf("streamed %q", streamed.String())
	}
	if data, _ := os.ReadFile(path); string(data) != "hi" {
		t.Errorf("file content %q", data)
	}
	if got := len(a.Messages); got != 6 { // system, user, assistant, tool, tool, assistant
		t.Errorf("got %d messages", got)
	}
	if a.usage != 110 {
		t.Errorf("usage %d", a.usage)
	}
}

func TestIncompleteStreamDoesNotRunTools(t *testing.T) {
	for _, tc := range []struct{ name, tail, want string }{
		{"disconnect", "", io.ErrUnexpectedEOF.Error()},
		{"bad event", "data: {broken\n\ndata: [DONE]\n\n", "invalid completion stream event"},
		{"filtered", "data: {\"choices\":[{\"finish_reason\":\"content_filter\"}]}\n\ndata: [DONE]\n\n", "provider content filter"},
		{"missing tool name", llmtest.SSE(llmtest.ToolDelta(1, "incomplete", "", `{}`)), "missing function name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := llmtest.Server(t, func(int, llm.ChatRequest) string {
				stream := llmtest.SSE(llmtest.ToolDelta(0, "call", "mark", `{}`))
				return strings.TrimSuffix(stream, "data: [DONE]\n\n") + tc.tail
			})
			client.MaxRetries = 0
			ran := false
			mark := &tools.Tool{Name: "mark", Run: func(context.Context, json.RawMessage) (string, error) {
				ran = true
				return "ok", nil
			}}
			a := &Agent{LLM: client, Tools: []*tools.Tool{mark}, Messages: []llm.Message{{Role: "system"}}}
			if _, err := a.Run(context.Background(), "start"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Run error = %v, want %q", err, tc.want)
			}
			if ran || len(a.Messages) != 1 {
				t.Errorf("incomplete response changed the turn: tool ran = %t, messages = %d", ran, len(a.Messages))
			}
		})
	}
}

func TestPermissionDeniedIsReported(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "c1", "bash", `{"command":"touch x"}`))
		}
		if !strings.Contains(last(req.Messages).Content, "permission denied") {
			t.Errorf("expected denial, got %q", last(req.Messages).Content)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	a := &Agent{LLM: client, Tools: tools.Native(), Perm: &permissions.Permissions{Mode: permissions.Ask}, Messages: []llm.Message{{Role: "system"}}}
	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
}

func TestCancel(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.ToolDelta(0, "c1", "bash", `{"command":"sleep 10"}`))
	})
	a := &Agent{LLM: client, Tools: tools.Native(), Perm: &permissions.Permissions{Mode: permissions.Allow}, Messages: []llm.Message{{Role: "system"}}}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := a.Run(ctx, "go"); err == nil {
		t.Fatal("expected cancellation error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancellation did not stop the shell command")
	}
	if m := last(a.Messages); m.Role != "tool" {
		t.Errorf("history should end with the tool result, got %+v", m)
	}
}

func TestCanceledTurnDoesNotDispatchPendingBackgroundJob(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.ToolDelta(0, "job", "bash", `{"command":"echo ok","background":true}`))
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	jobs := tools.NewJobs()
	defer jobs.KillAll()
	a := &Agent{
		LLM:      client,
		Perm:     &permissions.Permissions{Mode: permissions.Allow},
		Messages: []llm.Message{{Role: "system"}},
		Tools:    tools.NativeWithJobs(jobs),
		Log: func(line string) {
			if strings.HasPrefix(line, "▸ bash") {
				cancel()
			}
		},
	}
	if _, err := a.Run(ctx, "start a job"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want context canceled", err)
	}
	if got := last(a.Messages); got.Role != "tool" || got.Content != "error: context canceled" {
		t.Errorf("pending background tool result = %+v", got)
	}
}

func TestCompactCases(t *testing.T) {
	big := strings.Repeat("x", 8000)
	cases := []struct {
		name      string
		messages  []llm.Message
		checkReq  func(t *testing.T, req llm.ChatRequest)
		wantRoles string
		wantIn1   []string
		want3     string
	}{
		{
			name: "keeps recent exchange",
			messages: []llm.Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: "old question " + big},
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1", Function: llm.FunctionCall{Name: "bash", Arguments: "{}"}}}},
				{Role: "tool", ToolCallID: "1", Content: big},
				{Role: "assistant", Content: "old answer"},
				{Role: "user", Content: "recent question"},
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "2", Function: llm.FunctionCall{Name: "bash", Arguments: "{}"}}}},
				{Role: "tool", ToolCallID: "2", Content: "recent result"},
			},
			checkReq: func(t *testing.T, req llm.ChatRequest) {
				if req.Messages[0].Content != compactPrompt || !strings.Contains(req.Messages[1].Content, "old question") {
					t.Errorf("unexpected compaction request")
				}
			},
			wantRoles: "system,user,assistant,user,assistant,tool",
			wantIn1:   []string{"SUMMARY"},
			want3:     "recent question",
		},
		{
			name: "merges consecutive user message",
			messages: []llm.Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: "old " + big},
				{Role: "assistant", Content: "old answer " + big},
				{Role: "user", Content: "next question"},
			},
			wantRoles: "system,user",
			wantIn1:   []string{"SUMMARY", "next question"},
		},
		{
			name: "preserves large current prompt",
			messages: []llm.Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: "old prompt"},
				{Role: "assistant", Content: "old answer"},
				{Role: "user", Content: "CURRENT_REQUEST_MARKER " + big},
			},
			checkReq: func(t *testing.T, req llm.ChatRequest) {
				if strings.Contains(req.Messages[1].Content, "CURRENT_REQUEST_MARKER") {
					t.Errorf("compaction swallowed the current user prompt")
				}
			},
			wantRoles: "system,user",
			wantIn1:   []string{"SUMMARY", "CURRENT_REQUEST_MARKER"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := llmtest.Server(t, func(_ int, req llm.ChatRequest) string {
				if tc.checkReq != nil {
					tc.checkReq(t, req)
				}
				return llmtest.SSE(llmtest.TextDelta("SUMMARY"))
			})
			a := &Agent{LLM: client, ContextWindow: 3000, Messages: tc.messages}
			if err := a.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
			roles := make([]string, len(a.Messages))
			for i, m := range a.Messages {
				roles[i] = m.Role
			}
			if got := strings.Join(roles, ","); got != tc.wantRoles {
				t.Fatalf("roles = %s, want %s", got, tc.wantRoles)
			}
			for _, sub := range tc.wantIn1 {
				if !strings.Contains(a.Messages[1].Content, sub) {
					t.Errorf("message[1] missing %q: %q", sub, a.Messages[1].Content)
				}
			}
			if tc.want3 != "" && a.Messages[3].Content != tc.want3 {
				t.Errorf("message[3] = %q, want %q", a.Messages[3].Content, tc.want3)
			}
		})
	}
}

func sseErr(msg string) string {
	return `data: {"error":{"message":"` + msg + `"}}` + "\n\n"
}

func TestStep0ErrorRollsBackUserMessage(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return sseErr("boom")
	})
	client.MaxRetries = 0
	a := &Agent{LLM: client, Messages: []llm.Message{{Role: "system", Content: "sys"}}}
	if _, err := a.Run(context.Background(), "hello"); err == nil {
		t.Fatal("expected error")
	}
	if len(a.Messages) != 1 {
		t.Fatalf("expected uncommitted user message to be rolled back, got %+v", a.Messages)
	}
}

func TestFirstInferenceFailureAfterCompactionRestoresHistory(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if req.Messages[0].Content == compactPrompt {
			return llmtest.SSE(llmtest.TextDelta("summary"))
		}
		if n == 2 {
			return sseErr("provider unavailable")
		}
		for i, msg := range req.Messages {
			if msg.Role == "user" && i > 0 && req.Messages[i-1].Role == "user" {
				t.Error("provider received consecutive user messages")
			}
			if strings.Contains(msg.Content, "failed user request") {
				t.Error("provider received the rolled-back request")
			}
		}
		return llmtest.SSE(llmtest.TextDelta("recovered"))
	})
	client.MaxRetries = 0
	history := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "old question"},
		{Role: "assistant", Content: "old answer"},
	}
	a := &Agent{LLM: client, ContextWindow: 3000, Messages: history, usage: 4000, usageAt: len(history)}
	if _, err := a.Run(context.Background(), "failed user request"); err == nil {
		t.Fatal("expected the scripted provider failure")
	}
	if !reflect.DeepEqual(a.Messages, history) || a.Tokens() != 4000 {
		t.Fatalf("provisional compaction was not rolled back: messages = %+v, tokens = %d", a.Messages, a.Tokens())
	}
	if out, err := a.Run(context.Background(), "new user request"); out != "recovered" || err != nil {
		t.Fatalf("next turn = %q, %v", out, err)
	}
}

func TestAutoCompactFailureDoesNotLoop(t *testing.T) {
	compactCalls := 0
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if req.Messages[0].Content == compactPrompt {
			compactCalls++
			return sseErr("compact failed")
		}
		if n <= 2 {
			return llmtest.SSE(llmtest.ToolDelta(0, "c1", "list_dir", `{}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	client.MaxRetries = 0
	big := strings.Repeat("x", 5000)
	a := &Agent{
		LLM:           client,
		Tools:         tools.Native(),
		ContextWindow: 1000,
		Messages: []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: big},
			{Role: "assistant", Content: big},
		},
	}
	if out, err := a.Run(context.Background(), "go"); err != nil || out != "done" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if compactCalls != 1 {
		t.Errorf("expected compaction to be attempted once after failing, got %d", compactCalls)
	}
}

func TestMidTurnCancelBridgesToolToUser(t *testing.T) {
	var seenRoles []string
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return sseErr("transient")
		}
		for _, m := range req.Messages {
			seenRoles = append(seenRoles, m.Role)
		}
		return llmtest.SSE(llmtest.TextDelta("recovered"))
	})
	client.MaxRetries = 0
	a := &Agent{LLM: client, Messages: []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "first"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "bash", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "c1", Content: "error: context canceled"},
	}}
	// First attempt fails at step 0 and should roll back both the bridge and user message.
	if _, err := a.Run(context.Background(), "second"); err == nil {
		t.Fatal("expected error")
	}
	if len(a.Messages) != 4 || last(a.Messages).Role != "tool" {
		t.Fatalf("step-0 failure did not roll back cleanly: %+v", a.Messages)
	}
	// Next attempt succeeds and bridges tool -> assistant -> user.
	out, err := a.Run(context.Background(), "second")
	if err != nil || out != "recovered" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if got := strings.Join(seenRoles, ","); got != "system,user,assistant,tool,assistant,user" {
		t.Errorf("roles sent to provider = %q", got)
	}
}

func TestFinishReasonLengthReturnsErrorAndToolHint(t *testing.T) {
	var toolErr string
	path := filepath.Join(t.TempDir(), "untouched.txt")
	validArgs, err := json.Marshal(map[string]string{"path": path, "content": "must not be written"})
	if err != nil {
		t.Fatal(err)
	}
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "c1", "write_file", string(validArgs)),
				llmtest.ToolDelta(1, "c2", "write_file", `{"path":"a.txt","content":"cut off`),
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "length"}}},
			)
		}
		toolErr = last(req.Messages).Content
		return llmtest.SSE(
			llmtest.TextDelta("partial"),
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "length"}}},
		)
	})
	a := &Agent{
		LLM:      client,
		Tools:    tools.Native(),
		Messages: []llm.Message{{Role: "system", Content: "sys"}},
	}
	out, err := a.Run(context.Background(), "go")
	if !errors.Is(err, ErrResponseTruncated) || out != "partial" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if !strings.Contains(toolErr, "max_tokens") {
		t.Errorf("expected truncation hint in tool error, got %q", toolErr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("tool with valid arguments ran on a truncated response: %v", err)
	}
}

func TestCompactPreservesTodos(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.TextDelta("SUMMARY"))
	})
	big := strings.Repeat("x", 8000)
	todos := tools.NewTodoStore(
		tools.TodoItem{Content: "design API", Status: "completed"},
		tools.TodoItem{Content: "write tests", Status: "in_progress"},
	)
	a := &Agent{
		LLM:           client,
		ContextWindow: 3000,
		Todos:         todos,
		Messages: []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "old " + big},
			{Role: "assistant", Content: "old answer " + big},
			{Role: "user", Content: "continue"},
		},
	}
	if err := a.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := a.Messages[1].Content
	if !strings.Contains(got, "[Current plan]") || !strings.Contains(got, "[x] design API") || !strings.Contains(got, "[~] write tests") {
		t.Fatalf("compacted summary missing todos:\n%s", got)
	}
}

func TestVerboseLogsAndCacheStats(t *testing.T) {
	var cacheKey string
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		cacheKey = req.PromptCacheKey
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "c1", "list_dir", `{}`),
				map[string]any{"choices": []any{}, "usage": map[string]any{
					"prompt_tokens": 2000, "completion_tokens": 20,
					"prompt_tokens_details": map[string]int{"cached_tokens": 1500},
				}},
			)
		}
		return llmtest.SSE(
			llmtest.TextDelta("done"),
			map[string]any{"choices": []any{}, "usage": map[string]any{
				"prompt_tokens": 2100, "completion_tokens": 15,
				"prompt_tokens_details": map[string]int{"cached_tokens": 2000},
			}},
		)
	})
	var logs []string
	a := &Agent{
		LLM:      client,
		Model:    "m",
		CacheKey: "sess-abc",
		Tools:    tools.Native(),
		Perm:     &permissions.Permissions{Mode: permissions.Allow},
		Messages: []llm.Message{{Role: "system", Content: "sys"}},
		Verbose:  true,
		Log:      func(s string) { logs = append(logs, s) },
	}
	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if cacheKey != "sess-abc" {
		t.Errorf("PromptCacheKey = %q, want sess-abc", cacheKey)
	}
	st := a.Stats()
	if st.Steps != 2 || st.PromptTokens != 4100 || st.CachedTokens != 3500 || st.CompletionTokens != 35 {
		t.Errorf("unexpected stats: %+v", st)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "[step 1]") || !strings.Contains(joined, "cached=1500") || !strings.Contains(joined, "[done]") {
		t.Errorf("missing verbose log lines:\n%s", joined)
	}
	if strings.Contains(joined, "list_dir {}") {
		t.Errorf("list_dir with empty args should not log {}:\n%s", joined)
	}
}

func TestRunToolsExecutionOrdering(t *testing.T) {
	// 1. write_file followed by bash in the same response must run write_file first.
	path := filepath.Join(t.TempDir(), "val.txt")
	quoted, _ := json.Marshal(path)
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "w1", "write_file", `{"path":`+string(quoted)+`,"content":"updated"}`),
				llmtest.ToolDelta(1, "b1", "bash", `{"command":"cat `+path+`"}`),
			)
		}
		if got := strings.TrimSpace(last(req.Messages).Content); got != "updated" {
			t.Errorf("bash raced write_file: got %q, want %q", got, "updated")
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	a := &Agent{
		LLM:      client,
		Tools:    tools.Native(),
		Perm:     &permissions.Permissions{Mode: permissions.Allow},
		Messages: []llm.Message{{Role: "system"}},
	}
	if out, err := a.Run(context.Background(), "go"); err != nil || out != "ok" {
		t.Fatalf("Run = %q, %v", out, err)
	}

	// 2. Adjacent read-only tools still execute in parallel.
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	roTool := &tools.Tool{
		Name:     "ro",
		ReadOnly: true,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			started <- struct{}{}
			select {
			case <-release:
				return "ok", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	}
	client2 := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "r1", "ro", `{}`),
				llmtest.ToolDelta(1, "r2", "ro", `{}`),
			)
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	a2 := &Agent{LLM: client2, Tools: []*tools.Tool{roTool}, Messages: []llm.Message{{Role: "system"}}}
	go func() {
		<-started
		<-started
		close(release)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if out, err := a2.Run(ctx, "parallel"); err != nil || out != "done" {
		t.Fatalf("parallel read-only batch failed (possible serialization): out=%q err=%v", out, err)
	}
}

func TestStopCheckBlocksUntilTodosCompleted(t *testing.T) {
	todos := tools.NewTodoStore()
	var sawNudge bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "t1", "todo_write", `{"todos":[{"content":"write tests","status":"in_progress"}]}`))
		case 2:
			return llmtest.SSE(llmtest.TextDelta("premature done"))
		case 3:
			if strings.Contains(last(req.Messages).Content, "unfinished items") {
				sawNudge = true
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "t2", "todo_write", `{"todos":[{"content":"write tests","status":"completed"}]}`))
		default:
			return llmtest.SSE(llmtest.TextDelta("really done"))
		}
	})
	a := &Agent{
		LLM:        client,
		Tools:      []*tools.Tool{todos.Tool(nil)},
		Todos:      todos,
		Messages:   []llm.Message{{Role: "system"}},
		StopChecks: []StopCheck{CheckUnfinishedTodos(todos)},
	}
	out, err := a.Run(context.Background(), "work")
	if err != nil || out != "really done" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if !sawNudge {
		t.Errorf("expected unfinished-todos nudge before completion")
	}
}

func TestStopCheckCapsRejectionsAndRespectsStepLimit(t *testing.T) {
	calls := 0
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		calls++
		return llmtest.SSE(llmtest.TextDelta("answer"))
	})
	alwaysFail := func(ctx context.Context, state TurnState) (string, error) {
		return "not good enough", nil
	}
	a := &Agent{
		LLM:        client,
		Messages:   []llm.Message{{Role: "system"}},
		StopChecks: []StopCheck{alwaysFail},
		MaxSteps:   10,
	}
	out, err := a.Run(context.Background(), "go")
	if err != nil || out != "answer" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if calls != 3 { // initial attempt + 2 rejections
		t.Errorf("LLM calls = %d, want 3", calls)
	}

	// On the final step of MaxSteps, StopCheck must not turn a valid answer into a max-steps error.
	calls = 0
	a2 := &Agent{
		LLM:        client,
		Messages:   []llm.Message{{Role: "system"}},
		StopChecks: []StopCheck{alwaysFail},
		MaxSteps:   1,
	}
	out, err = a2.Run(context.Background(), "go")
	if err != nil || out != "answer" || calls != 1 {
		t.Fatalf("final-step stop check: out=%q err=%v calls=%d", out, err, calls)
	}
}

func TestTurnTrackerDetectsThrashingAndBudget(t *testing.T) {
	failTool := &tools.Tool{
		Name: "flaky",
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			return "", errors.New("connection refused")
		},
	}
	var sawRepeatNotice, sawBudgetNotice bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n > 1 {
			c := last(req.Messages).Content
			if strings.Contains(c, "failed 3 times with the same error") {
				sawRepeatNotice = true
			}
			if strings.Contains(c, "8/10 steps used") {
				sawBudgetNotice = true
			}
		}
		if n <= 9 {
			return llmtest.SSE(llmtest.ToolDelta(0, "c", "flaky", `{}`))
		}
		return llmtest.SSE(llmtest.TextDelta("stopping"))
	})
	a := &Agent{
		LLM:      client,
		Tools:    []*tools.Tool{failTool},
		Messages: []llm.Message{{Role: "system"}},
		MaxSteps: 10,
	}
	out, err := a.Run(context.Background(), "try")
	if err != nil || out != "stopping" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if !sawRepeatNotice {
		t.Errorf("expected repeated-failure notice in tool output")
	}
	if !sawBudgetNotice {
		t.Errorf("expected step-budget notice at 9/10 steps")
	}
}

func TestSmallStepBudgetWarnsBeforeStopping(t *testing.T) {
	noop := &tools.Tool{
		Name: "noop",
		Run:  func(ctx context.Context, args json.RawMessage) (string, error) { return "ok", nil },
	}
	var sawWarning bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n > 1 && strings.Contains(last(req.Messages).Content, "4/5 steps used") {
			sawWarning = true
		}
		return llmtest.SSE(llmtest.ToolDelta(0, "c", "noop", `{}`))
	})
	a := &Agent{
		LLM:      client,
		Tools:    []*tools.Tool{noop},
		Messages: []llm.Message{{Role: "system"}},
		MaxSteps: 5,
	}
	_, err := a.Run(context.Background(), "go")
	if !errors.Is(err, ErrMaxSteps) {
		t.Fatalf("expected ErrMaxSteps, got %v", err)
	}
	if !sawWarning {
		t.Errorf("expected step-budget warning at 4/5 steps used")
	}
}

func TestCheckUnverifiedEditsNudgesOncePerTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.txt")
	quoted, _ := json.Marshal(path)
	nudges := 0
	step := 0
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		step++
		if strings.Contains(last(req.Messages).Content, "without running any test") {
			nudges++
			return llmtest.SSE(llmtest.TextDelta("docs only, no tests needed"))
		}
		if step == 1 || step == 4 {
			return llmtest.SSE(llmtest.ToolDelta(0, "w", "write_file", `{"path":`+string(quoted)+`,"content":"hi"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("updated"))
	})
	a := &Agent{
		LLM:        client,
		Tools:      tools.Native(),
		Perm:       &permissions.Permissions{Mode: permissions.Allow},
		Messages:   []llm.Message{{Role: "system"}},
		StopChecks: []StopCheck{CheckUnverifiedEdits()},
	}
	if out, err := a.Run(context.Background(), "turn 1"); err != nil || out != "docs only, no tests needed" {
		t.Fatalf("turn 1: out=%q err=%v", out, err)
	}
	if out, err := a.Run(context.Background(), "turn 2"); err != nil || out != "docs only, no tests needed" {
		t.Fatalf("turn 2: out=%q err=%v", out, err)
	}
	if nudges != 2 {
		t.Errorf("nudges = %d, want 2 (once per turn)", nudges)
	}
}

func TestSteeringAndFollowUpQueues(t *testing.T) {
	var sawSteer, sawSecondSteer, sawFollowUp1, sawFollowUp2 bool
	var a *Agent
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			a.QueueInput(context.Background(), "change direction", false)
			a.QueueInput(context.Background(), "change direction again", false)
			a.QueueInput(context.Background(), "first follow-up", true)
			a.QueueInput(context.Background(), "second follow-up", true)
			return llmtest.SSE(llmtest.ToolDelta(0, "r1", "noop", `{}`))
		case 2:
			if last(req.Messages).Role == "user" && last(req.Messages).Content == "change direction" {
				sawSteer = true
			}
			return llmtest.SSE(llmtest.TextDelta("steered answer"))
		case 3:
			sawSecondSteer = last(req.Messages).Content == "change direction again"
			return llmtest.SSE(llmtest.TextDelta("second steered answer"))
		case 4:
			if last(req.Messages).Content == "first follow-up" {
				sawFollowUp1 = true
			}
			return llmtest.SSE(llmtest.TextDelta("follow-up 1 answer"))
		default:
			if last(req.Messages).Content == "second follow-up" {
				sawFollowUp2 = true
			}
			return llmtest.SSE(llmtest.TextDelta("final follow-up answer"))
		}
	})
	noop := &tools.Tool{
		Name:     "noop",
		ReadOnly: true,
		Run:      func(ctx context.Context, args json.RawMessage) (string, error) { return "ok", nil },
	}
	a = &Agent{
		LLM:      client,
		Tools:    []*tools.Tool{noop},
		Messages: []llm.Message{{Role: "system"}},
		MaxSteps: 10,
	}
	out, err := a.Run(context.Background(), "start")
	if err != nil || out != "final follow-up answer" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if !sawSteer || !sawSecondSteer || !sawFollowUp1 || !sawFollowUp2 {
		t.Errorf("steering received = %v, %v; follow-ups received = %v, %v", sawSteer, sawSecondSteer, sawFollowUp1, sawFollowUp2)
	}
}

func TestCanceledRunSettlesToolResultsAndDropsQueuedInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "first", "cancel", `{}`), llmtest.ToolDelta(1, "second", "cancel", `{}`))
		}
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, "discard this") {
				t.Error("queued input from the canceled run leaked into the next prompt")
			}
		}
		return llmtest.SSE(llmtest.TextDelta("resumed"))
	})
	calls := 0
	a := &Agent{LLM: client, Tools: []*tools.Tool{{Name: "cancel", Run: func(context.Context, json.RawMessage) (string, error) {
		calls++
		cancel()
		return "", context.Canceled
	}}}}
	var events []EventKind
	a.OnEvent = func(e Event) {
		events = append(events, e.Kind)
		if e.Kind == RunStart {
			if _, err := a.Run(ctx, "overlap"); !errors.Is(err, ErrRunActive) {
				t.Errorf("overlapping run error = %v", err)
			}
			if !a.QueueInput(context.Background(), "discard this steer", false) || !a.QueueInput(context.Background(), "discard this follow-up", true) {
				t.Error("running agent rejected queued input")
			}
		}
		if e.Kind == RunEnd && (!errors.Is(e.Err, context.Canceled) || a.QueueInput(context.Background(), "too late", false)) {
			t.Errorf("canceled run did not settle before its end event: %+v", e)
		}
	}
	if _, err := a.Run(ctx, "start"); !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want canceled", err)
	}
	if !reflect.DeepEqual(events, []EventKind{RunStart, TurnStart, ToolEvent, ToolEvent, ToolEvent, ToolEvent, TurnEnd, RunEnd}) {
		t.Errorf("events = %v", events)
	}
	if calls != 1 || len(a.Messages) != 4 || a.Messages[2].ToolCallID != "first" || a.Messages[3].ToolCallID != "second" {
		t.Fatalf("cancellation left unpaired tool results or ran a pending tool: calls=%d, messages=%+v", calls, a.Messages)
	}
	a.OnEvent = nil
	if got, err := a.Run(context.Background(), "continue"); err != nil || got != "resumed" {
		t.Fatalf("resume = %q, %v", got, err)
	}
}

func TestReasoningEventsAreStreamed(t *testing.T) {
	var reasoned strings.Builder
	var texted strings.Builder
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return "data: " + `{"choices":[{"delta":{"reasoning_content":"think "}}]}` + "\n\n" +
			"data: " + `{"choices":[{"delta":{"reasoning_content":"more"}}]}` + "\n\n" +
			llmtest.SSE(llmtest.TextDelta("done"))
	})
	a := &Agent{
		LLM:      client,
		Messages: []llm.Message{{Role: "system"}},
		OnEvent: func(e Event) {
			switch e.Kind {
			case ReasoningDelta:
				reasoned.WriteString(e.Text)
			case TextDelta:
				texted.WriteString(e.Text)
			}
		},
	}
	out, err := a.Run(context.Background(), "hi")
	if err != nil || out != "done" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if reasoned.String() != "think more" || texted.String() != "done" {
		t.Errorf("reasoned=%q texted=%q", reasoned.String(), texted.String())
	}
}

func TestCompactIncludesFileListsAndStructuredPrompt(t *testing.T) {
	var sawStructured bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if strings.Contains(req.Messages[0].Content, "## Goal") && strings.Contains(req.Messages[0].Content, "## Next Steps") {
			sawStructured = true
		}
		return llmtest.SSE(llmtest.TextDelta("## Goal\nContinue work."))
	})
	a := &Agent{
		LLM:           client,
		ContextWindow: 1000,
		Messages: []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: strings.Repeat("old ", 200)},
			{Role: "assistant", Content: "ok"},
			{Role: "user", Content: "newest"},
		},
	}
	a.recordFileAccess("read_file", "a.go", nil)
	a.recordFileAccess("read_file", "b.go", nil)
	a.recordFileAccess("edit_file", "b.go", nil)
	if err := a.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sawStructured {
		t.Error("expected structured compaction prompt")
	}
	joined := a.Messages[1].Content
	if !strings.Contains(joined, "<modified-files>\nb.go\n</modified-files>") {
		t.Errorf("missing modified-files: %s", joined)
	}
	if !strings.Contains(joined, "<read-files>\na.go\n</read-files>") {
		t.Errorf("missing read-files (should exclude b.go): %s", joined)
	}
}

func TestAgentToolImageForwarding(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(imgPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(imgPath)

	var sawToolMsg, sawUserImageMsg bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "c1", "read_file", `{"path":`+string(quoted)+`}`))
		case 2:
			if len(req.Messages) >= 2 {
				toolMsg := req.Messages[len(req.Messages)-2]
				userMsg := req.Messages[len(req.Messages)-1]
				if toolMsg.Role == "tool" && strings.Contains(toolMsg.Content, "image/png") && len(toolMsg.Images) == 0 {
					sawToolMsg = true
				}
				if userMsg.Role == "user" && len(userMsg.Images) == 1 && userMsg.Images[0].MIMEType == "image/png" && userMsg.Images[0].Data != "" {
					sawUserImageMsg = true
				}
			}
			return llmtest.SSE(llmtest.TextDelta("I see a 2x2 PNG."))
		default:
			t.Fatalf("unexpected request %d", n)
			return ""
		}
	})
	a := &Agent{
		LLM:      client,
		Tools:    tools.Native(),
		Messages: []llm.Message{{Role: "system", Content: "sys"}},
	}
	ans, err := a.Run(context.Background(), "what is in the image?")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if ans != "I see a 2x2 PNG." {
		t.Fatalf("unexpected answer: %q", ans)
	}
	if !sawToolMsg {
		t.Error("expected text-only role=tool message before image user message")
	}
	if !sawUserImageMsg {
		t.Error("expected follow-up role=user message carrying the attached PNG image")
	}
}

func TestInterruptedInferenceKeepsCompletedToolAttachment(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "image", "show_image", `{}`))
		case 2:
			m := last(req.Messages)
			if len(m.Images) != 1 || !strings.Contains(m.Content, "provisional steering") {
				t.Errorf("missing attachment or steering in pending inference: %+v", m)
			}
			return sseErr("interrupted inference")
		default:
			return llmtest.SSE(llmtest.TextDelta("resumed"))
		}
	})
	client.MaxRetries = 0
	show := &tools.Tool{Name: "show_image", ReadOnly: true, Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
		tools.AttachImage(ctx, tools.ImageAttachment{MIMEType: "image/png", Data: "aW1hZ2U="})
		return "completed image read", nil
	}}
	a := &Agent{LLM: client, Tools: []*tools.Tool{show}, Messages: []llm.Message{{Role: "system"}}}
	a.OnEvent = func(e Event) {
		if e.Kind == TurnEnd && e.Step == 1 {
			a.QueueInput(context.Background(), "provisional steering", false)
		}
	}
	if _, err := a.Run(context.Background(), "show me the image"); err == nil {
		t.Fatal("expected interrupted inference")
	}
	result, attachment := a.Messages[len(a.Messages)-2], last(a.Messages)
	if result.ToolCallID != "image" || len(attachment.Images) != 1 || strings.Contains(attachment.Content, "provisional steering") {
		t.Fatalf("rollback lost a completed attachment or retained steering: %+v %+v", result, attachment)
	}
	a.OnEvent = nil
	if got, err := a.Run(context.Background(), "continue"); err != nil || got != "resumed" {
		t.Fatalf("resume = %q, %v", got, err)
	}
}

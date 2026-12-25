package agent

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func TestCheckCommand(t *testing.T) {
	for _, cmd := range []string{"go test ./...", "go vet ./... && go test -race ./...", "make test", "npm run lint", "pnpm test", "cargo check", "python3 -m pytest && git diff --check", "python3 -m py_compile a.py", "nginx -t", "openssl verify cert.pem"} {
		if !checkCommand(cmd) {
			t.Error(cmd)
		}
	}
	for _, cmd := range []string{"pwd", "echo checked", "git status", "git diff --check", "go test ./... || true", "pytest | cat", "echo go test", "pytest --help", "make clean", "npm run start"} {
		if checkCommand(cmd) {
			t.Error(cmd)
		}
	}
}

func TestAdvisoryCheckEvidence(t *testing.T) {
	tracker := newTurnTracker(1)
	nudge := CheckUnverifiedEdits()
	feedback := func() string {
		s, err := nudge(t.Context(), tracker.snapshot())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	edit := func() {
		tracker.record(ToolResult{Activity: ToolActivity{Name: "edit"}, Effects: Effects{Changed: []string{"a.go"}}}, nil, "")
	}
	shell := func(args string, err error) {
		p, prepErr := tools.ForegroundShell().Prepare([]byte(args))
		if prepErr != nil {
			t.Fatal(prepErr)
		}
		tracker.record(ToolResult{Activity: ToolActivity{Name: "bash", Target: p.Target}, Effects: Effects{Unknown: true}, Err: err}, p, "")
	}
	edit()
	shell(`{"command":"pwd"}`, nil)
	if feedback() == "" {
		t.Fatal("pwd counted as verification")
	}
	// An unrecognized command after the nudge must not trigger a second nudge
	// for the same unverified edit set.
	shell(`{"command":"echo custom check"}`, nil)
	if got := feedback(); got != "" {
		t.Fatalf("double-nudged on same unverified edit set: %q", got)
	}
	const check = `{"command":"go test ./..."}`
	shell(check, errors.New("exit status 1"))
	shell(`{"command":"pwd"}`, nil)
	shell(`{"command":"go test ./...","cwd":"other"}`, nil)
	if got := feedback(); !strings.Contains(got, "go test ./...") {
		t.Fatalf("lost failure %q", got)
	}
	shell(check, nil)
	if got := feedback(); got != "" {
		t.Fatal(got)
	}
	edit()
	if feedback() == "" || len(tracker.rootCommands) != 0 {
		t.Fatal("stale result after edit")
	}
	tracker.record(ToolResult{Activity: ToolActivity{Name: "bash"}, Effects: Effects{Unknown: true}}, &tools.PreparedCall{Args: []byte(`{"command":"go test ./...","background":true}`)}, "")
	if tracker.checked || len(tracker.rootCommands) != 0 {
		t.Fatal("background job counted as verification")
	}
}

func TestRepeatedSearchKeepsCachedReads(t *testing.T) {
	t.Chdir(t.TempDir())
	data := strings.Repeat("source line\n", 300)
	if err := os.WriteFile("file", []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	var history []llm.Message
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1, 2:
			return llmtest.SSE(llmtest.ToolDelta(0, "search", "grep", `{"pattern":"absent"}`))
		case 3:
			if !strings.Contains(last(req.Messages).Content, "Broaden") {
				t.Error("no recovery hint")
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "first", "read", `{"path":"file"}`))
		case 4:
			return llmtest.SSE(llmtest.ToolDelta(0, "other", "read", `{"path":"file","offset":2}`))
		case 5:
			return llmtest.SSE(llmtest.ToolDelta(0, "fresh", "read", `{"path":"file"}`))
		}
		for _, m := range req.Messages {
			switch m.ToolCallID {
			case "first":
				if !strings.Contains(m.Content, "source line") {
					t.Error("old read was rewritten before compaction")
				}
			case "other", "fresh":
				if !strings.Contains(m.Content, "source line") {
					t.Error("fresh or distinct range lost")
				}
			}
		}
		if !strings.Contains(last(req.Messages).Content, "Identical read") {
			t.Error("missing repeat notice")
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	a := &Agent{LLM: client, Tools: tools.Native(), MaxSteps: 12, Messages: []llm.Message{{Role: "system"}}, Checkpoint: func(add []llm.Message) error { history = append(history, add...); return nil }}
	if _, err := a.Run(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	for _, m := range history {
		if m.ToolCallID == "first" && strings.Contains(m.Content, "source line") {
			return
		}
	}
	t.Fatal("original result lost from full history")
}

func TestCompactorOnlyPrunesSupersededReads(t *testing.T) {
	for _, tc := range []struct {
		name, args, out string
		prune           bool
	}{
		{"edit", `{"path":"file"}`, "error: denied", false},
		{"edit", `{"path":"file"}`, "edited file (1 replacement)", true},
		{"read", `{"path":"file","offset":4}`, "     4\tnew", false},
		{"read", `{"path":"file"}`, "     1\tnew", true},
	} {
		history := []llm.Message{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"file"}`}}}},
			{Role: "tool", ToolCallID: "1", Content: "     1\t" + strings.Repeat("x", 1200)},
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "2", Function: llm.FunctionCall{Name: tc.name, Arguments: tc.args}}}},
			{Role: "tool", ToolCallID: "2", Content: tc.out},
		}
		view := compactReads(history, 2)
		if strings.Contains(view[1].Content, "superseded") != tc.prune || len(history[1].Content) < 1024 || view[3].Content != tc.out {
			t.Errorf("unexpected compaction for %v", tc)
		}
	}
}

func TestCompactionPromotesLatestOverviewAndKeepsLastRead(t *testing.T) {
	client := llmtest.Server(t, func(_ int, req llm.ChatRequest) string {
		text := last(req.Messages).Content
		if !strings.Contains(text, "superseded") || strings.Contains(text, "obsolete") {
			t.Error("compactor received the old read")
		}
		return llmtest.SSE(llmtest.TextDelta("summary"))
	})
	read := llm.FunctionCall{Name: "read", Arguments: `{"path":"file"}`}
	history := []llm.Message{
		{Role: "system"},
		{Role: "user", Content: "first request"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "old", Function: read}}},
		{Role: "tool", ToolCallID: "old", Content: "     1\t" + strings.Repeat("obsolete", 800)},
		{Role: "user", Content: "current request", ProjectHint: "new overview"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "new", Function: read}}},
		{Role: "tool", ToolCallID: "new", Content: "     1\tfresh"},
	}
	a := Agent{LLM: client, Messages: history, project: "initial overview"}
	if err := a.Compact(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.project != "new overview" || last(a.Messages).Content != history[6].Content ||
		!strings.Contains(a.Messages[1].Content, "current request") || !strings.Contains(history[3].Content, "obsolete") {
		t.Fatal("compaction lost current context or modified the original transcript")
	}
}

func TestCompactionKeepsCorrectionsAndFailures(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string { return llmtest.SSE(llmtest.TextDelta("short summary")) })
	prompt := llm.Message{Role: "user", Content: "initial request"}
	steer := llm.Message{Role: "user", Content: "latest correction"}
	a := Agent{LLM: client, Messages: []llm.Message{{Role: "system"}, prompt, {Role: "user", Content: "earlier constraint"}, steer}}
	pins := contextPins{at: 1, prompt: prompt, steerAt: 3, steer: steer, earlier: []correction{{2, "earlier constraint"}}, failures: "go test ./..."}
	for range 2 {
		a.Messages = append(a.Messages, llm.Message{Role: "assistant", Content: strings.Repeat("x", 8000)}, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "x"}}}, llm.Message{Role: "tool", ToolCallID: "x"})
		if err := a.compact(t.Context(), &pins, true); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{prompt.Content, steer.Content, "earlier constraint", "go test ./..."} {
			if strings.Count(a.Messages[1].Content, want) != 1 {
				t.Fatalf("lost or repeated %q in %q", want, a.Messages[1].Content)
			}
		}
	}
}

func TestRedactionHintOnRead(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("cfg.py", []byte("API_KEY = \"sk-1234567890abcdefghij\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var sawHint bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "r", "read", `{"path":"cfg.py"}`))
		}
		sawHint = strings.Contains(last(req.Messages).Content, "[REDACTED]") &&
			strings.Contains(last(req.Messages).Content, "exact-match edit")
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	a := &Agent{LLM: client, Tools: tools.Native(), MaxSteps: 4, Messages: []llm.Message{{Role: "system"}}}
	if _, err := a.Run(t.Context(), "inspect cfg.py"); err != nil {
		t.Fatal(err)
	}
	if !sawHint {
		t.Fatal("missing redaction hint on read output")
	}
}

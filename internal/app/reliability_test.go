package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/session"
)

func TestHeadlessDelegationIsForegroundOnly(t *testing.T) {
	a := New(config.Config{}, &coreTestFrontend{}, false, "test")
	defer a.Close()
	task := a.taskTool(nil)
	data, _ := json.Marshal(task.Params)
	if strings.Contains(string(data), "background") {
		t.Fatal("offered a job headless callers cannot inspect")
	}
	if _, err := task.Prepare(json.RawMessage(`{"prompt":"work","description":"worker","background":true}`)); err == nil {
		t.Fatal("accepted detached task")
	}
}

func TestConfiguredResumeRequiresSameEndpoint(t *testing.T) {
	a, fe := setupApp(t)
	a.agent.Messages = append(a.agent.Messages, llm.Message{Role: "user", Content: "first prompt"})
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	id := a.sess.ID
	a.Close()
	s, err := session.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	newApp := New(config.Config{BaseURL: "https://second.invalid/v1"}, fe, false, "test")
	defer newApp.Close()
	if err := newApp.Load(s); err == nil {
		t.Fatal("unattended reroute")
	}
	fe.script = []string{"cancel", "confirm"}
	interactive := New(newApp.cfg, fe, true, "test")
	defer interactive.Close()
	if err := interactive.Load(s); err == nil {
		t.Fatal("ignored cancellation")
	}
	if err := interactive.Load(s); err != nil {
		t.Fatal(err)
	}
	interactive.Close()
	s, err = session.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := newApp.Load(s); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyExpandAuthoredReferences(t *testing.T) {
	a := workflowApp(t, func(_ int, req llm.ChatRequest) string {
		content := req.Messages[len(req.Messages)-1].Content
		if !strings.Contains(content, "attached text") || !strings.Contains(content, "@piped") || strings.Contains(content, "unintended text") {
			t.Errorf("unexpected content %q", content)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	for name, data := range map[string]string{"authored": "attached text", "piped": "unintended text", "shell": "unintended text"} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a.pendingContext = []string{"@shell"}
	if err := a.TurnWithStdin("review @authored", "@piped"); err != nil {
		t.Fatal(err)
	}
}

func TestZeroPriceAndChildUsageOnResume(t *testing.T) {
	a := workflowApp(t, func(_ int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.TextDelta("ok"), map[string]any{"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 10, "cost": 0}})
	})
	if err := a.Turn("hello"); err != nil {
		t.Fatal(err)
	}
	if st := a.agent.Stats(); !st.HasCost || len(st.Unpriced) > 0 {
		t.Fatalf("reported zero lost: %+v", st)
	}
	if _, err := a.delegate(t.Context(), delegation{Prompt: "first"}, nil); err != nil {
		t.Fatal(err)
	}
	child := a.sess.Children()[0]
	if _, err := a.delegate(t.Context(), delegation{Prompt: "second", Resume: child.ID}, nil); err != nil {
		t.Fatal(err)
	}
	check := func() {
		st := a.children.total(a.agent.Stats())
		if report := a.formatTokensReport(false); !strings.Contains(report, "220 tokens") || !strings.Contains(report, "330 tokens") {
			t.Errorf("incomplete report: %s", report)
		}
		if st.Steps != 3 || st.PromptTokens != 300 || st.CompletionTokens != 30 || !st.HasCost || a.agent.Stats().Steps != 1 {
			t.Fatalf("usage: %+v", st)
		}
	}
	check()
	id := a.sess.ID
	if err := a.Load(session.New(a.sess.Dir, "fixture")); err != nil {
		t.Fatal(err)
	}
	saved, err := session.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Load(saved); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestSharedWriterVerifiedBeforeCompletion(t *testing.T) {
	parentAnswered := make(chan struct{})
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Content == "delegate":
			return llmtest.SSE(llmtest.ToolDelta(0, "child", "task", `{"description":"create","prompt":"write sample","background":true}`))
		case last.Content == "write sample":
			select {
			case <-parentAnswered:
			case <-t.Context().Done():
				return ""
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "change", "write", `{"path":"sample","content":"pending"}`))
		case last.ToolCallID == "child":
			close(parentAnswered)
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	a.cfg.Verify = []string{"test ! -f sample"}
	a.refreshAgent()
	a.SetFinalOnly(true)
	if err := a.Turn("delegate"); !errors.Is(err, agent.ErrVerification) {
		t.Fatalf("accepted failed child changes: %v", err)
	}
	if a.sess.LastOutcome != "blocked" || a.sess.Verification != "failed" {
		t.Fatal("missing verification state")
	}
}

func TestModelWindowsFollowProviderAndChild(t *testing.T) {
	a, fe := setupApp(t)
	a.cfg.ContextWindow = 100000
	a.cfg.ModelContextWindows = map[string]int{"second": 4096}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"first","context_length":8192},{"id":"second","max_context_length":32000},{"id":"third","context_length":"unknown"}]}`)
	}))
	defer srv.Close()
	fe.script = []string{"add", "custom", srv.URL, "", "first"}
	a.command("/model")
	if a.agent.ContextWindow != 8192 {
		t.Fatalf("discovered window %d: %v", a.agent.ContextWindow, fe.errors)
	}
	a.command("/model second")
	if a.agent.ContextWindow != 4096 {
		t.Fatal("explicit override lost")
	}
	sub := a.newAgent(true, nil, subagentOptions{Model: "first"})
	if sub.ContextWindow != 8192 {
		t.Fatal("child inherited wrong context window")
	}
	a.command("/model third")
	if a.agent.ContextWindow != 100000 {
		t.Fatal("fallback missing")
	}
}

func TestFailedSharedWriterStillRunsRequiredCheck(t *testing.T) {
	a := workflowApp(t, func(_ int, req llm.ChatRequest) string {
		last := req.Messages[len(req.Messages)-1]
		switch last.Content {
		case "delegate":
			return llmtest.SSE(llmtest.ToolDelta(0, "child", "task", `{"description":"create","prompt":"write sample","background":true,"max_steps":1}`))
		case "write sample":
			return llmtest.SSE(llmtest.ToolDelta(0, "change", "write", `{"path":"sample","content":"pending"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	a.cfg.Verify = []string{"cat sample > checked"}
	a.refreshAgent()
	if err := a.Turn("delegate"); !errors.Is(err, agent.ErrMaxSteps) {
		t.Fatalf("lost writer failure: %v", err)
	}
	if got, err := os.ReadFile("checked"); err != nil || string(got) != "pending" {
		t.Fatalf("unchecked child edit: %q, %v", got, err)
	}
}

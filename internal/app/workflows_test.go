package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/automation"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func workflowApp(t *testing.T, respond func(int, llm.ChatRequest) string) *App {
	t.Helper()
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("BRAVE_SEARCH_API_KEY", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	client := llmtest.Server(t, respond)
	cfg := config.Config{Model: "fixture", BaseURL: client.BaseURL, Permission: permissions.Allow, MaxSteps: 6}
	a := New(cfg, &coreTestFrontend{}, true, "test")
	t.Cleanup(a.Close)
	if err := a.Load(session.New(cwd, cfg.Model)); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestPlanApprovalAndQuestions(t *testing.T) {
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		defs, _ := json.Marshal(req.Tools)
		writable := strings.Contains(string(defs), `"name":"write"`)
		if writable != (n >= 3) {
			t.Errorf("step %d writable %v", n, writable)
		}
		switch n {
		case 1, 2:
			return llmtest.SSE(llmtest.ToolDelta(0, fmt.Sprint(n), "exit_plan_mode", `{"plan":"Build report","options":["small","large"]}`))
		case 3:
			return llmtest.SSE(llmtest.ToolDelta(0, "ask", "ask_user", `{"questions":[{"question":"Formats?","options":["CSV","PDF"],"multi_select":true}]}`))
		case 4:
			if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "PDF, CSV") {
				t.Error("missing answer")
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "write", "write", `{"path":"report","content":"ready"}`))
		default:
			return llmtest.SSE(llmtest.TextDelta("done"))
		}
	})
	replies := []string{"revise", "2", "2,1"}
	a.perm.Ask = func(_ context.Context, r permissions.Request) (string, error) {
		if r.Question == "" || len(replies) == 0 {
			return "", errors.New("unexpected prompt")
		}
		answer := replies[0]
		replies = replies[1:]
		return answer, nil
	}
	a.setPlanning(true)
	if err := a.Turn("plan"); err != nil {
		t.Fatal(err)
	}
	if a.sess.PlanMode || !strings.Contains(a.sess.Plan, "Selected: large") || len(replies) != 0 {
		t.Fatal("incorrect plan transition")
	}
	if b, err := os.ReadFile("report"); err != nil || string(b) != "ready" {
		t.Fatalf("report: %q %v", b, err)
	}
}

func TestBackgroundAgentResume(t *testing.T) {
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		defs, _ := json.Marshal(req.Tools)
		if len(req.Tools) != 1 || !strings.Contains(string(defs), `"name":"grep"`) {
			t.Errorf("unexpected child tools: %s", defs)
		}
		if n == 2 && (len(req.Messages) < 4 || req.Messages[2].Content != "first report") {
			t.Error("missing prior exchange")
		}
		return llmtest.SSE(llmtest.TextDelta("first report"))
	})
	a.cfg.Profiles = map[string]config.Profile{"review": {Readonly: true, Tools: []string{"grep", "write"}}}
	out, err := a.delegate(t.Context(), delegation{Profile: "review", Background: true, Prompt: "check"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, tail, ok := strings.Cut(out, "agent ID ")
	id, _, _ := strings.Cut(tail, ".")
	if !ok || id == "" {
		t.Fatalf("missing agent id: %s", out)
	}
	var jobOut *tools.Tool
	for _, tool := range tools.NativeWithJobs(a.jobs) {
		if tool.Name == "job_output" {
			jobOut = tool
			break
		}
	}
	if jobOut == nil {
		t.Fatal("missing job_output tool")
	}
	if _, err := jobOut.Run(t.Context(), json.RawMessage(`{"id":1,"wait":5}`)); err != nil {
		t.Fatal(err)
	}
	if result, err := a.jobs.Inspect(t.Context(), 1, false); err != nil || !strings.Contains(result, "first report") {
		t.Fatalf("%s: %v", result, err)
	}
	if _, err := a.delegate(t.Context(), delegation{Resume: id, Prompt: "continue"}, nil); err != nil {
		t.Fatal(err)
	}
	child, err := session.Load(id)
	if err != nil || !child.Restricted || child.ParentID != a.sess.ID || len(child.History) != 5 {
		t.Fatalf("agent session: %+v %v", child, err)
	}
	if list := a.sess.Children(); len(list) != 1 || list[0].ID != id || list[0].Profile != "review" {
		t.Fatal("missing resumable child")
	}
	for _, s := range session.List(a.sess.Dir) {
		if s.ID == id {
			t.Error("child listed as main session")
		}
	}
	if err := a.Load(session.New(a.sess.Dir, "fixture")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.delegate(t.Context(), delegation{Resume: id, Prompt: "continue"}, nil); err == nil {
		t.Error("resumed from wrong parent")
	}
}

func TestDelegateResumeValidationAndMaxStepsHint(t *testing.T) {
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		if strings.Contains(req.Messages[len(req.Messages)-1].Content, "loop") ||
			(n <= 2 && len(req.Messages) > 1 && strings.Contains(req.Messages[1].Content, "loop")) {
			return llmtest.SSE(llmtest.ToolDelta(0, fmt.Sprintf("c%d", n), "list_dir", `{}`))
		}
		return llmtest.SSE(llmtest.TextDelta("finished"))
	})

	out, err := a.delegate(t.Context(), delegation{
		Description: "Research",
		Profile:     "research",
		MaxSteps:    2,
		Prompt:      "loop forever",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "stopped after 2 steps without finishing") || !strings.Contains(err.Error(), "omitting profile and model") {
		t.Fatalf("expected max-steps resume hint, got out=%q err=%v", out, err)
	}
	var meta struct{ AgentID string }
	if err := json.Unmarshal([]byte(strings.Split(out, "\n")[0]), &meta); err != nil || meta.AgentID == "" {
		t.Fatalf("missing AgentID in %q: %v", out, err)
	}

	// Mismatched profile or model returns a specific error.
	if _, err := a.delegate(t.Context(), delegation{Resume: meta.AgentID, Profile: "explore", Prompt: "continue"}, nil); err == nil || !strings.Contains(err.Error(), `inherits profile "research"`) {
		t.Fatalf("expected profile mismatch error, got %v", err)
	}
	if _, err := a.delegate(t.Context(), delegation{Resume: meta.AgentID, Model: "other-model", Prompt: "continue"}, nil); err == nil || !strings.Contains(err.Error(), `inherits model "fixture"`) {
		t.Fatalf("expected model mismatch error, got %v", err)
	}

	// Matching profile/model on resume succeeds.
	if res, err := a.delegate(t.Context(), delegation{Resume: meta.AgentID, Profile: "research", Model: "fixture", MaxSteps: 3, Prompt: "wrap up"}, nil); err != nil || !strings.Contains(res, "finished") {
		t.Fatalf("expected resume with matching profile/model to succeed, got res=%q err=%v", res, err)
	}

	child, err := session.Load(meta.AgentID)
	if err != nil || !child.Restricted || child.Profile != "research" {
		t.Fatalf("unexpected research child session: %+v %v", child, err)
	}
	schema, _ := json.Marshal(a.taskTool(nil).Params)
	if builtinProfiles["research"].MaxSteps < 20 {
		t.Fatalf("expected generous research step budget, got %d", builtinProfiles["research"].MaxSteps)
	}
	if !strings.Contains(string(schema), "Omit to use the configured limit") {
		t.Fatalf("expected task max_steps description to guide omitting small limits: %s", schema)
	}
}

func TestGoalFinalResponseIsMetered(t *testing.T) {
	for _, steps := range []int{1, 2} {
		t.Run(fmt.Sprint(steps), func(t *testing.T) {
			a := workflowApp(t, func(n int, req llm.ChatRequest) string {
				if n > steps {
					t.Errorf("exceeded budget with request %d", n)
				}
				if n == 1 {
					return llmtest.SSE(llmtest.ToolDelta(0, "done", "update_goal", `{"status":"complete"}`))
				}
				return llmtest.SSE(llmtest.TextDelta("verified"))
			})
			a.goalCommand("new report")
			a.goalCommand(fmt.Sprintf("budget steps %d", steps))
			if err := a.goal.Update("active"); err != nil {
				t.Fatal(err)
			}
			err := a.Turn("go")
			if steps == 1 && !errors.Is(err, automation.ErrBudget) || steps == 2 && err != nil {
				t.Fatalf("run: %v", err)
			}
			saved, err := session.Load(a.sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := map[int]string{1: "paused", 2: "complete"}
			if g := saved.Goal; g.Status != expected[steps] || g.Steps != steps || g.Tokens == 0 {
				t.Fatalf("saved goal %v", g)
			}
		})
	}
}

func TestScheduledPromptDoesNotAttachLocalContext(t *testing.T) {
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		msg := req.Messages[len(req.Messages)-1].Content
		if n != 1 || !strings.Contains(msg, "@notes") || strings.Contains(msg, "private") {
			t.Errorf("scheduled request %d: %s", n, msg)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	if err := os.WriteFile("notes", []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	a.pendingContext = []string{"private shell result"}
	now := time.Now()
	if _, err := a.sess.Schedules.Add("* * * * *", "review @notes", false, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.fireDue(now); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := session.Load(a.sess.ID)
	if err != nil || len(saved.Schedules) != 0 || len(a.pendingContext) != 1 || len(saved.Messages) != 3 {
		t.Fatalf("schedule state: %v", err)
	}
}

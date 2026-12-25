package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/automation"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/orchestration"
)

func TestGoalWaitsForLateChild(t *testing.T) {
	release := make(chan struct{})
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if strings.Contains(r.Messages[0].Content, "# Subagent") {
			select {
			case <-release:
			case <-time.After(4 * time.Second):
				t.Error("child timed out")
			}
			return llmtest.SSE(llmtest.TextDelta("report"))
		}
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "finish", "update_goal", `{"status":"complete"}`), llmtest.ToolDelta(1, "late", "task", `{"description":"late child","prompt":"review","readonly":true,"background":true}`))
		}
		return llmtest.SSE(llmtest.TextDelta("finished"))
	})
	defer close(release)
	if err := a.goal.Create("review", "", false); err != nil {
		t.Fatal(err)
	}
	err := a.Turn("go")
	t.Logf("err=%v goal=%s running=%v", err, a.goal.Snapshot().Status, a.jobs.RunningAfter(0))
	if !errors.Is(err, agent.ErrMaxSteps) || a.goal.Snapshot().Status != "paused" || a.jobs.RunningAfter(0) {
		t.Error("completed with active child")
	}
}

func TestNoticesSurviveSteering(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		found := false
		for _, m := range r.Messages {
			if strings.Contains(m.Content, "Background task notifications") {
				found = true
			}
		}
		t.Logf("request=%d notice=%t", n, found)
		if n == 1 {
			if !found {
				t.Error("bad setup")
			}
			return llmtest.SSE(llmtest.TextDelta("working"))
		}
		if !found {
			t.Error("notification lost after steering")
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	a.jobs.Start("agent test", func(ctx context.Context) (string, error) { return "result", nil })
	a.jobs.KillAll() // Wait for the stub worker to publish its completion notice.
	u := a.ui.(*coreTestFrontend)
	u.onText = func(s string) {
		if s == "working" {
			u.busy("change priorities")
		}
	}
	if err := a.Turn("go"); err != nil || !strings.Contains(u.text.String(), "done") {
		t.Fatal(err, u.text.String())
	}
}

func TestGoalDeadlineCoversFinalVerification(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "write", "write", `{"path":"file","content":"test"}`), llmtest.ToolDelta(1, "finish", "update_goal", `{"status":"complete"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("finished"))
	})
	if err := a.goal.Create("write", "", false); err != nil {
		t.Fatal(err)
	}
	if err := a.goal.Budget("seconds", 1); err != nil {
		t.Fatal(err)
	}
	deadline := a.goal.Snapshot().Deadline
	a.agent.Verify = func(ctx context.Context, s agent.TurnState) (string, error) {
		_, ok := ctx.Deadline()
		if !ok {
			t.Error("verification missing deadline")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Until(deadline) + 50*time.Millisecond):
			return "", nil
		}
	}
	err := a.Turn("go")
	t.Logf("err=%v goal=%s time after deadline=%v", err, a.goal.Snapshot().Status, time.Since(deadline))
	if !errors.Is(err, context.DeadlineExceeded) || a.goal.Snapshot().Status != "paused" {
		t.Error("accepted late result")
	}
}

func TestParentReadsLateWriterResult(t *testing.T) {
	release := make(chan struct{})
	var released bool
	defer func() {
		if !released {
			close(release)
		}
	}()
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if strings.Contains(r.Messages[0].Content, "# Subagent") {
			select {
			case <-release:
			case <-time.After(4 * time.Second):
				t.Error("timeout")
			}
			return llmtest.SSE(llmtest.TextDelta("IMPORTANT: could not implement"))
		}
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "writer", "task", `{"description":"writer","prompt":"implement","background":true}`))
		}
		for _, m := range r.Messages {
			if strings.Contains(m.Content, "IMPORTANT") {
				return llmtest.SSE(llmtest.TextDelta("caught problem"))
			}
		}
		return llmtest.SSE(llmtest.TextDelta("premature"))
	})
	u := a.ui.(*coreTestFrontend)
	u.onText = func(s string) {
		if s == "premature" && !released {
			released = true
			close(release)
		}
	}
	err := a.Turn("go")
	t.Logf("err=%v outcome=%s answer=%s", err, a.sess.LastOutcome, u.text.String())
	if err != nil || !strings.Contains(u.text.String(), "caught problem") || a.team.Pending(orchestration.Main) {
		t.Error("parent finalized without report")
	}
}

func TestDirectedMailWakesChild(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if n == 1 {
			close(started)
			<-release
			return llmtest.SSE(llmtest.TextDelta("superseded"))
		}
		msg := r.Messages[len(r.Messages)-1].Content
		if !strings.Contains(msg, "change scope") || !strings.Contains(msg, "@literal") {
			t.Errorf("bad mail: %s", msg)
		}
		return llmtest.SSE(llmtest.TextDelta("received"))
	})
	defer close(release)
	_, err := a.delegate(t.Context(), delegation{ReadOnly: true, Background: true, Prompt: "inspect"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("agent did not start")
	}
	id := a.team.List(orchestration.Main)[0].ID
	a.command("/send " + id + " change scope @literal")
	result, err := a.team.Status(t.Context(), orchestration.Main, id, 3*time.Second)
	if err != nil || result.State != "complete" || !strings.Contains(result.Report, "received") || a.team.Pending(id) {
		t.Fatal(result, err)
	}
	if !a.team.Pending(orchestration.Main) {
		t.Fatal("missing background report")
	}
}

func TestNestedDelegationScopeAndUsage(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		var names []string
		for _, tool := range r.Tools {
			names = append(names, tool.Function.Name)
		}
		switch n {
		case 1:
			if strings.Join(names, ",") != "grep,task" {
				t.Errorf("lead tools %v", names)
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "child", "task", `{"description":"worker","prompt":"inspect"}`))
		case 2:
			if strings.Join(names, ",") != "grep" {
				t.Errorf("inherited tools %v", names)
			}
			return llmtest.SSE(llmtest.TextDelta("nested result"))
		default:
			if !strings.Contains(r.Messages[len(r.Messages)-1].Content, "nested result") {
				t.Error("lost child result")
			}
			return llmtest.SSE(llmtest.TextDelta("supervisor done"))
		}
	})
	a.cfg.MaxAgentDepth = 2
	a.cfg.Profiles = map[string]config.Profile{"lead": {Tools: []string{"grep", "task"}}}
	out, err := a.delegate(t.Context(), delegation{Profile: "lead", Prompt: "lead"}, nil)
	if err != nil || !strings.Contains(out, "supervisor done") {
		t.Fatal(out, err)
	}
	agents := a.team.List(orchestration.Main)
	if len(agents) != 2 || agents[1].Parent != agents[0].ID || len(a.sess.Children()) != 1 {
		t.Fatal(agents)
	}
	if err := a.sess.Save(); err != nil {
		t.Fatal(err)
	}
	var usage childUsage
	usage.load(a.sess)
	if got := usage.total(agent.UsageStats{}).Steps; got != 3 {
		t.Fatalf("usage=%d", got)
	}
}

func TestAgentBudgetPreventsInference(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		t.Error("exceeded agent token budget")
		return llmtest.SSE(llmtest.TextDelta("wrong"))
	})
	a.cfg.AgentTokenBudget = 1
	_, err := a.delegate(t.Context(), delegation{Prompt: "inspect", TokenBudget: 100000}, nil)
	if !errors.Is(err, automation.ErrBudget) {
		t.Fatal(err)
	}
}

func TestSupervisedRepairPipeline(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		last := r.Messages[len(r.Messages)-1].Content
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "a", "task_board", `{"action":"add","id":"code","prompt":"implement","review_rounds":2}`), llmtest.ToolDelta(1, "b", "task_board", `{"action":"add","id":"verify","depends_on":["code"],"profile":"explore","prompt":"confirm"}`), llmtest.ToolDelta(2, "run", "run_board", `{}`))
		case 2:
			return llmtest.SSE(llmtest.TextDelta("candidate"))
		case 3:
			for _, def := range r.Tools {
				if def.Function.Name == "write" || def.Function.Name == "run_board" {
					t.Error("reviewer has write tools")
				}
			}
			return llmtest.SSE(llmtest.TextDelta(`{"approved":false,"feedback":"missing tests"}`))
		case 4:
			if !strings.Contains(last, "missing tests") || r.Messages[2].Content != "candidate" {
				t.Error("repair did not resume worker")
			}
			return llmtest.SSE(llmtest.TextDelta("repaired"))
		case 5:
			return llmtest.SSE(llmtest.TextDelta(`{"approved":true}`))
		case 6:
			if !strings.Contains(last, "repaired") {
				t.Error("missing prerequisite report")
			}
			return llmtest.SSE(llmtest.TextDelta("confirmed"))
		default:
			if !strings.Contains(last, "confirmed") {
				t.Errorf("unexpected board: %s", last)
			}
			return llmtest.SSE(llmtest.TextDelta("complete"))
		}
	})
	if err := a.Turn("supervise"); err != nil {
		t.Fatal(err)
	}
	items := a.team.Board()
	if len(items) != 2 || items[1].Report != "confirmed" || items[0].Owner == "" {
		t.Fatal(items)
	}
	if err := a.Load(a.sess); err != nil {
		t.Fatal(err)
	}
	if len(a.team.Board()) != 2 {
		t.Fatal("board was not persisted")
	}
}

func TestAttachedCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "task", "task", `{"description":"edit","prompt":"implement","background":true}`))
		}
		if strings.Contains(r.Messages[0].Content, "# Subagent") {
			close(started)
		}
		<-release
		return llmtest.SSE(llmtest.TextDelta("late"))
	})
	defer close(release)
	done := make(chan error, 1)
	go func() { done <- a.Turn("run") }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("child did not start")
	}
	a.Interrupt()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || a.jobs.RunningAfter(0) {
			t.Fatal("attached agent survived", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation timeout")
	}
}

func TestTeamFollowsConnection(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string { t.Error("unexpected inference"); return "" })
	original := modelTarget{client: a.llm, model: a.agent.Model}
	if err := a.team.Add(orchestration.Task{ID: "local", Prompt: "private"}); err != nil {
		t.Fatal(err)
	}
	other := modelTarget{ref: "other", model: "different", client: &llm.Client{BaseURL: "https://other.invalid"}}
	if err := a.switchModel(other); err != nil {
		t.Fatal(err)
	}
	if len(a.team.Board()) != 0 {
		t.Fatal("work queue carried to different connection")
	}
	if err := a.switchModel(original); err != nil {
		t.Fatal(err)
	}
	if len(a.team.Board()) != 1 {
		t.Fatal("original work queue lost")
	}
}

func TestBoardHonorsTaskDeny(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "run", "run_board", `{}`))
		}
		if n != 2 || !strings.Contains(r.Messages[len(r.Messages)-1].Content, "permission denied") {
			t.Error("missing denial")
		}
		return llmtest.SSE(llmtest.TextDelta("stopped"))
	})
	a.perm.Deny = []string{"task:restricted"}
	if err := a.team.Add(orchestration.Task{ID: "restricted", Prompt: "do work"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Turn("schedule"); err != nil {
		t.Fatal(err)
	}
	if a.team.Board()[0].State != "failed" || len(a.sess.Children()) != 0 {
		t.Fatal("denied task executed")
	}
}

func TestBoardHandoffResumesAssignedWorker(t *testing.T) {
	a := workflowApp(t, func(n int, r llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.TextDelta("initial findings"))
		}
		last := r.Messages[len(r.Messages)-1].Content
		if n != 2 || r.Messages[2].Content != "initial findings" || !strings.Contains(last, "contract.go") || !strings.Contains(last, "inspect-api") {
			t.Errorf("missing handoff context: %s", last)
		}
		return llmtest.SSE(llmtest.TextDelta("validated API"))
	})
	if _, err := a.delegate(t.Context(), delegation{Profile: "explore", Prompt: "read"}, nil); err != nil {
		t.Fatal(err)
	}
	id := a.team.List(orchestration.Main)[0].ID
	if err := a.team.Add(orchestration.Task{ID: "inspect-api", ReadOnly: true, Prompt: "check API"}); err != nil {
		t.Fatal(err)
	}
	for _, tool := range a.agent.Tools {
		if tool.Name != "handoff" && tool.Name != "run_board" {
			continue
		}
		args := "{}"
		if tool.Name == "handoff" {
			args = `{"to":"` + id + `","task_id":"inspect-api","message":"follow up","artifacts":["contract.go"]}`
		}
		p, err := tool.Prepare([]byte(args))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if item := a.team.Board()[0]; item.State != "complete" || item.Owner != id || item.Report != "validated API" || len(a.sess.Children()) != 1 {
		t.Fatal(item)
	}
}

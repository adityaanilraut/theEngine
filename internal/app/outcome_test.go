package app

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
)

func TestRequiredVerification(t *testing.T) {
	for _, tc := range []struct {
		name          string
		steps, checks int
		repair        bool
	}{
		{"tool on final step", 1, 1, false},
		{"last step", 2, 1, false},
		{"repairs exhausted", 10, 3, false},
		{"repair on last step", 4, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("THEENGINE_HOME", t.TempDir())
			cwd := t.TempDir()
			t.Chdir(cwd)
			client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
				switch {
				case n == 1:
					return llmtest.SSE(llmtest.ToolDelta(0, "w", "write", `{"path":"state","content":"bad"}`))
				case n == 3 && tc.repair:
					return llmtest.SSE(llmtest.ToolDelta(0, "w", "write", `{"path":"state","content":"ok"}`))
				case n == 4 && tc.repair:
					return llmtest.SSE(llmtest.TextDelta("fixed"))
				default:
					return llmtest.SSE(llmtest.TextDelta("premature"))
				}
			})
			ui := &coreTestFrontend{}
			app := New(config.Config{BaseURL: client.BaseURL, MaxSteps: tc.steps, Permission: permissions.Allow, Verify: []string{"echo check >> attempts && grep -q ok state"}}, ui, false, "test")
			defer app.Close()
			sess := session.New(cwd, "model")
			if err := app.Load(sess); err != nil {
				t.Fatal(err)
			}
			app.SetFinalOnly(true)
			err := app.Turn("repair")
			if tc.repair {
				if err != nil || ui.text.String() != "fixed" {
					t.Fatalf("accepted output=%q err=%v", ui.text.String(), err)
				}
			} else if !errors.Is(err, agent.ErrVerification) || ui.text.Len() != 0 {
				t.Fatalf("rejected output=%q err=%v", ui.text.String(), err)
			}
			checks, err := os.ReadFile("attempts")
			if err != nil || strings.Count(string(checks), "check") != tc.checks {
				t.Fatalf("checks=%q err=%v", checks, err)
			}
			saved, err := session.Load(sess.ID)
			wantState, wantOutcome := "failed", "blocked"
			if tc.repair {
				wantState, wantOutcome = "passed", "complete"
			}
			if err != nil || saved.Verification != wantState || saved.LastOutcome != wantOutcome {
				t.Fatalf("incorrect saved verification state: %v", err)
			}
		})
	}
}

func TestDelegatedChangesVerifiedAfterFailure(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	cwd := t.TempDir()
	t.Chdir(cwd)
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "child", "task", `{"description":"implement","prompt":"write","max_steps":1}`))
		case 2:
			return llmtest.SSE(llmtest.ToolDelta(0, "write", "write_file", `{"path":"state","content":"child"}`))
		case 3:
			output := req.Messages[len(req.Messages)-1].Content
			var task agent.TaskResult
			if err := json.Unmarshal([]byte(strings.Split(output, "\n")[0]), &task); err != nil || task.Outcome != agent.Failed || task.RunID == "" || task.Usage.Steps != 1 || len(task.Effects.Changed) != 1 || task.Effects.Changed[0] != "state" {
				t.Errorf("child result: %s", output)
			}
		default:
			t.Errorf("unexpected request %d", n)
		}
		return llmtest.SSE(llmtest.TextDelta("parent"))
	})
	app := New(config.Config{BaseURL: client.BaseURL, MaxSteps: 5, Permission: permissions.Allow, Verify: []string{"cat state >> checked"}}, &coreTestFrontend{}, false, "test")
	defer app.Close()
	s := session.New(cwd, "model")
	if err := app.Load(s); err != nil {
		t.Fatal(err)
	}
	if err := app.Turn("delegate"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("checked")
	if err != nil || string(data) != "child" {
		t.Fatalf("child verification: %q %v", data, err)
	}
	saved, err := session.Load(s.ID)
	if err != nil || len(saved.Activities) != 2 || saved.Activities[0].RunID == saved.Activities[1].RunID || saved.Activities[1].State != "failed" {
		t.Fatalf("missing child activity %v %v", saved, err)
	}
}

type replayView struct {
	coreTestFrontend
	live, restoredTools []agent.ToolActivity
}

func (*replayView) Progress(string, time.Time)                            {}
func (*replayView) QueuedMessage(string, string)                          {}
func (*replayView) PickSession([]*session.Session, string) (string, bool) { return "", false }
func (*replayView) InspectTools()                                         {}
func (v *replayView) ToolActivity(e agent.ToolActivity) {
	if e.State != agent.ToolRunning {
		v.live = append(v.live, e)
	}
}
func (v *replayView) Replay(_ []llm.Message, entries []agent.ToolActivity) { v.restoredTools = entries }

func TestReplayKeepsOutcomesAndDiff(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	cwd := t.TempDir()
	t.Chdir(cwd)
	if err := os.WriteFile("state", []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "edit", "edit", `{"path":"state","old_string":"before","new_string":"after"}`),
				llmtest.ToolDelta(1, "deny", "write", `{"path":"state","content":"denied"}`),
				llmtest.ToolDelta(2, "bad", "write", `{"path":"state"}`),
			)
		}
		return llmtest.SSE(llmtest.TextDelta("finished"))
	})
	view := &replayView{}
	app := New(config.Config{BaseURL: client.BaseURL, Permission: permissions.Allow, Deny: []string{"write"}}, view, true, "test")
	defer app.Close()
	s := session.New(cwd, "model")
	if err := app.Load(s); err != nil {
		t.Fatal(err)
	}
	if err := app.Turn("edit"); err != nil {
		t.Fatal(err)
	}
	app.Close()
	saved, err := session.LoadInDir(s.ID, cwd)
	if err != nil {
		t.Fatal(err)
	}
	next := New(config.Config{BaseURL: client.BaseURL}, view, true, "test")
	defer next.Close()
	if err := next.Load(saved); err != nil {
		t.Fatal(err)
	}
	next.replaySession()
	if len(view.live) != 3 || len(view.restoredTools) != 3 || view.live[0].Diff == "" {
		t.Fatalf("tools: %+v", view.live)
	}
	for i, want := range []agent.ToolState{agent.ToolDone, agent.ToolDenied, agent.ToolFailed} {
		live, got := view.live[i], view.restoredTools[i]
		if got.Key == "" || got.Key != live.Key || got.State != want || got.Diff != live.Diff || got.Duration != live.Duration || got.Output != live.Output {
			t.Fatalf("live=%+v replay=%+v", live, got)
		}
	}
}

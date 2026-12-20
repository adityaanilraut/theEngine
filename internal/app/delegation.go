package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/tools"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type delegation struct {
	Description, Prompt, Model, Profile, Resume string
	Isolate                                     bool
	ReadOnly, Background                        bool
	MaxSteps                                    int `json:"max_steps"`
}

var builtinProfiles = map[string]config.Profile{
	"coder":    {Instructions: "Implement and verify the requested change."},
	"explore":  {Readonly: true, Instructions: "Inspect the repository and report relevant files, symbols and evidence."},
	"plan":     {Readonly: true, Instructions: "Design an implementation plan with concrete steps, trade-offs and checks."},
	"research": {Readonly: true, MaxSteps: 25, Instructions: "Research the question using available inspection and web tools, verify sources and dates, and report concise findings with direct URLs."},
}

func (app *App) profileNames() []string {
	names := slices.Concat(slices.Collect(maps.Keys(builtinProfiles)), slices.Collect(maps.Keys(app.cfg.Profiles)))
	slices.Sort(names)
	return slices.Compact(names)
}

func (app *App) taskTool(log func(string)) *tools.Tool {
	return &tools.Tool{
		Name: "task", ReadOnly: true, MainArgKey: "description",
		Description: "Delegate work or resume an agent by ID. When resuming, omit profile and model (they are inherited). Background runs return a job ID. Explicit readonly tasks may run in parallel. Profiles: " + strings.Join(app.profileNames(), ", "),
		Params: tools.Object([]string{"description", "prompt"}, map[string]any{
			"description": tools.Param("string", "Short label"),
			"prompt":      tools.Param("string", "Complete delegated request"),
			"readonly":    tools.Param("boolean", "Restrict to inspection"),
			"profile":     tools.Param("string", "Agent profile, default coder (omit when resuming)"),
			"resume":      tools.Param("string", "Agent ID from this parent session; inherits profile and model"),
			"model":       tools.Param("string", "Optional model override (omit when resuming)"),
			"max_steps":   tools.Param("integer", "Optional hard step limit. Omit to use the configured limit (research: 25, others: default 200). Do not pass small limits like 4-5."),
			"isolate":     tools.Param("boolean", "Use a separate Git worktree from committed HEAD for edits. User reviews and applies with /worktrees. Combine with background for parallel edits."),
			"background":  tools.Param("boolean", "Run asynchronously"),
		}),
		Run: tools.Typed(func(ctx context.Context, in delegation) (string, error) { return app.delegate(ctx, in, log) }),
	}
}

func (app *App) delegate(ctx context.Context, in delegation, log func(string)) (string, error) {
	if strings.TrimSpace(in.Prompt) == "" || in.MaxSteps < 0 {
		return "", errors.New("provide a prompt and nonnegative step limit")
	}
	if in.Background && app.jobs == nil {
		return "", errors.New("background work requires a task manager")
	}
	var child *session.Session
	if in.Resume != "" {
		if app.sess == nil {
			return "", errors.New("resume requires an active parent session")
		}
		saved, err := session.Load(in.Resume)
		if err != nil {
			return "", err
		}
		if saved.ParentID != app.sess.ID || saved.Dir != app.sess.Dir {
			return "", errors.New("agent belongs to another session")
		}
		if in.Profile != "" && in.Profile != saved.Profile {
			return "", fmt.Errorf("resume inherits profile %q; omit profile", saved.Profile)
		}
		if in.Model != "" && in.Model != saved.Model {
			return "", fmt.Errorf("resume inherits model %q; omit model", saved.Model)
		}
		child = saved
		in.Profile, in.Model, in.ReadOnly = child.Profile, child.Model, child.Restricted || in.ReadOnly
	}
	name := cmp.Or(in.Profile, "coder")
	profile, ok := builtinProfiles[name]
	if !ok {
		profile, ok = app.cfg.Profiles[name]
	}
	if !ok {
		return "", fmt.Errorf("unknown profile %q", name)
	}
	if profile.MaxSteps > 0 && (in.MaxSteps <= 0 || profile.MaxSteps < in.MaxSteps) {
		in.MaxSteps = profile.MaxSteps
	}
	ro := in.ReadOnly || profile.Readonly || app.perm.Mode == permissions.ReadOnly
	monitor, _ := app.workspace.(ui.AgentMonitor)
	var subLog func(string)
	if log != nil && monitor == nil {
		prefix := "  [" + in.Description + "] "
		subLog = func(s string) { log(prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)) }
	}
	sub := app.newAgent(true, subLog, subagentOptions{
		ReadOnly: ro,
		Model:    cmp.Or(in.Model, profile.Model),
		MaxSteps: in.MaxSteps,
		Tools:    profile.Tools,
	})
	sub.Messages[0].Content += "\n# Agent profile " + name + "\n" + profile.Instructions
	policy := app.cfg.Sandbox
	policy.Root, _ = os.Getwd()
	if in.Isolate && (ro || app.sess == nil || app.sess.PlanMode || child != nil && child.WorktreeBase == "") {
		return "", errors.New("isolation requires a new writable child")
	}
	id := ""
	if app.sess != nil {
		if child == nil {
			child = session.New(app.sess.Dir, sub.Model)
			child.ParentID, child.Profile, child.Restricted = app.sess.ID, name, ro
		}
		id = child.ID
		if err := child.Acquire(); err != nil {
			return "", err
		}
		isolated := in.Isolate || child.WorktreeBase != ""
		if isolated {
			if child.WorktreeBase == "" {
				args, _ := json.Marshal(in)
				request := &tools.PreparedCall{Tool: &tools.Tool{Name: "worktree"}, Args: args, Target: in.Description, Preview: "Create a detached Git worktree at HEAD for the delegated task"}
				if err := app.perm.Authorize(ctx, request, ""); err != nil {
					child.Release()
					return "", err
				}
			}
			dir, err := app.isolate(child, sub)
			if err != nil {
				child.Release()
				return "", err
			}
			policy.Root = dir
			sub.Tools = slices.DeleteFunc(sub.Tools, func(t *tools.Tool) bool { return strings.HasPrefix(t.Name, "mcp__") || t.Name == "tool_search" })
		}
		if len(child.Messages) > 0 {
			sub.Messages = append(sub.Messages, child.Messages[1:]...)
		}
		if sub.Todos != nil {
			sub.Todos.Set(child.Todos)
		}
		sub.Verification = agent.VerificationState(child.Verification)
		if child.History == nil {
			child.History = slices.Clone(sub.Messages)
		}
		sub.Journal = app.journal
		if in.Background || isolated {
			sub.Journal = func(e agent.ToolActivity) error { return recordActivity(child, e) }
			if !ro && len(app.cfg.Verify) > 0 {
				sub.Verify = app.verifyCheck(subLog)
			}
		}
		sub.Checkpoint = func(add []llm.Message) error {
			child.History = append(child.History, add...)
			return saveSessionState(child, sub, sub.Todos)
		}
	}
	run := func(scope context.Context) (string, error) {
		if child != nil {
			defer child.Release()
		}
		var run *ui.AgentRun
		if monitor != nil {
			var cancel context.CancelFunc
			scope, cancel = context.WithCancel(scope)
			defer cancel()
			run = &ui.AgentRun{ID: id, Profile: name, Description: in.Description, Prompt: in.Prompt, Model: sub.Model, Background: in.Background, Cancel: cancel}
			monitor.AgentActivity(run, agent.Event{Kind: agent.RunStart}, sub.Stats())
		}
		if app.workspace != nil {
			sub.ToolDisplay = true
			sub.OnEvent = func(e agent.Event) {
				// Only forward child tool events directly when no AgentMonitor is active;
				// interactive monitors render them grouped under their owning subagent.
				if e.Kind == agent.ToolEvent && monitor == nil {
					app.workspace.ToolActivity(e.Tool)
				}
				// Publish the final outcome only after the session is saved.
				if monitor != nil && e.Kind != agent.RunStart && e.Kind != agent.RunEnd && e.Kind != agent.ReasoningDelta {
					monitor.AgentActivity(run, e, sub.Stats())
				}
			}
		}
		report, err := sub.Run(policy.Context(scope), in.Prompt)
		var result agent.TaskResult
		if child != nil && child.WorktreeBase != "" {
			result = sub.ReportIsolatedTask(scope, err)
			report += "\nIsolated changes are pending user review with /worktrees diff " + id
		} else {
			result = sub.ReportTask(scope, err)
		}
		if child != nil {
			child.LastOutcome = string(result.Outcome)
			err = errors.Join(err, sub.Checkpoint(nil))
		}
		if errors.Is(err, agent.ErrMaxSteps) && id != "" {
			err = fmt.Errorf("%w (resume with resume=%q, omitting profile and model)", err, id)
		}
		if monitor != nil {
			outcome := result.Outcome
			if err != nil && outcome == agent.Complete {
				outcome = agent.Failed
			}
			monitor.AgentActivity(run, agent.Event{Kind: agent.RunEnd, Outcome: outcome, Err: err, Text: report}, sub.Stats())
		}
		meta, _ := json.Marshal(struct {
			agent.TaskResult
			AgentID string
		}{result, id})
		return string(meta) + "\n" + report, err
	}
	if in.Background {
		jobID := app.jobs.Start("agent "+id+" "+in.Description, run)
		return fmt.Sprintf("Started task %d, agent ID %s. Inspect with job_output.", jobID, id), nil
	}
	return run(ctx)
}

func (app *App) taskCommand(arg string) {
	raw, stop := strings.CutPrefix(arg, "stop ")
	if stop && (app.perm.Mode == permissions.ReadOnly || app.sess.PlanMode) {
		app.ui.Error("Cannot stop tasks in this mode")
		return
	}
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	if arg != "" && (err != nil || id <= 0) {
		app.ui.Error("Usage /tasks [id|stop id]")
		return
	}
	out, err := app.jobs.Inspect(context.Background(), id, stop)
	if err != nil {
		app.ui.Error(err.Error())
		return
	}
	app.ui.Log(out)
}

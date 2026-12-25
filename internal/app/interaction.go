package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

func (app *App) notifyTool() *tools.Tool {
	return &tools.Tool{Name: "notify_user", ReadOnly: true, MainArgKey: "title",
		Description: "Show a brief progress update while working.",
		Params: tools.Object([]string{"message"}, map[string]any{
			"title":   tools.Param("string", "Optional heading"),
			"message": tools.Param("string", "Progress or important finding"),
		}),
		Run: tools.Typed(func(_ context.Context, in struct{ Title, Message string }) (string, error) {
			if strings.TrimSpace(in.Message) == "" {
				return "", errors.New("message required")
			}
			app.ui.Log("• " + textutil.OneLine(strings.TrimSpace(in.Title+" "+in.Message), 1200))
			return "Update displayed", nil
		}),
	}
}

type question struct {
	Question string
	Options  []string
	Multi    bool `json:"multi_select"`
}

func (app *App) askTool() *tools.Tool {
	item := tools.Object([]string{"question"}, map[string]any{
		"question":     tools.Param("string", "Question to ask"),
		"options":      map[string]any{"type": "array", "items": tools.Param("string", "One possible answer")},
		"multi_select": tools.Param("boolean", "Allow comma-separated choices"),
	})
	return &tools.Tool{Name: "ask_user", ReadOnly: true, MainArgKey: "-",
		Description: "Ask 1–4 questions, optionally with numbered choices. Free text is always accepted.",
		Params: tools.Object([]string{"questions"}, map[string]any{
			"background": tools.Param("boolean", "Ask asynchronously outside plan mode"),
			"questions":  map[string]any{"type": "array", "items": item},
		}),
		Run: tools.Typed(func(ctx context.Context, in struct {
			Questions  []question
			Background bool
		}) (string, error) {
			if len(in.Questions) < 1 || len(in.Questions) > 4 {
				return "", errors.New("provide 1–4 questions")
			}
			for _, q := range in.Questions {
				if strings.TrimSpace(q.Question) == "" || len(q.Options) > 8 {
					return "", errors.New("provide a question with up to eight choices")
				}
			}
			if in.Background {
				if app.jobs == nil || app.sess.PlanMode {
					return "", errors.New("background questions are unavailable in this mode")
				}
				id := app.jobs.Start("question", func(bg context.Context) (string, error) { return app.askQuestions(bg, in.Questions) })
				return fmt.Sprintf("Question task %d. Use job_output for the response.", id), nil
			}
			return app.askQuestions(ctx, in.Questions)
		}),
	}
}

func (app *App) askQuestions(ctx context.Context, questions []question) (string, error) {
	var answers []string
	for _, q := range questions {
		var b strings.Builder
		b.WriteString(q.Question)
		for i, opt := range q.Options {
			fmt.Fprintf(&b, "\n%d. %s", i+1, opt)
		}
		if q.Multi {
			b.WriteString("\nChoose one or more numbers separated by commas, or type an answer.")
		}
		answer, err := app.question(ctx, b.String())
		if err != nil {
			return "", err
		}
		if answer == "" {
			answer = "(skipped)"
		}
		if len(q.Options) > 0 {
			parts := []string{answer}
			if q.Multi {
				parts = strings.Split(answer, ",")
			}
			for i, part := range parts {
				if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n >= 1 && n <= len(q.Options) {
					parts[i] = q.Options[n-1]
				}
			}
			answer = strings.Join(parts, ", ")
		}
		answers = append(answers, answer)
	}
	data, err := json.Marshal(answers)
	return string(data), err
}

func (app *App) question(ctx context.Context, text string) (string, error) {
	if !app.interactive {
		return "", errors.New("interactive answer required")
	}
	answer, err := app.perm.Prompt(ctx, permissions.Request{Question: text})
	return strings.TrimSpace(answer), err
}

// Recompute capabilities without replacing the active loop or its transcript.
// A batch has already been prepared, so newly approved tools are first
// callable on the next model step.
func (app *App) setPlanning(enabled bool) {
	app.mu.Lock()
	app.sess.PlanMode = enabled
	app.mu.Unlock()
	if monitor, ok := app.workspace.(ui.AgentMonitor); ok {
		monitor.AgentMode(false, !enabled && app.perm.Mode != permissions.ReadOnly)
	}
	app.refreshAgent()
}

func (app *App) refreshAgent() {
	planning := app.sess != nil && app.sess.PlanMode
	readonly := planning || app.perm.Mode == permissions.ReadOnly
	a := app.agent
	a.Tools, a.Todos = app.agentTools(toolScope{planning: planning, readonly: readonly}, app.ui.Log)
	a.Verify, a.StopChecks = app.agentChecks(false, readonly, a.Todos, app.ui.Log)
	a.GoalOwner = !readonly
	a.Messages[0].Content = app.systemPrompt(false, readonly)
	app.pushStatus()
}

func (app *App) busy() bool {
	app.mu.Lock()
	defer app.mu.Unlock()
	return app.cancel != nil
}

// TogglePlan switches plan mode on or off when no turn is running.
func (app *App) TogglePlan() {
	if app.busy() {
		app.ui.Log("Cannot toggle plan mode while a turn is running (press Esc to stop)")
		return
	}
	if app.sess == nil {
		return
	}
	if app.sess.PlanMode {
		app.planCommand("off")
	} else {
		app.planCommand("on")
	}
}

// CycleMode handles Shift+Tab: by default it cycles Ask -> Plan -> Auto-approve
// -> Ask (never unlocking writes if started in Read-only mode). When
// config.ShiftTabMode is "plan", it only toggles plan mode on and off.
func (app *App) CycleMode() {
	if app.jobs.RunningWithPrefix("agent ") > 0 && app.cfg.ShiftTabMode != "plan" {
		app.ui.Log("Wait for active agents before changing their permission mode")
		return
	}
	if app.cfg.ShiftTabMode == "plan" {
		app.TogglePlan()
		return
	}
	if app.busy() {
		app.ui.Log("Cannot switch mode while a turn is running (press Esc to stop)")
		return
	}
	if app.sess == nil {
		return
	}
	switch {
	case app.perm.Mode == permissions.ReadOnly:
		next := !app.sess.PlanMode
		if next {
			app.sess.Plan = ""
		}
		app.setPlanning(next)
		if next {
			app.ui.Log("Mode: Plan (read-only)")
		} else {
			app.ui.Log("Mode: Read-only")
		}
	case app.sess.PlanMode:
		app.perm.Mode = permissions.Allow
		app.setPlanning(false)
		app.ui.Log("Mode: Auto-approve")
	case app.perm.Mode == permissions.Allow:
		app.perm.Mode = permissions.Ask
		app.setPlanning(false)
		app.ui.Log("Mode: Ask approval")
	default:
		app.sess.Plan = ""
		app.setPlanning(true)
		app.ui.Log("Mode: Plan")
	}
	if err := app.save(); err != nil {
		app.ui.Error(err.Error())
	}
}

// The picker and Alt+T share the same levels and cycle order.
var thinkingOptions = []struct{ id, desc string }{
	{"default", "provider default"},
	{"low", "fast, light reasoning"},
	{"medium", "balanced reasoning"},
	{"high", "deep reasoning"},
	{"xhigh", "extra-high reasoning"},
	{"max", "maximum reasoning"},
	{"none", "disable extended reasoning"},
}

func (app *App) setThinking(label string) {
	level := label
	if level == "default" {
		level = ""
	}
	app.agent.ReasoningEffort, app.cfg.ReasoningEffort = level, level
	app.pushStatus()
	app.ui.Log("thinking: " + label)
}

func (app *App) CycleThinking() {
	if app.agent == nil || app.busy() {
		return
	}
	current := cmp.Or(app.agent.ReasoningEffort, "default")
	next := 0
	for i, opt := range thinkingOptions {
		if opt.id == current {
			next = (i + 1) % len(thinkingOptions)
			break
		}
	}
	app.setThinking(thinkingOptions[next].id)
}

func (app *App) planCommand(arg string) {
	switch arg {
	case "show":
		if app.sess.Plan == "" {
			app.ui.Log("No saved plan")
		} else {
			app.ui.Log(app.sess.Plan)
		}
		return
	case "off":
		app.setPlanning(false)
	case "approve":
		if !app.sess.PlanMode || app.sess.Plan == "" {
			app.ui.Error("No pending plan")
			return
		}
		app.setPlanning(false)
		if err := app.turn("Implement this approved plan:\n"+app.sess.Plan, "", false); err != nil {
			app.showError(err)
		}
		return
	default:
		if !app.sess.PlanMode {
			app.sess.Plan = ""
		}
		app.setPlanning(true)
		if arg != "" && arg != "on" {
			app.interactiveTurn(arg)
			return
		}
	}
	if app.sess.PlanMode {
		app.ui.Log("Plan mode enabled")
	} else {
		app.ui.Log("Plan mode disabled")
	}
	if err := app.save(); err != nil {
		app.ui.Error(err.Error())
	}
}

func (app *App) submitPlanTool() *tools.Tool {
	return &tools.Tool{Name: "exit_plan_mode", ReadOnly: true, MainArgKey: "-",
		Description: "Submit a complete plan for explicit user approval. Only an approved plan enables implementation.",
		Params: tools.Object([]string{"plan"}, map[string]any{
			"plan":    tools.Param("string", "Full proposed implementation and verification steps"),
			"options": map[string]any{"type": "array", "items": tools.Param("string", "Alternative approach")},
		}),
		Run: tools.Typed(func(ctx context.Context, in struct {
			Plan    string
			Options []string
		}) (string, error) {
			if !app.sess.PlanMode || strings.TrimSpace(in.Plan) == "" || len(in.Options) > 3 {
				return "", errors.New("submit one plan and up to three alternatives in plan mode")
			}
			proposal := in.Plan
			for i, opt := range in.Options {
				proposal += fmt.Sprintf("\n%d. %s", i+1, opt)
			}
			app.sess.Plan = proposal
			if !app.interactive {
				return "Plan saved. Present it to the user and stop. Approval requires an interactive session.", nil
			}
			reply, err := app.question(ctx, proposal+"\nApprove plan? Type yes, an option number, or feedback to revise.")
			if err != nil {
				return "", err
			}
			n, _ := strconv.Atoi(reply)
			if n >= 1 && n <= len(in.Options) {
				app.sess.Plan += "\nSelected: " + in.Options[n-1]
			} else if !strings.EqualFold(reply, "yes") && !strings.EqualFold(reply, "y") {
				return "Plan not approved. Stay in plan mode. Feedback: " + reply, nil
			}
			app.setPlanning(false)
			return "Approved. Implement the plan. Selection: " + reply, nil
		}),
	}
}

package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

const helpNotes = `Prefix with !cmd to run shell and attach output, or !!cmd without attaching.
Reference @path or @"path with spaces" in a prompt to attach a file.
Type while running to steer mid-turn, or /queue <msg> to queue a follow-up.
Type / for the command menu. ↑↓ select, Enter or Tab inserts, Esc closes.
Alt+Enter or Ctrl+J inserts a newline. Tab completes @paths.
Ctrl+O opens tool output. Ctrl+T inspects the latest thinking.
In -plain mode, end a line with \ to continue it. Ctrl-C interrupts a running turn.
In the TUI, Esc interrupts a running turn or denies an approval prompt.`

var builtinCommands = []ui.Command{
	{Name: "/goal", Arguments: "[objective|new text|budget unit value|pause|resume|cancel|replace text|status]", Description: "Manage an autonomous goal"},
	{Name: "/cron", Arguments: "[list|add EXPR prompt|once EXPR prompt|delete id]", Description: "Manage scheduled prompts"},
	{Name: "/tasks", Arguments: "[id|stop id]", Description: "List, inspect or stop background work"},
	{Name: "/agents", Description: "List profiles and resumable agents"},
	{Name: "/plan", Arguments: "[on|off|show|approve|request]", Description: "Plan without editing, then approve or revise"},
	{Name: "/diff", Arguments: "[path]", Description: "Preview latest native file changes"},
	{Name: "/undo", Arguments: "[path]", Description: "Restore latest native file changes"},
	{Name: "/new", Description: "Start a new session"},
	{Name: "/sessions", Description: "List sessions in this directory"},
	{Name: "/resume", Arguments: "[id]", Description: "Find and resume a saved session"},
	{Name: "/compact", Description: "Summarize older conversation to free context"},
	{Name: "/model", Arguments: "[name]", Description: "Show or switch the model"},
	{Name: "/thinking", Arguments: "[level]", Description: "Set reasoning effort"},
	{Name: "/output", Description: "Inspect recent tool output and diffs"},
	{Name: "/tools", Description: "List available tools"},
	{Name: "/skills", Description: "List available skills"},
	{Name: "/prompts", Description: "List prompt templates"},
	{Name: "/status", Description: "Show model, session and context usage"},
	{Name: "/queue", Arguments: "<message>", Description: "Queue a follow-up during a run"},
	{Name: "/help", Description: "Show commands and shortcuts"},
	{Name: "/exit", Description: "Quit theEngine"},
}

func (app *App) banner() string {
	parts := []string{"theEngine " + app.version}
	if app.sess.PlanMode {
		parts = append(parts, "Plan")
	}
	if label := app.permissionLabel(); label != "" {
		parts = append(parts, label)
	}
	parts = append(parts, app.agent.Model)
	if cwd, err := os.Getwd(); err == nil {
		if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(cwd, home) {
			cwd = "~" + strings.TrimPrefix(cwd, home)
		}
		parts = append(parts, cwd)
	}
	parts = append(parts, "session "+app.sess.ID, "/help for commands")
	return strings.Join(parts, " · ")
}

// Interactive runs the read-eval loop until the user exits.
func (app *App) Interactive() {
	u := app.ui
	u.Log(app.banner())
	if n := len(app.agent.Messages) - 1; n > 0 {
		u.Log(fmt.Sprintf("resumed %d messages", n))
		app.replaySession()
	}
	u.StartInput()
	for {
		line, ok := app.nextPrompt()
		if !ok {
			return
		}
		line = strings.TrimSpace(line)
		queued, isQueue := queuePrompt(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "!!"):
			app.runShellEscape(strings.TrimPrefix(line, "!!"), false)
		case strings.HasPrefix(line, "!"):
			app.runShellEscape(strings.TrimPrefix(line, "!"), true)
		case isQueue && queued == "":
			u.Log("Usage /queue <message>")
		case isQueue:
			app.interactiveTurn(queued)
		case strings.HasPrefix(line, "/"):
			if !app.command(line) {
				return
			}
		default:
			app.interactiveTurn(line)
		}
	}
}

func queuePrompt(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "/queue")
	if !ok || (rest != "" && strings.IndexFunc(rest, unicode.IsSpace) != 0) {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func (app *App) interactiveTurn(input string) {
	if err := app.Turn(input); err != nil {
		if errors.Is(err, context.Canceled) {
			app.ui.Error("interrupted")
		} else {
			app.showError(err)
		}
	}
}

func (app *App) showError(err error) {
	if app.workspace != nil {
		if _, joined := err.(interface{ Unwrap() []error }); !joined {
			if summary, ok := llm.ErrorSummary(err); ok {
				app.ui.Error(summary)
				if app.verbose {
					app.ui.Log(err.Error())
				}
				return
			}
		}
	}
	app.ui.Error("error: " + err.Error())
}

// PrintSessions lists the sessions started in dir, newest first.
func PrintSessions(dir string, print func(string)) {
	for _, s := range session.List(dir) {
		print(fmt.Sprintf("%s  %s  %s", s.ID, s.Updated.Format("2006-01-02 15:04"), s.Title()))
	}
}

// command handles a slash command and reports whether to keep running.
func (app *App) command(line string) bool {
	u := app.ui
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	cwd, _ := os.Getwd()
	switch cmd {
	case "/exit", "/quit":
		return false
	case "/help":
		var help strings.Builder
		help.WriteString("Commands\n")
		for _, cmd := range builtinCommands {
			label := strings.TrimSpace(cmd.Name + " " + cmd.Arguments)
			fmt.Fprintf(&help, "  %-20s %s\n", label, cmd.Description)
		}
		help.WriteByte('\n')
		help.WriteString(helpNotes)
		u.Log(help.String())
	case "/goal":
		app.goalCommand(arg)
	case "/cron":
		app.cronCommand(arg)
	case "/tasks":
		app.taskCommand(arg)
	case "/agents":
		u.Log("Profiles · " + strings.Join(app.profileNames(), ", "))
		for _, child := range app.sess.Children() {
			u.Log(fmt.Sprintf("%s · %s · %s", child.ID, child.Profile, textutil.OneLine(child.Summary, 80)))
		}
	case "/plan":
		app.planCommand(arg)
	case "/diff", "/undo":
		undo := cmd == "/undo"
		if undo && (app.perm.Mode == permissions.ReadOnly || app.sess.PlanMode) {
			u.Error("Cannot undo in read-only mode")
			break
		}
		msg, err := app.files.Review(arg, undo)
		if err != nil {
			u.Error(err.Error())
			break
		}
		u.Log(msg)
		if undo && strings.HasPrefix(msg, "Restored") {
			app.agent.Verification = agent.Unchecked
			app.pendingContext = append(app.pendingContext, "User ran /undo "+arg+". Re-read affected files before editing.")
			if err := app.save(); err != nil {
				u.Error(err.Error())
			}
		}
	case "/new":
		if err := app.Load(session.New(cwd, app.agent.Model)); err != nil {
			u.Error(err.Error())
			break
		}
		u.Log("new session " + app.sess.ID)
		app.replaySession()
	case "/sessions":
		found := false
		PrintSessions(cwd, func(s string) {
			found = true
			u.Log(s)
		})
		if !found {
			u.Log("no sessions found")
		}
	case "/resume":
		if arg == "" {
			sessions := session.List(cwd)
			switch {
			case len(sessions) == 0:
				u.Log("No saved sessions in this directory")
				return true
			case app.workspace != nil:
				var selected bool
				arg, selected = app.workspace.PickSession(sessions, app.sess.ID)
				if !selected {
					return true
				}
			default:
				u.Log("Use /resume <id> to open a saved session")
				PrintSessions(cwd, u.Log)
				return true
			}
		}
		s, err := session.LoadInDir(arg, cwd)
		if err != nil {
			u.Error(err.Error())
			break
		}
		prev := app.cfg.Model
		if s.Model != "" {
			app.cfg.Model = s.Model
		}
		if err := app.Load(s); err != nil {
			app.cfg.Model = prev
			u.Error(err.Error())
			break
		}
		u.Log(fmt.Sprintf("resumed %s (%d messages, model %s)", s.ID, len(app.agent.Messages)-1, app.agent.Model))
		app.replaySession()
	case "/output":
		if app.workspace != nil {
			app.workspace.InspectTools()
		} else {
			u.Log("Use the interactive terminal to inspect saved tool output")
		}
	case "/compact":
		ctx, done, err := app.begin()
		if err != nil {
			u.Error(err.Error())
			break
		}
		app.progress("Compacting context")
		err = app.agent.Compact(ctx)
		app.progress("")
		if err == nil {
			err = app.save()
		}
		done()
		app.pushStatus()
		if err != nil {
			if app.workspace != nil {
				app.showError(err)
			} else {
				u.Error(err.Error())
			}
		}
	case "/model":
		if arg != "" {
			app.agent.Model, app.cfg.Model = arg, arg
			app.pushStatus()
		}
		u.Log("model: " + app.agent.Model)
	case "/thinking":
		switch arg {
		case "":
			level := app.agent.ReasoningEffort
			if level == "" {
				level = "default"
			}
			u.Log("thinking: " + level)
		case "default":
			app.agent.ReasoningEffort, app.cfg.ReasoningEffort = "", ""
			u.Log("thinking: default")
		case "off", "none":
			app.agent.ReasoningEffort, app.cfg.ReasoningEffort = "none", "none"
			u.Log("thinking: none")
		case "low", "medium", "high":
			app.agent.ReasoningEffort, app.cfg.ReasoningEffort = arg, arg
			u.Log("thinking: " + arg)
		default:
			u.Error("usage: /thinking [default|off|low|medium|high]")
		}
		app.pushStatus()
	case "/tools":
		for _, t := range app.agent.Tools {
			if app.perm.BlocksTool(t) {
				continue
			}
			name := t.Name
			if t.Deferred() {
				name += " (on demand)"
			}
			u.Log(fmt.Sprintf("%-28s %s", name, textutil.OneLine(t.Description, 80)))
		}
	case "/skills":
		if len(app.skills) == 0 {
			u.Log("no skills found")
		}
		for _, s := range app.skills {
			u.Log(fmt.Sprintf("%-20s %s", s.Name, s.Description))
		}
	case "/prompts":
		if len(app.prompts) == 0 {
			u.Log("no prompt templates found")
		}
		for _, p := range app.prompts {
			if p.Description != "" {
				u.Log(fmt.Sprintf("/%-19s %s", p.Name, p.Description))
			} else {
				u.Log("/" + p.Name)
			}
		}
	case "/status":
		status := fmt.Sprintf("model %s · session %s · ~%d/%d tokens · permission %s",
			app.agent.Model, app.sess.ID, app.agent.Tokens(), app.agent.ContextWindow, cmp.Or(app.permissionLabel(), app.perm.Mode))
		if app.sess.PlanMode {
			status += " · plan mode"
		}
		if g := app.goal.Snapshot(); g.Objective != "" {
			status += fmt.Sprintf(" · goal %s (%d steps, %d tokens)", g.Status, g.Steps, g.Tokens)
		}
		if app.agent.ReasoningEffort != "" {
			status += " · thinking " + app.agent.ReasoningEffort
		}
		if st := app.agent.Stats(); st.PromptTokens > 0 {
			status += fmt.Sprintf(" · cache %d%% (%d/%d)", st.CachedTokens*100/st.PromptTokens, st.CachedTokens, st.PromptTokens)
		}
		u.Log(status)
	default:
		name := strings.TrimPrefix(cmd, "/")
		for _, p := range app.prompts {
			if p.Name == name {
				app.interactiveTurn(expandTemplate(p.Body, arg))
				return true
			}
		}
		u.Error("unknown command " + cmd + " (try /help)")
	}
	return true
}

// The stable execution key survives restart. The numeric handle is local to
// the current terminal and is also used by unsaved shell escapes.
func (app *App) replaySession() {
	if app.workspace == nil {
		return
	}
	const limit = 60
	entries := app.sess.Activities
	var recent []agent.ToolActivity
	for _, v := range entries[max(0, len(entries)-limit):] {
		e := agent.NewToolActivity(v.Name, v.Target)
		e.Key, e.RunID, e.PromptID, e.Step, e.CallID = v.ID, v.RunID, v.PromptID, v.Step, v.CallID
		e.Output, e.State, e.Diff, e.Duration = v.Output, agent.ToolState(v.State), v.Diff, v.Duration
		recent = append(recent, e)
	}
	app.workspace.Replay(app.sess.History, recent)
}

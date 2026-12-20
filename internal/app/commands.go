package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"

	"slices"
	"strings"
	"time"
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
While running, /tokens, /status, /output, /help, /queue and /goal pause work directly.
Type / for the command menu. ↑↓ select, Enter or Tab inserts, Esc closes.
Shift+Tab cycles mode. Alt+T cycles thinking effort.
During approval, y allows once, n denies, a remembers until exit, f gives feedback and d shows full bash arguments.
Ctrl+L clears the screen. Ctrl+R searches project history. Alt+Enter or Ctrl+J inserts a newline. Tab completes @paths or fuzzy file names.
Ctrl+O opens tool output. In a result, / searches and n/N jump between matches. Ctrl+T inspects the latest thinking.
In -plain mode, end a line with \ to continue it. Ctrl-C interrupts a running turn.
In the TUI, Esc interrupts a running turn or denies an approval prompt.`

var builtinCommands = []ui.Command{
	{Name: "/checkpoints", Description: "List saved turn checkpoints"},
	{Name: "/rewind", Arguments: "ID [files|chat|both]", Description: "Restore state before a turn"},
	{Name: "/worktrees", Arguments: "[diff ID|apply ID|discard ID]", Description: "Review isolated agents"},
	{Name: "/goal", Arguments: "[objective|new text|budget unit value|pause|resume|cancel|replace text|status]", Description: "Manage an autonomous goal"},
	{Name: "/cron", Arguments: "[list|add EXPR prompt|once EXPR prompt|delete id]", Description: "Manage scheduled prompts"},
	{Name: "/tasks", Arguments: "[id|stop id]", Description: "List, inspect or stop background work"},
	{Name: "/agents", Description: "List profiles and resumable agents"},
	{Name: "/plan", Arguments: "[on|off|show|approve|request]", Description: "Plan without editing, then approve or revise"},
	{Name: "/diff", Arguments: "[path]", Description: "Preview latest native file changes"},
	{Name: "/undo", Arguments: "[path]", Description: "Restore latest native file changes"},
	{Name: "/copy", Arguments: "[last|diff|plan]", Description: "Copy last response, diff, or plan to clipboard"},
	{Name: "/new", Description: "Start a new session"},
	{Name: "/rename", Arguments: "<title>", Description: "Rename the current session"},
	{Name: "/sessions", Description: "List sessions in this directory"},
	{Name: "/resume", Arguments: "[id]", Description: "Find and resume a saved session"},
	{Name: "/compact", Description: "Summarize older conversation to free context"},
	{Name: "/model", Arguments: "[name]", Description: "Show or switch the model"},
	{Name: "/thinking", Arguments: "[default|none|low|medium|high|xhigh|max]", Description: "Set reasoning effort"},
	{Name: "/output", Description: "Inspect recent tool output and diffs"},
	{Name: "/tools", Description: "List available tools"},
	{Name: "/skills", Description: "List available skills"},
	{Name: "/prompts", Description: "List prompt templates"},
	{Name: "/status", Description: "Show model, session and context usage"},
	{Name: "/tokens", Description: "Show token usage, cache hit rate, cost and context bar"},
	{Name: "/queue", Arguments: "<message>", Description: "Queue a follow-up during a run"},
	{Name: "/help", Description: "Show commands and shortcuts"},
	{Name: "/exit", Description: "Quit theEngine"},
}

func (app *App) banner() string {
	parts := []string{"theEngine " + app.version}
	// Plain mode has no persistent status line.
	if app.workspace == nil {
		if app.sess.PlanMode {
			parts = append(parts, "Plan")
		}
		parts = append(parts, app.permissionLabel(), app.agent.Model, "thinking "+cmp.Or(app.agent.ReasoningEffort, "default"))
	}
	if cwd, err := os.Getwd(); err == nil {
		if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(cwd, home) {
			cwd = "~" + strings.TrimPrefix(cwd, home)
		}
		parts = append(parts, cwd)
	}
	if app.workspace == nil {
		parts = append(parts, "session "+app.sess.ID)
	}
	parts = append(parts, "/help")
	return strings.Join(parts, " · ")
}

// ResumeID returns the current session only once it has been persisted.
func (app *App) ResumeID() string {
	if app.sess == nil || app.sess.Revision == 0 {
		return ""
	}
	return app.sess.ID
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
	if app.interactive {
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
	case "/checkpoints":
		app.listCheckpoints()
	case "/rewind":
		if err := app.rewind(arg); err != nil {
			u.Error(err.Error())
		}
	case "/worktrees":
		if err := app.worktrees(arg); err != nil {
			u.Error(err.Error())
		}
	case "/exit", "/quit":
		return false
	case "/help":
		if view, ok := app.workspace.(interface{ ShowHelp(string) }); ok {
			view.ShowHelp(helpNotes)
			break
		}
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
			app.refreshGitStatus()
			app.pushStatus()
			if err := app.save(); err != nil {
				u.Error(err.Error())
			}
		}
	case "/copy":
		app.copyCommand(arg)
	case "/rename":
		title := textutil.OneLine(arg, 120)
		if title == "" {
			u.Log(fmt.Sprintf("session title: %s (usage: /rename <title>)", app.sess.Title()))
			break
		}
		app.sess.Summary = title
		if err := app.save(); err != nil {
			u.Error(err.Error())
			break
		}
		u.Log("session renamed: " + title)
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
		app.modelCommand(arg)
	case "/thinking":
		app.thinkingCommand(arg)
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
	case "/tokens", "/token":
		u.Log(app.formatTokensReport(false))
	case "/status":
		u.Log(app.formatStatusSummary(false))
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

func (app *App) modelCommand(name string) {
	if name == "" {
		picker, ok := app.workspace.(ui.ChoicePicker)
		if !ok {
			app.ui.Log("model: " + app.agent.Model)
			return
		}
		app.progress("Loading models")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		fetched, err := app.llm.ListModels(ctx)
		cancel()
		app.progress("")

		names := []string{app.agent.Model, app.cfg.SubagentModel}
		names = append(names, slices.Sorted(maps.Keys(app.cfg.Pricing))...)
		names = append(names, fetched...)
		seen := make(map[string]bool, len(names))
		choices := make([]ui.Choice, 0, len(names))
		for _, id := range names {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			var details []string
			if id == app.agent.Model {
				details = append(details, "current")
			}
			if _, priced := lookupModelPrice(id, app.cfg.Pricing); priced {
				details = append(details, "priced")
			}
			choices = append(choices, ui.Choice{ID: id, Title: id, Detail: strings.Join(details, " · ")})
		}
		if err != nil && len(choices) <= 1 {
			app.ui.Log("model: " + app.agent.Model + " (could not list models: " + err.Error() + ")")
			return
		}
		name, ok = picker.PickChoice("Select model", choices)
		if !ok {
			return
		}
	}
	app.agent.Model, app.cfg.Model = name, name
	app.pushStatus()
	app.ui.Log("model: " + name)
}

func (app *App) thinkingCommand(arg string) {
	level := strings.ToLower(arg)
	if level == "" {
		current := cmp.Or(app.agent.ReasoningEffort, "default")
		picker, ok := app.workspace.(ui.ChoicePicker)
		if !ok {
			app.ui.Log("thinking: " + current)
			return
		}
		choices := make([]ui.Choice, 0, len(thinkingOptions))
		for _, opt := range thinkingOptions {
			detail := opt.desc
			if opt.id == current {
				detail = "current · " + detail
			}
			choices = append(choices, ui.Choice{ID: opt.id, Title: opt.id, Detail: detail})
		}
		level, ok = picker.PickChoice("Thinking effort", choices)
		if !ok {
			return
		}
	}
	if level == "off" {
		level = "none"
	}
	for _, opt := range thinkingOptions {
		if opt.id == level {
			app.setThinking(level)
			return
		}
	}
	app.ui.Error("usage: /thinking [default|none|low|medium|high|xhigh|max]")
}

// Package app wires configuration, tools and the terminal UI together and
// owns the main agent.
package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/automation"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/lsp"
	"github.com/adityaanilraut/theEngine/internal/mcp"
	"github.com/adityaanilraut/theEngine/internal/orchestration"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/skills"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type App struct {
	team              *orchestration.Registry
	reviewedTree      string
	reviewedPatch     [32]byte
	cfg               config.Config
	version           string
	llm               *llm.Client
	configured        *llm.Client
	configuredWindows map[string]int
	initialModel      string
	connectionName    string
	children          childUsage
	ui                ui.Frontend
	workspace         ui.Workspace
	perm              *permissions.Permissions
	jobs              *tools.Jobs
	priorJobID        int
	files             *tools.Workspace
	goal              *automation.Tracker
	todos             *tools.TodoStore
	tools             []*tools.Tool // shared by the main agent and subagents
	skills            []skills.Skill
	prompts           []PromptTemplate
	mcp               []*mcp.Client
	agent             *agent.Agent
	sess              *session.Session
	verbose           bool
	interactive       bool
	enableTodos       bool
	finalOnly         bool
	pendingContext    []string
	memory            projectMemory

	mu       sync.Mutex
	cancel   context.CancelFunc // cancels the running turn
	canceled bool               // whether Ctrl-C was already pressed for the active turn

	sigCh     chan os.Signal
	closeOnce sync.Once
}

// New builds the app. When interactive is false, tool calls that need
// approval are denied instead of prompting.
func New(cfg config.Config, u ui.Frontend, interactive bool, version string) *App {
	app := &App{
		cfg:         cfg,
		version:     version,
		ui:          u,
		llm:         newModelClient(cfg, cfg.BaseURL, cfg.APIKey),
		perm:        &permissions.Permissions{Mode: cfg.Permission, Allow: cfg.Allow, Deny: cfg.Deny},
		interactive: interactive,
	}
	app.configured, app.initialModel = app.llm, cfg.Model
	if interactive {
		app.perm.Ask = u.Ask
		app.workspace, _ = u.(ui.Workspace)
		app.skills = skills.Load(skillDirs()...)
	} else {
		app.skills = skills.Load(projectSkillDirs()...)
	}
	app.prompts = loadPromptTemplates(promptDirs()...)
	app.jobs = tools.NewJobs()
	app.jobs.Notify = func(line string) {
		// AgentMonitor already tracks background subagent state in its own panel.
		if _, ok := app.workspace.(ui.AgentMonitor); ok && strings.HasPrefix(line, "Task ") && strings.Contains(line, "] agent ") {
			return
		}
		u.Log(line)
	}
	app.tools = tools.NativeWithJobs(app.jobs)
	if cfg.LSP {
		app.tools = append(app.tools, lsp.Tool())
	}
	if len(app.skills) > 0 {
		app.tools = append(app.tools, skills.Tool(app.skills))
	}
	if cfg.SearchURL != "" || os.Getenv("BRAVE_SEARCH_API_KEY") != "" {
		app.tools = append(app.tools, tools.WebSearch(cfg.SearchURL))
	}
	app.tools = append(app.tools, app.connectMCP()...)
	return app
}

// SetVerbose enables or disables detailed step, token, cache and retry logs.
func (app *App) SetVerbose(v bool) {
	app.verbose = v
	if app.agent != nil {
		app.agent.Verbose = v
	}
}

// SetEnableTodos enables the todo_write tool in headless mode.
func (app *App) SetEnableTodos(v bool) {
	app.enableTodos = v
}

// projectSkillDirs lists project-local skill directories.
func projectSkillDirs() []string {
	var dirs []string
	for _, d := range []string{".theengine", ".agents", ".claude"} {
		dirs = append(dirs, filepath.Join(d, "skills"))
	}
	return dirs
}

// skillDirs lists skill directories, project before user.
func skillDirs() []string {
	dirs := projectSkillDirs()
	dirs = append(dirs, filepath.Join(config.HomeDir(), "skills"))
	if home, err := os.UserHomeDir(); err == nil {
		for _, d := range []string{".agents", ".claude"} {
			dirs = append(dirs, filepath.Join(home, d, "skills"))
		}
	}
	return dirs
}

// connectMCP starts all configured MCP servers in parallel and deduplicates
// their tool names globally in deterministic server-name order.
func (app *App) connectMCP() []*tools.Tool {
	if len(app.cfg.MCPServers) == 0 {
		return nil
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	byServer := map[string][]*tools.Tool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, server := range app.cfg.MCPServers {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(sigCtx, 30*time.Second)
			defer cancel()
			c, serverTools, err := mcp.Connect(ctx, name, server, app.version)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				app.ui.Error(fmt.Sprintf("MCP server %s unavailable: %v", name, err))
				return
			}
			app.mcp = append(app.mcp, c)
			byServer[name] = serverTools
		})
	}
	wg.Wait()

	names := slices.Sorted(maps.Keys(byServer))

	seen := map[string]bool{}
	var ts []*tools.Tool
	for _, name := range names {
		for _, t := range byServer[name] {
			t.Name = mcp.UniqueToolName(t.Name, seen)
			ts = append(ts, t)
		}
	}
	slices.SortFunc(ts, func(a, b *tools.Tool) int { return cmp.Compare(a.Name, b.Name) })
	return ts
}

func (app *App) Close() {
	app.closeOnce.Do(func() {
		app.mu.Lock()
		if app.cancel != nil {
			app.cancel()
		}
		ch := app.sigCh
		app.sigCh = nil
		app.mu.Unlock()
		if ch != nil {
			signal.Stop(ch)
			close(ch)
		}
		if app.jobs != nil {
			app.jobs.KillAll()
		}
		for _, c := range app.mcp {
			c.Close()
		}
		if app.sess != nil {
			app.sess.Release()
		}

	})
}

type subagentOptions struct {
	member   member
	ReadOnly bool
	Model    string
	MaxSteps int
	Tools    []string
}

func (app *App) agentChecks(sub, readonly bool, todoStore *tools.TodoStore, log func(string)) (agent.StopCheck, []agent.StopCheck) {
	var stopChecks []agent.StopCheck
	if todoStore != nil {
		stopChecks = append(stopChecks, agent.CheckUnfinishedTodos(todoStore))
	}
	var verify agent.StopCheck
	if !sub && !readonly {
		if strings.TrimSpace(strings.Join(app.cfg.Verify, " ")) != "" {
			verify = app.verifyCheck(log)
		} else {
			stopChecks = append(stopChecks, agent.CheckUnverifiedEdits())
		}
	}
	return verify, stopChecks
}

func (app *App) newAgent(sub bool, log func(string), opts subagentOptions) *agent.Agent {
	planning := app.sess != nil && app.sess.PlanMode
	readonly := planning || opts.ReadOnly || app.perm.Mode == permissions.ReadOnly
	ts, todoStore := app.agentTools(toolScope{
		member: opts.member, child: sub, planning: planning, readonly: readonly, allow: opts.Tools,
	}, log)
	verify, stopChecks := app.agentChecks(sub, readonly, todoStore, log)
	model := app.cfg.Model
	if sub {
		model = cmp.Or(opts.Model, app.cfg.SubagentModel, app.cfg.Model)
	}
	maxSteps := app.cfg.MaxSteps
	if sub && opts.MaxSteps > 0 {
		if maxSteps > 0 {
			maxSteps = min(opts.MaxSteps, maxSteps)
		} else {
			maxSteps = opts.MaxSteps
		}
	}
	perm := app.perm
	if opts.ReadOnly {
		perm = &permissions.Permissions{Mode: permissions.ReadOnly, Deny: slices.Clone(app.perm.Deny)}
	}

	cacheKey := ""
	if app.sess != nil {
		// Fresh sessions in one project share routing affinity. Providers
		// still require an exact prefix. Keep local paths out of the key.
		sum := sha256.Sum256([]byte(filepath.Clean(app.sess.Dir)))
		cacheKey = fmt.Sprintf("theengine-%x", sum[:16])
		if sub {
			if readonly {
				cacheKey += ":sub-ro"
			} else {
				cacheKey += ":sub"
			}
		}
	}

	a := &agent.Agent{
		LLM:             app.llm,
		ProjectContext:  projectContext,
		Model:           model,
		ReasoningEffort: app.cfg.ReasoningEffort,
		CacheKey:        cacheKey,
		Tools:           ts,
		Files:           app.files,
		Goal:            app.goal,
		GoalOwner:       !sub && !readonly,
		Todos:           todoStore,
		Messages:        []llm.Message{{Role: "system", Content: app.systemPrompt(sub, readonly)}},
		Perm:            perm,
		MaxSteps:        maxSteps,
		MaxTokens:       app.cfg.MaxTokens,
		ContextWindow:   app.modelWindow(app.llm, model),
		Verbose:         app.verbose,
		Log:             log,
		StopChecks:      stopChecks,
		Verify:          verify,
	}
	a.SetMemory(app.memory.prompt())
	if app.team != nil {
		bindInbox(a, app.team, cmp.Or(opts.member.id, orchestration.Main))
	}
	return a
}

func (app *App) verifyCheck(log func(string)) agent.StopCheck {
	cmds := slices.Clone(app.cfg.Verify)
	return func(ctx context.Context, state agent.TurnState) (string, error) {
		if !state.EditedSinceVerify {
			return "", nil
		}
		checks, reused := remainingChecks(cmds, state.EditedFiles, state.RootCommands)
		if log != nil && reused > 0 {
			log(fmt.Sprintf("  ✓ %d check(s) already passed", reused))
		}
		for _, cmd := range checks {
			cmd = strings.TrimSpace(cmd)
			if cmd == "" {
				continue
			}
			if log != nil {
				log("▸ verify " + textutil.OneLine(cmd, 120))
			}
			out, err := tools.RunCommand(ctx, cmd, protect.From(ctx).Root, 120*time.Second)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if err != nil {
				if log != nil {
					log("  ✗ verify: " + textutil.OneLine(err.Error(), 120))
				}
				return fmt.Sprintf("Verification command failed (%s): %v\n\n%s\n\nFix the failure and verify again before concluding.",
					cmd, err, textutil.Truncate(out, 8000)), nil
			}
			if log != nil {
				log("  ✓ verify " + textutil.OneLine(cmd, 80))
			}
		}
		return "", nil
	}
}

// Load makes s the current session with a fresh main agent.
func (app *App) Load(s *session.Session) error {
	if app.sess != nil && s.ID == app.sess.ID {
		s = app.sess
	}
	target, err := app.sessionTarget(s)
	if err != nil {
		return err
	}
	if err := s.Acquire(); err != nil {
		return err
	}
	if app.jobs != nil && app.sess != nil {
		app.jobs.Reset()
	}
	files, err := tools.OpenWorkspace(filepath.Join(config.HomeDir(), "undo", s.ID+".json"), app.cfg.WorkspaceDirs...)
	if err != nil {
		if app.sess != s {
			s.Release()
		}
		return err
	}
	team, err := app.openTeam(s.ID, target)
	if err != nil {
		if app.sess != s {
			s.Release()
		}
		return err
	}
	// A confirmed migration must survive exit even if the user sends no prompt.
	if s.Revision > 0 && (s.Connection != target.ref || s.Endpoint != target.fingerprint()) {
		oldRef, oldEndpoint := s.Connection, s.Endpoint
		s.Connection, s.Endpoint = target.ref, target.fingerprint()
		if err := s.Save(); err != nil {
			s.Connection, s.Endpoint = oldRef, oldEndpoint
			if app.sess != s {
				s.Release()
			}
			return err
		}
	}
	files.SetAllowExternalReads(app.cfg.AllowExternalReads)
	app.files = files
	if app.sess != nil && app.sess != s {
		app.sess.Release()
	}
	app.sess = s
	app.team = team
	app.memory = projectMemory{path: memoryPath(s.Dir)}
	if err := app.memory.load(); err != nil {
		app.ui.Error("Project memory unavailable: " + err.Error())
	}
	app.llm, app.connectionName = target.client, target.name
	s.Connection, s.Model, s.Endpoint = target.ref, target.model, target.fingerprint()
	app.cfg.Model = target.model
	if monitor, ok := app.workspace.(ui.AgentMonitor); ok {
		monitor.AgentMode(true, !s.PlanMode && app.perm.Mode != permissions.ReadOnly)
	}
	if s.Goal.Status == "active" {
		s.Goal.Status = "paused"
		app.ui.Log("Saved goal paused. Use /goal resume to continue.")
	}
	app.goal = automation.NewTracker(s.Goal)
	app.pendingContext = nil
	app.todos = tools.NewTodoStore(s.Todos...)
	app.agent = app.newAgent(false, app.ui.Log, subagentOptions{})
	app.agent.ToolDisplay = app.workspace != nil
	app.agent.Journal = app.journal
	if app.jobs != nil {
		app.agent.Notices = app.jobs.Pending
		app.agent.GoalBusy = func() bool { return app.jobs.RunningAfter(app.priorJobID) }
	}
	app.agent.Verification = agent.VerificationState(s.Verification)
	if s.LastOutcome == "running" {
		app.ui.Log("Previous run was interrupted. Review saved tool results before continuing.")
	}
	if s.Verification == "failed" {
		app.ui.Log("Previous verification failed. Changes still need verification.")
	}
	if len(s.Messages) == 0 {
		s.History = slices.Clone(app.agent.Messages)
	}
	app.agent.Checkpoint = func(add []llm.Message) error {
		s.History = append(s.History, add...)
		return app.save()
	}
	for _, e := range s.Recovered {
		app.ui.Log(fmt.Sprintf("Recovered %s (%s): %s", e.Name, e.State, textutil.OneLine(e.Target, 100)))
	}
	if app.interactive {
		app.agent.OnQueue = app.ui.UpdateQueue
		app.agent.PrepareQueuedInput = func(text string) (string, []llm.Image) {
			return expandAtFiles(text, app.ui.Log, app.files)
		}
	}
	history := s.Messages
	if len(history) > 0 && history[0].Role == "system" {
		history = history[1:]
	}
	app.agent.Messages = append(app.agent.Messages, history...)
	app.agent.RestoreStats(savedUsage(s))
	app.children.load(s)
	app.refreshGitStatus()
	app.pushStatus()
	return nil
}

func (app *App) SetFinalOnly(enabled bool) { app.finalOnly = enabled }

func (app *App) journal(e agent.ToolActivity) error {
	return recordActivity(app.sess, e)
}

func recordActivity(s *session.Session, e agent.ToolActivity) error {
	a := session.Activity{ID: e.Key, CallID: e.CallID, RunID: e.RunID, PromptID: e.PromptID, Step: e.Step, Name: e.Name, Target: e.Target, State: string(e.State), Output: e.Output, Diff: e.Diff, Duration: e.Duration}
	if e.State == agent.ToolRunning {
		return s.RecordMutation(a)
	}
	return s.RecordResult(a)
}

// begin returns a context for one unit of work that Ctrl-C cancels.
func (app *App) begin() (context.Context, func(), error) {
	app.mu.Lock()
	if app.cancel != nil {
		app.mu.Unlock()
		return nil, nil, errors.New("another operation is still running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.cancel = cancel
	app.canceled = false
	app.mu.Unlock()
	policy := app.cfg.Sandbox
	policy.Root, _ = os.Getwd()
	return policy.Context(ctx), func() {
		cancel()
		app.mu.Lock()
		app.cancel = nil
		app.canceled = false
		app.mu.Unlock()
	}, nil
}

// HandleInterrupts makes Ctrl-C cancel the running turn, or exit when idle
// (or on a second Ctrl-C if the turn is still unwinding).
func (app *App) HandleInterrupts() {
	ch := make(chan os.Signal, 1)
	app.mu.Lock()
	app.sigCh = ch
	app.mu.Unlock()
	signal.Notify(ch, os.Interrupt)
	go func() {
		for range ch {
			if !app.Interrupt() {
				fmt.Fprintln(os.Stderr)
				app.Close()
				os.Exit(130)
			}
		}
	}()
}

// Interrupt cancels the running turn. It reports false when nothing is
// running or a cancel is already in progress, so the caller can decide
// whether to quit instead.
func (app *App) Interrupt() bool {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.cancel == nil || app.canceled {
		return false
	}
	app.canceled = true
	app.cancel()
	return true
}

func (app *App) permissionLabel() string {
	switch app.perm.Mode {
	case permissions.Allow:
		return "Auto-approve"
	case permissions.Ask:
		return "Ask approval"
	case permissions.ReadOnly:
		return "Read-only"
	default:
		return ""
	}
}

// pushStatus sends the current model, context usage and permission mode to
// the UI's status line.
func (app *App) pushStatus() {
	if app.agent == nil {
		return
	}
	stats := app.children.total(app.agent.Stats())
	cost, _, _, hasCost := estimateCost(app.agent.Model, stats, app.cfg.Pricing)

	app.ui.Status(ui.Status{
		Plan:       app.sess != nil && app.sess.PlanMode,
		Permission: app.permissionLabel(),
		Model:      app.modelLabel(),

		Tokens:      app.agent.Tokens(),
		ContextSize: app.agent.ContextWindow,
		InputBudget: app.agent.InputBudget(),
		PromptTok:   stats.PromptTokens,
		CompTok:     stats.CompletionTokens,
		CachedTok:   stats.CachedTokens,
		Cost:        cost,
		HasCost:     hasCost,
		Thinking:    app.agent.ReasoningEffort,
	})
}

// Commands lists slash commands and prompt templates for the command menu.
func (app *App) Commands() []ui.Command {
	commands := slices.Clone(builtinCommands)
	for _, p := range app.prompts {
		commands = append(commands, ui.Command{Name: "/" + p.Name, Arguments: "[args]", Description: cmp.Or(p.Description, "Run a prompt template")})
	}
	slices.SortStableFunc(commands, func(a, b ui.Command) int { return cmp.Compare(a.Name, b.Name) })
	return slices.CompactFunc(commands, func(a, b ui.Command) bool { return a.Name == b.Name })
}

// Turn runs one user message through the main agent and saves the session.
func (app *App) Turn(input string) error {
	return app.TurnWithStdin(input, "")
}

// TurnWithStdin keeps literal pipeline data separate from authored @references.
func (app *App) TurnWithStdin(input, stdin string) error {
	return app.turn(input, stdin, true)
}

// Only typed input can attach local files or consume queued shell output.
func (app *App) turn(input, stdin string, typed bool) error {
	ctx, done, err := app.begin()
	if err != nil {
		return err
	}
	defer done()

	defer app.watchMutations()()
	var images []llm.Image
	if typed {
		input, images = expandAtFiles(input, app.ui.Log, app.files)
		if stdin != "" {
			input = strings.TrimSpace(input + "\n\n" + stdin)
		}
		if len(app.pendingContext) > 0 {
			input = strings.Join(app.pendingContext, "\n\n") + "\n\n" + input
			app.pendingContext = nil
		}
	}
	active := app.agent
	var idle func()
	var streamed bool
	var phase agent.EventKind
	var runID string
	if app.workspace != nil {
		defer app.workspace.Progress("", time.Time{})
	}
	active.OnEvent = func(event agent.Event) {
		switch event.Kind {
		case agent.RunStart:
			runID = event.RunID
			app.sess.LastOutcome = "running"
			if app.interactive {
				idle = app.ui.SetBusyHandler(func(line string) {
					app.queueInput(ctx, active, line)
				})
			}
		case agent.ToolEvent:
			if app.workspace != nil {
				app.workspace.ToolActivity(event.Tool)
			}
		case agent.InputEvent:
			if app.workspace != nil {
				app.workspace.QueuedMessage(event.InputKind, event.Text)
			}
		case agent.RetryEvent:
			if app.workspace != nil {
				app.workspace.Progress(fmt.Sprintf("Retry %d", event.Attempt), time.Now().Add(event.Delay))
			}
			if app.verbose {
				app.ui.Log(fmt.Sprintf("[retry %d] waiting %s after error: %v", event.Attempt, event.Delay.Round(10*time.Millisecond), event.Err))
			}
		case agent.DraftRejected:
			app.ui.Log("  [draft rejected: " + event.Text + "]")
		case agent.TextDelta:
			if app.finalOnly {
				break
			}
			if phase != agent.TextDelta {
				app.progress("Writing response")
			}
			streamed = true
			app.ui.Text(event.Text)
		case agent.ReasoningDelta:
			if phase != agent.ReasoningDelta {
				app.progress("Thinking")
			}
			app.ui.Reasoning(event.Text)
		case agent.TurnStart:
			app.progress("Waiting for model")
		case agent.CompactionStart:
			app.progress("Compacting context")
		case agent.CompactionEnd:
			app.progress("Preparing next step")
			app.pushStatus()
		case agent.ChecksStart:
			app.progress("Checking results")
		case agent.TurnEnd:
			app.ui.EndTurn()
			app.pushStatus()
			if event.Outcome == agent.Superseded && streamed {
				app.ui.Log("  [draft superseded by steering]")
			}
			if app.interactive && streamed && errors.Is(event.Err, context.Canceled) && event.Text == "" {
				app.ui.Log("  [response interrupted]")
			}
			streamed = false
		case agent.RunEnd:
			app.sess.LastOutcome = string(event.Outcome)
			if idle != nil {
				idle()
			}
		}
		phase = event.Kind
	}
	defer func() { active.OnEvent = nil }()
	if app.jobs != nil {
		app.priorJobID = app.jobs.LastID()
	}
	answer, err := active.RunWithImages(ctx, input, images)
	if err != nil && app.jobs != nil {
		app.jobs.StopAttached(app.priorJobID)
	}
	if err != nil && app.goal != nil {
		state := app.goal.Snapshot()
		if state.Status == "active" {
			if app.jobs != nil {
				app.jobs.StopAfter(app.priorJobID)
			}
			_ = app.goal.Update("paused")
			app.ui.Log("Goal paused. Use /goal status to review it.")
		}
	}
	if app.interactive && runID != "" {
		if files, added, removed := app.files.ChangeStats(runID); files > 0 {
			noun := "files"
			if files == 1 {
				noun = "file"
			}
			summary := fmt.Sprintf("%d %s changed · +%d −%d", files, noun, added, removed)
			if active.Verify != nil {
				switch active.Verification {
				case agent.Verified:
					summary += " · ✓ Verified"
				case agent.VerificationFailed:
					summary += " · ✗ Verification failed"
				}
			}
			app.ui.Log(summary)
		}
	}
	app.progress("Saving session")
	app.refreshGitStatus()
	app.pushStatus()
	if saveErr := app.save(); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	if err == nil && app.finalOnly {
		app.ui.Text(answer)
		app.ui.EndTurn()
	}
	return err
}

func (app *App) progress(label string) {
	if app.workspace != nil {
		app.workspace.Progress(label, time.Time{})
	}
}

func (app *App) queueInput(ctx context.Context, active *agent.Agent, line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	switch {
	case app.teamCommand(line):
		return
	case line == "/memory" || strings.HasPrefix(line, "/memory "):
		app.ui.Log("Use /memory after the active turn finishes.")
		return
	case line == "/model" || strings.HasPrefix(line, "/model "):
		app.ui.Log("Open /model after the active turn finishes.")
		return
	case line == "/goal pause" && app.goal.Snapshot().Status == "active":
		app.Interrupt()
		return
	case line == "/tokens" || line == "/token":
		app.ui.Log(app.formatTokensReport(true))
		return
	case line == "/status":
		app.ui.Log(app.formatStatusSummary(true))
		return
	case line == "/output":
		if app.workspace != nil {
			app.workspace.InspectTools()
		} else {
			app.ui.Log("Use the interactive terminal to inspect saved tool output")
		}
		return
	case line == "/help":
		app.ui.Log(helpNotes)
		return
	}
	queued, followUp := queuePrompt(line)
	if followUp {
		line = queued
	}
	if line == "" {
		return
	}
	if !active.QueueInput(ctx, line, followUp) {
		app.ui.RestoreInput([]string{line})
	} else if !followUp && active.Acting() {
		app.ui.Log("  [steering queued until the current tool batch finishes]")
	}
}

func (app *App) runShellEscape(cmd string, attach bool) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return
	}
	ctx, done, err := app.begin()
	if err != nil {
		app.ui.Error(err.Error())
		return
	}
	defer done()
	defer app.startCheckpoint(app.checkpointState())()
	app.progress("Running shell command")
	defer app.progress("")
	update := func(line string) { app.ui.Log("  │ " + line) }
	var activity agent.ToolActivity
	start := time.Now()
	if app.workspace != nil {
		activity = agent.NewToolActivity("shell", cmd)
		app.workspace.ToolActivity(activity)
		id := activity.ID
		update = func(line string) {
			app.workspace.ToolActivity(agent.ToolActivity{ID: id, State: agent.ToolRunning, Update: line})
		}
	}
	out, err := tools.RunCommand(tools.WithUpdate(ctx, update), cmd, "", 120*time.Second)
	if app.workspace != nil {
		activity.State, activity.Duration = agent.ToolDone, time.Since(start)
		activity.Output = textutil.Truncate(out, tools.MaxOutput)
		switch {
		case errors.Is(err, context.Canceled):
			activity.State = agent.ToolStopped
		case err != nil:
			activity.State = agent.ToolFailed
			activity.Output = textutil.Truncate(activity.Output+"\n"+err.Error(), tools.MaxOutput)
		}
		app.workspace.ToolActivity(activity)
	}
	if errors.Is(err, context.Canceled) {
		app.ui.Error("interrupted")
		return
	}
	if err != nil && app.workspace == nil {
		app.ui.Error("error: " + err.Error())
	} else if err == nil && !attach && app.workspace == nil {
		app.ui.Log("  ✓ done")
	}
	if attach {
		block := fmt.Sprintf("[User ran shell command: `%s`]\n```\n%s\n```", cmd, textutil.Truncate(out, 12000))
		app.pendingContext = append(app.pendingContext, block)
		app.ui.Log("  [attached to next prompt]")
	}
}

func saveSessionState(s *session.Session, a *agent.Agent, todos *tools.TodoStore) error {
	s.Verification = string(a.Verification)
	s.Messages, s.Model = a.Messages, a.Model
	s.Usage = session.Usage(a.Stats())
	if todos != nil {
		s.Todos = todos.Items()
	}
	return s.Save()
}

func (app *App) save() error {
	if app.goal != nil {
		app.sess.Goal = app.goal.Snapshot()
	}
	if len(app.agent.Messages) <= 1 && !app.sess.PlanMode && app.sess.Plan == "" && app.sess.Goal.Objective == "" && len(app.sess.Schedules) == 0 && app.sess.Revision == 0 {
		return nil
	}
	if err := saveSessionState(app.sess, app.agent, app.todos); err != nil {
		return fmt.Errorf("could not save session: %w", err)
	}
	return nil
}

var goPackagePath = regexp.MustCompile("^[A-Za-z0-9_./-]+$")

// Only reuse a configured prefix matching the tail of uninterrupted successful
// root commands. A full Go suite already passed also covers the optional focus.
func remainingChecks(commands, changed, passed []string) ([]string, int) {
	match := func(checks []string) int {
		for n := min(len(checks), len(passed)); n > 0; n-- {
			if slices.Equal(checks[:n], passed[len(passed)-n:]) {
				return n
			}
		}
		return 0
	}
	checks := verificationCommands(commands, changed)
	if len(checks) > len(commands) {
		if n := match(commands); slices.Contains(commands[:n], "go test ./...") {
			return commands[n:], n
		}
	}
	n := match(checks)
	return checks[n:], n
}

// Only specialize an explicitly configured Go suite. Keep its original place
// in the command sequence and always run the full suite after focused checks.
func verificationCommands(commands, changed []string) []string {
	index := slices.Index(commands, "go test ./...")
	if index < 0 {
		return commands
	}
	packages := map[string]bool{}
	for _, file := range changed {
		if !strings.HasSuffix(file, ".go") || !filepath.IsLocal(file) {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(file))
		// Paths become shell arguments. Skip ambiguous paths and Go wildcards.
		if !goPackagePath.MatchString(dir) || strings.Contains(dir, "...") {
			continue
		}
		if dir != "." && slices.ContainsFunc(strings.Split(dir, "/"), func(part string) bool {
			return strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") || part == "vendor" || part == "testdata"
		}) {
			continue
		}
		if dir != "." {
			dir = "./" + dir
		}
		packages[dir] = true
	}
	if len(packages) == 0 {
		return commands
	}
	focused := "go test " + strings.Join(slices.Sorted(maps.Keys(packages)), " ")
	if slices.Contains(commands[:index], focused) {
		return commands
	}
	return slices.Insert(slices.Clone(commands), index, focused)
}

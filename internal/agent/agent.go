// Package agent implements the core engine: one LLM conversation plus the
// tools it may call. The main agent and every subagent run on this loop.
package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/automation"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

var ErrResponseTruncated = errors.New("response truncated (max_tokens reached)")

// UsageStats tracks cumulative token usage across an agent's lifetime.
type UsageStats struct {
	Unpriced         map[string]llm.TokenCounts
	Steps            int
	PromptTokens     int
	CachedTokens     int
	CompletionTokens int
	ReasoningTokens  int
	Cost             float64
	HasCost          bool
}

type Agent struct {
	LLM             *llm.Client
	Model           string
	ReasoningEffort string
	CacheKey        string // stable key for provider prompt caching
	Tools           []*tools.Tool
	Goal            *automation.Tracker
	GoalOwner       bool
	Files           *tools.Workspace
	versions        tools.ReadVersions
	Notices         func() (string, func())
	Inbox           func() (string, func() error)
	HasMail         func() bool
	GoalBusy        func() bool
	Budgets         []*automation.Tracker
	ProjectContext  func(ctx context.Context, task string, recent []string, writable, automatic bool) string
	project         string
	memory          string
	Todos           *tools.TodoStore // optional persistent plan preserved across compaction
	Messages        []llm.Message    // Messages[0] is the system prompt
	Perm            *permissions.Permissions
	MaxSteps        int
	MaxTokens       int
	ContextWindow   int
	Verbose         bool        // log step timing, token usage, cache hits and tool durations
	OnEvent         func(Event) // run and turn lifecycle, including output deltas
	// Journal is synchronous. A failed append stops further side effects.
	Journal         func(ToolActivity) error
	Checkpoint      func(newHistory []llm.Message) error
	Verify          StopCheck
	Verification    VerificationState
	ToolDisplay     bool
	runID, promptID string
	step            int
	eventMu         sync.Mutex
	sequence        uint64
	requestCancel   context.CancelCauseFunc
	acting          bool
	effects         Effects
	writers         []<-chan error

	// OnQueue runs with the queue locked. It must not call back into the agent.
	OnQueue            func(steering, followUps []string, settled bool)
	PrepareQueuedInput func(string) (string, []llm.Image)
	Log                func(string) // tool activity and status lines
	StopChecks         []StopCheck  // optional completion gates run before accepting a final answer

	usage      int // total tokens the API reported for the last request
	usageAt    int // len(Messages) when usage was reported
	statsMu    sync.Mutex
	stats      UsageStats
	snapTokens int
	snapMsgs   int
	turnSeq    int

	queueMu        sync.Mutex
	running        bool
	acceptingInput bool
	steering       []string
	followUps      []string

	readFiles   []string
	editedFiles []string
}

// SetMemory changes the request prefix without copying private project notes
// into the saved transcript. Call only between runs.
func (a *Agent) SetMemory(memory string) {
	if a.memory != memory {
		a.memory = memory
		a.usageAt = 0
	}
}

// SetModel invalidates the prior tokenizer's usage estimate on an idle agent.
func (a *Agent) SetModel(client *llm.Client, model string, window int) {
	a.LLM, a.Model, a.ContextWindow = client, model, window
	a.usageAt = 0
	a.updateSnapshot()
}

func (a *Agent) recordFileAccess(toolName, mainArg string, callErr error) {
	if callErr != nil || mainArg == "" {
		return
	}
	switch tools.CanonicalName(toolName) {
	case "read":
		if !slices.Contains(a.readFiles, mainArg) {
			a.readFiles = append(a.readFiles, mainArg)
		}
	case "write", "edit":
		if i := slices.Index(a.editedFiles, mainArg); i >= 0 {
			a.editedFiles = slices.Delete(a.editedFiles, i, i+1)
		}
		a.editedFiles = append(a.editedFiles, mainArg)
	}
}

func (a *Agent) fileLists() (readOnly, modified []string) {
	modified = slices.Clone(a.editedFiles)
	for _, f := range a.readFiles {
		if !slices.Contains(a.editedFiles, f) {
			readOnly = append(readOnly, f)
		}
	}
	return readOnly, modified
}

func (a *Agent) runStopChecks(ctx context.Context, state TurnState) (string, error) {
	var feedback []string
	for _, check := range a.StopChecks {
		if check == nil {
			continue
		}
		fb, err := check(ctx, state)
		if err != nil {
			return "", err
		}
		if fb = strings.TrimSpace(fb); fb != "" {
			feedback = append(feedback, fb)
		}
	}
	return strings.Join(feedback, "\n\n"), nil
}

func (a *Agent) available(t *tools.Tool) *tools.Tool {
	if a.Verify != nil {
		return tools.WithVerification(t)
	}
	return t
}

func (a *Agent) tool(name string) *tools.Tool {
	for _, t := range a.Tools {
		if t.Matches(name) {
			return a.available(t)
		}
	}
	return nil
}

func (a *Agent) toolDefs() []llm.ToolDef {
	defs := make([]llm.ToolDef, 0, len(a.Tools))
	for _, t := range a.Tools {
		// Leave blocked native tools in the dispatcher so old calls are
		// validated and journaled as denied, even when hidden from the model.
		if t.Deferred() || a.Perm.BlocksTool(t) {
			continue
		}
		t = a.available(t)
		defs = append(defs, llm.ToolDef{Type: "function", Function: llm.FunctionDef{
			Name: t.Name, Description: t.Description, Parameters: t.Params,
		}})
	}
	return defs
}

func (a *Agent) log(s string) {
	if a.Log != nil {
		a.Log(s)
	}
}

func formatTokens(b *strings.Builder, label string, prompt, cached, completion, reasoning int) {
	if prompt <= 0 && completion <= 0 {
		return
	}
	if cached > 0 && prompt > 0 {
		fmt.Fprintf(b, " · %s=%d (cached=%d, %d%%) out=%d", label, prompt, cached, cached*100/prompt, completion)
	} else {
		fmt.Fprintf(b, " · %s=%d out=%d", label, prompt, completion)
	}
	if reasoning > 0 {
		fmt.Fprintf(b, " reasoning=%d", reasoning)
	}
}

func formatStepLog(step int, dur time.Duration, u llm.Usage, toolCalls int, finish string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[step %d] %s", step, dur.Round(10*time.Millisecond))
	formatTokens(&b, "in", u.PromptTokens, u.CachedTokens(), u.CompletionTokens, u.ReasoningTokens())
	if toolCalls > 0 {
		fmt.Fprintf(&b, " · tools=%d", toolCalls)
	}
	if finish != "" {
		fmt.Fprintf(&b, " · finish=%s", finish)
	}
	return b.String()
}

func formatTurnSummary(s UsageStats, dur time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[done] %d step(s) · %s", s.Steps, dur.Round(10*time.Millisecond))
	formatTokens(&b, "total in", s.PromptTokens, s.CachedTokens, s.CompletionTokens, s.ReasoningTokens)
	return b.String()
}

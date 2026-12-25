package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

const compactPrompt = `You compress conversations into structured checkpoints so another instance of the assistant can continue seamlessly.
If the transcript already includes a previous [Summary of the earlier conversation], update it incrementally while preserving still-relevant details.
Use these exact sections:
## Goal
## Constraints & Preferences
## Progress
### Done
### In Progress
### Blocked
## Key Decisions
## Modified Files & Verification
## Unresolved Errors
## Critical Context
## Next Steps
State the current objective and latest correction first. Separate passing checks from failures and pending checks. Omit superseded errors. Be concise, but keep every exact file path, symbol, command, error, and fact needed to continue.`

var errNothingToCompact = errors.New("nothing to compact outside the current prompt and recent context")

// Tokens estimates the current context size, preferring API-reported usage.
func (a *Agent) Tokens() int {
	if a.usageAt > 0 && a.usageAt <= len(a.Messages) {
		return a.usage + estimate(a.Messages[a.usageAt:])
	}
	return a.estimateRequest()
}

func (a *Agent) estimateRequest() int {
	return estimate(a.Messages) + toolTokens(a.toolDefs()) + (len(a.memory)+len(a.project))/4
}

func toolTokens(defs []llm.ToolDef) int {
	if len(defs) == 0 {
		return 0
	}
	schema, _ := json.Marshal(defs)
	return (len(schema) + 3) / 4
}

// InputBudget returns the token count at which automatic compaction triggers.
func (a *Agent) InputBudget() int {
	reserve := a.MaxTokens
	if reserve <= 0 {
		reserve = min(2048, a.ContextWindow/10)
	}
	return min(a.ContextWindow*95/100, max(1, a.ContextWindow-reserve))
}

func estimate(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += (len(m.Content)+len(m.ReasoningContent)+len(m.ProjectHint))/4 + 4 + len(m.Images)*1000
		for _, tc := range m.ToolCalls {
			n += (len(tc.Function.Name) + len(tc.Function.Arguments)) / 4
		}
	}
	return n
}

// Compact summarizes older context while protecting the latest user prompt.
func (a *Agent) Compact(ctx context.Context) error {
	for i := len(a.Messages) - 1; i > 0; i-- {
		m := a.Messages[i]
		if isUserPrompt(m) {
			return a.compact(ctx, &contextPins{prompt: m, at: i}, false)
		}
	}
	return errNothingToCompact
}

func isUserPrompt(m llm.Message) bool {
	return m.Role == "user" && !(len(m.Images) > 0 && strings.HasPrefix(m.Content, toolImagePrefix))
}

type correction struct {
	at   int
	text string
}

// Keep the active request, recent corrections and unresolved checks independent
// of the model-generated summary.
type contextPins struct {
	earlier       []correction
	failures      string
	prompt, steer llm.Message
	at, steerAt   int
}

// compact retains a recent suffix and the active prompt. During a long run
// it carries the prompt forward even when earlier steps are summarized.
func (a *Agent) compact(ctx context.Context, pins *contextPins, overflow bool) error {
	promptAt, prompt := pins.at, pins.prompt
	if len(a.Messages) < 3 {
		return errNothingToCompact
	}
	// Keep the latest tool exchange from the active prompt or the immediately
	// preceding response even if a result exceeds the retention budget.
	last := len(a.Messages) - 1
	for last > 1 && a.Messages[last].Role == "tool" {
		last--
	}
	firstRecent := promptAt
	for firstRecent > 1 && !isUserPrompt(a.Messages[firstRecent-1]) {
		firstRecent--
	}
	for i := len(a.Messages) - 1; i >= firstRecent; i-- {
		if len(a.Messages[i].ToolCalls) > 0 {
			last = i
			break
		}
	}
	keep := max(a.ContextWindow*3/10, 1000)
	cut, n := last, 0
	for i := len(a.Messages) - 1; i > 1; i-- {
		if n += estimate(a.Messages[i : i+1]); n > keep {
			break
		}
		if i < cut && a.Messages[i].Role != "tool" {
			cut = i
		}
	}
	if overflow {
		cut = last
	}
	if cut <= 1 {
		return errNothingToCompact
	}
	var b strings.Builder
	summarized := 0
	view := compactReads(a.Messages, last)
	for i, m := range view[1:cut] {
		if i+1 == pins.steerAt && m.Content == pins.steer.Content {
			continue
		}
		if i+1 == promptAt {
			// The prompt stays verbatim. Include any summary previously merged into it.
			if m.Content == prompt.Content {
				continue
			}
			m.Content = strings.TrimSuffix(m.Content, "\n\n"+prompt.Content)
		}
		summarized++
		fmt.Fprintf(&b, "[%s]\n%s\n", m.Role, textutil.Truncate(m.Content, 4000))
		if len(m.Images) > 0 {
			fmt.Fprintf(&b, "[%d attached image(s)]\n", len(m.Images))
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "[tool call] %s %s\n", tc.Function.Name, textutil.Truncate(tc.Function.Arguments, 1000))
		}
	}
	if summarized == 0 {
		return errNothingToCompact
	}
	maxBytes := 20000
	if a.ContextWindow > 0 {
		maxBytes = max(a.ContextWindow*2, 4000)
	}
	req := llm.ChatRequest{Model: a.Model, Messages: []llm.Message{
		{Role: "system", Content: compactPrompt},
		{Role: "user", Content: textutil.Truncate(b.String(), maxBytes)},
	}}
	a.emit(Event{Kind: CompactionStart})
	defer a.emit(Event{Kind: CompactionEnd})
	summary, usage, err := a.chat(ctx, req, nil, nil)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if usage.PromptTokens > 0 || usage.CompletionTokens > 0 || usage.Cost != nil {
		a.recordUsage(usage)
	}
	if summary.FinishReason == "length" || len(summary.ToolCalls) > 0 || strings.TrimSpace(summary.Content) == "" {
		return errors.New("provider did not return a complete context summary")
	}
	summaryMsg := "[Summary of the earlier conversation]\n" + summary.Content
	readOnly, modified := a.fileLists()
	if len(modified) > 0 {
		summaryMsg += "\n\n<modified-files>\n" + strings.Join(modified, "\n") + "\n</modified-files>"
	}
	if len(readOnly) > 0 {
		summaryMsg += "\n\n<read-files>\n" + strings.Join(readOnly, "\n") + "\n</read-files>"
	}
	if a.Todos != nil {
		if plan := a.Todos.Format(); plan != "" {
			summaryMsg += "\n\n[Current plan]" + plan
		}
	}
	if pins.failures != "" {
		summaryMsg += "\n\n[Checks still failing at compaction]\n" + pins.failures
	}
	first := llm.Message{Role: "user", Content: summaryMsg}
	at := promptAt - cut + 2
	if promptAt < cut {
		first.Content += "\n\n" + prompt.Content
		first.Images = prompt.Images
		at = 1
	}
	for _, c := range pins.earlier {
		if c.at < cut && c.text != "" {
			first.Content += "\n\n[Earlier user correction]\n" + c.text
		}
	}
	if pins.steerAt > 0 && pins.steerAt < cut {
		first.Content += "\n\n" + pins.steer.Content
		first.Images = slices.Concat(first.Images, pins.steer.Images)
	}
	suffix := view[cut:]
	if suffix[0].Role == "user" {
		// Keep consecutive user content in one message for provider compatibility.
		first.Content += "\n\n" + suffix[0].Content
		first.Images = slices.Concat(first.Images, suffix[0].Images)
		suffix = suffix[1:]
		if promptAt >= cut {
			at--
		}
	}
	dropped := len(a.Messages) - (2 + len(suffix))
	for i := range pins.earlier {
		pins.earlier[i].at = max(1, pins.earlier[i].at-dropped)
	}
	if pins.steerAt > 0 {
		pins.steerAt = max(1, pins.steerAt-dropped)
	}
	pins.at = at
	// Compaction already changes the prefix. Promote the latest overview
	// and drop obsolete task hints from the retained window.
	for _, m := range a.Messages {
		if m.ProjectHint != "" {
			a.project = m.ProjectHint
		}
	}
	for i := range suffix {
		suffix[i].ProjectHint = ""
	}
	a.Messages = append([]llm.Message{a.Messages[0], first}, suffix...)
	a.usage, a.usageAt = 0, 0
	a.updateSnapshot()
	a.log(fmt.Sprintf("context compacted: summarized %d messages", summarized))
	return nil
}

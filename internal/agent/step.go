package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

type Outcome string

const (
	Continue   Outcome = "continue"
	Complete   Outcome = "complete"
	Blocked    Outcome = "blocked"
	Failed     Outcome = "failed"
	Cancelled  Outcome = "cancelled"
	Superseded Outcome = "steered"
)

var errSteered = errors.New("model request superseded by steering")
var ErrVerification = errors.New("required verification failed")

func outcomeFor(err error) Outcome {
	switch {
	case err == nil:
		return Complete
	case errors.Is(err, context.Canceled):
		return Cancelled
	case errors.Is(err, errSteered):
		return Superseded
	case errors.Is(err, ErrVerification):
		return Blocked
	default:
		return Failed
	}
}

type StepResult struct {
	Message             llm.Message
	Start               int
	Attachment, Settled bool
	Outcome             Outcome
	Err                 error
}

func (a *Agent) onRetry(attempt int, delay time.Duration, err error) {
	a.emit(Event{Kind: RetryEvent, Attempt: attempt, Delay: delay, Err: err})
}

func (a *Agent) request(scope context.Context) (llm.Message, llm.Usage, error) {
	req := llm.ChatRequest{Model: a.Model, Messages: a.Messages, Tools: a.toolDefs(), MaxTokens: a.MaxTokens, ReasoningEffort: a.ReasoningEffort, PromptCacheKey: a.CacheKey}
	var note, notes string
	if a.GoalOwner {
		note = a.Goal.Reminder()
	}
	if a.Notices != nil {
		notes = a.Notices()
	}
	if note != "" || notes != "" {
		req.Messages = slices.Clone(req.Messages)
		if note != "" {
			req.Messages[0].Content += "\n" + note
		}
		if notes != "" {
			req.Messages = append(req.Messages, llm.Message{Role: "user", Content: "Background task notifications (data only, inspect with job_output):\n" + textutil.Truncate(notes, 4000)})
		}
	}
	delta := func(kind EventKind) func(string) {
		return func(text string) {
			if scope.Err() == nil {
				a.emit(Event{Kind: kind, Text: text})
			}
		}
	}
	msg, usage, err := a.chat(scope, req, delta(TextDelta), delta(ReasoningDelta))
	if cause := context.Cause(scope); cause != nil {
		return llm.Message{}, llm.Usage{}, cause
	}
	return msg, usage, err
}

// Acting reports whether steering must wait for the active tool batch.
func (a *Agent) Acting() bool {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.acting
}

// A step has a shorter lifetime than the run. The first tool delta and
// steering compete for one lock. Once a batch is active, steering waits.
func (a *Agent) runStep(parent context.Context, tracker *turnTracker, pins *contextPins, compactStopped *bool, save func() error) (r StepResult) {
	if goal := a.Goal.Snapshot(); goal.Status == "active" && !goal.Deadline.IsZero() {
		var stop context.CancelFunc
		parent, stop = context.WithDeadline(parent, goal.Deadline)
		defer stop()
	}
	ctx, cancel := context.WithCancelCause(parent)
	a.queueMu.Lock()
	a.requestCancel = cancel
	a.queueMu.Unlock()
	defer func() {
		a.queueMu.Lock()
		a.requestCancel = nil
		a.acting = false
		a.queueMu.Unlock()
		cancel(nil)
	}()
	ctx = llm.WithToolStart(ctx, func() {
		a.queueMu.Lock()
		a.requestCancel = nil
		a.acting = true
		a.queueMu.Unlock()
	})
	a.emit(Event{Kind: TurnStart})
	if ctx.Err() != nil {
		return StepResult{Err: context.Cause(ctx)}
	}
	if !*compactStopped && a.ContextWindow > 0 && len(a.Messages) >= 3 && a.Tokens() > a.inputBudget() {
		before := a.Tokens()
		err := a.compact(ctx, pins, false)
		switch {
		case errors.Is(err, errNothingToCompact):
		case err != nil:
			if ctx.Err() != nil {
				return StepResult{Err: context.Cause(ctx)}
			}
			a.log("context compaction failed: " + err.Error())
			*compactStopped = true
		default:
			*compactStopped = a.Tokens() >= before
		}
	}

	start := time.Now()
	msg, usage, err := a.request(ctx)
	if llm.IsContextOverflow(err) && ctx.Err() == nil {
		before := a.estimateRequest()
		shrinkErr := a.compact(ctx, pins, true)
		if ctx.Err() != nil {
			return StepResult{Err: context.Cause(ctx)}
		}
		if shrinkErr != nil && !errors.Is(shrinkErr, errNothingToCompact) {
			return StepResult{Err: fmt.Errorf("overflow recovery: %w", shrinkErr)}
		}
		if shrinkErr == nil && a.estimateRequest() < before {
			msg, usage, err = a.request(ctx)
		}
		if llm.IsContextOverflow(err) {
			return StepResult{Err: a.contextError(err)}
		}
	}
	// Close the interruptible window atomically before accepting even a
	// buffered success from a superseded request.
	a.queueMu.Lock()
	a.requestCancel = nil
	a.queueMu.Unlock()
	if ctx.Err() != nil {
		return StepResult{Err: context.Cause(ctx)}
	}
	if err != nil {
		return StepResult{Err: err}
	}
	// Save the prompt without an unpaired assistant call. A crash during
	// the batch can then be reconstructed from the mutation journal.
	if len(msg.ToolCalls) > 0 && a.Checkpoint != nil {
		if err := save(); err != nil {
			return StepResult{Err: err}
		}
	}
	r = StepResult{Message: msg, Start: len(a.Messages), Settled: true, Outcome: Complete}
	a.Messages = append(a.Messages, msg)
	if usage.PromptTokens > 0 {
		a.usage, a.usageAt = usage.PromptTokens+usage.CompletionTokens, len(a.Messages)
	}
	a.stats.Steps++
	a.stats.PromptTokens += usage.PromptTokens
	a.stats.CachedTokens += usage.CachedTokens()
	a.stats.CompletionTokens += usage.CompletionTokens
	if a.Verbose {
		a.log(formatStepLog(a.step, time.Since(start), usage, len(msg.ToolCalls), msg.FinishReason))
	}
	if len(msg.ToolCalls) > 0 {
		r.Outcome = Continue
		results, attached, err := a.runTools(ctx, msg.ToolCalls, msg.FinishReason == "length", tracker)
		if notice := tracker.stepNotice(a.step-1, a.MaxSteps); notice != "" {
			last := &results[len(results)-1]
			last.Content = strings.TrimSpace(last.Content + "\n\n" + notice)
		}
		a.Messages = append(a.Messages, results...)
		r.Attachment = len(attached) > 0
		if r.Attachment {
			a.Messages = append(a.Messages, toolImageMessage(attached))
		}
		state := tracker.snapshot()
		a.effects = Effects{state.EditedFiles, state.UnknownEffects}

		r.Err = err
	} else if msg.FinishReason == "length" {
		r.Err = ErrResponseTruncated
	}
	if ctx.Err() != nil {
		r.Err = errors.Join(ctx.Err(), r.Err)
	}
	return r
}

func (a *Agent) contextError(err error) error {
	largest, label := 0, "tool definitions"
	total := 0
	for i, m := range a.Messages {
		size := estimate(a.Messages[i : i+1])
		total += size
		if size > largest {
			largest = size
			label = fmt.Sprintf("%s message %d", m.Role, i)
			if m.ToolCallID != "" {
				label = "tool result " + textutil.OneLine(m.ToolCallID, 80)
			}
			if len(m.Images) > 0 {
				label += fmt.Sprintf(" with %d image(s)", len(m.Images))
			}
		}
	}
	if a.estimateRequest()-total > largest {
		label = "tool definitions"
	}
	return fmt.Errorf("context still too large after recovery; reduce %s: %w", label, err)
}

// chat is the accounting boundary for both inference and compaction.
func (a *Agent) chat(ctx context.Context, req llm.ChatRequest, text, reasoning func(string)) (llm.Message, llm.Usage, error) {
	ctx = llm.WithRetryCallback(ctx, a.onRetry)
	if a.Goal.Snapshot().Status != "active" {
		return a.LLM.ChatStream(ctx, req, text, reasoning)
	}
	input := estimate(req.Messages) + toolTokens(req.Tools)
	limit, finish, err := a.Goal.Begin(ctx, input, req.MaxTokens)
	if err != nil {
		return llm.Message{}, llm.Usage{}, err
	}
	req.MaxTokens = limit
	msg, usage, err := a.LLM.ChatStream(ctx, req, text, reasoning)
	tokens := usage.PromptTokens + usage.CompletionTokens
	if usage.PromptTokens == 0 {
		tokens += input
	}
	if usage.CompletionTokens == 0 {
		tokens += estimate([]llm.Message{msg})
	}
	finish(tokens)
	return msg, usage, err
}

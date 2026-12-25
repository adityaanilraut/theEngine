package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

var ErrRunActive = errors.New("an agent run is already active")
var ErrMaxSteps = errors.New("step limit reached")

type maxStepsError struct{ steps int }

func (e maxStepsError) Error() string {
	return fmt.Sprintf("stopped after %d steps without finishing", e.steps)
}

func (e maxStepsError) Unwrap() error { return ErrMaxSteps }

type EventKind string

const (
	MailEvent       EventKind = "mail"
	ToolEvent       EventKind = "tool"
	InputEvent      EventKind = "input"
	RetryEvent      EventKind = "retry"
	DraftRejected   EventKind = "draft_rejected"
	RunStart        EventKind = "run_start"
	TurnStart       EventKind = "turn_start"
	TextDelta       EventKind = "text_delta"
	ReasoningDelta  EventKind = "reasoning_delta"
	CompactionStart EventKind = "compaction_start"
	CompactionEnd   EventKind = "compaction_end"
	ChecksStart     EventKind = "checks_start"
	TurnEnd         EventKind = "turn_end"
	RunEnd          EventKind = "run_end"
)

// Events are serialized across model and worker callbacks. A step retains
// its identity across transport retries and overflow recovery.
type Event struct {
	Kind            EventKind
	RunID, PromptID string
	Sequence        uint64
	Outcome         Outcome
	Tool            ToolActivity
	InputKind       string
	Attempt         int
	Delay           time.Duration
	Step            int
	Text            string
	Err             error
}

func (a *Agent) emit(event Event) {
	if a.OnEvent != nil {
		a.eventMu.Lock()
		defer a.eventMu.Unlock()
		a.sequence++
		event.Sequence = a.sequence
		event.RunID, event.PromptID = a.runID, a.promptID
		event.Step = a.step
		a.OnEvent(event)
	}
}

// Stats returns cumulative token usage recorded by this agent.
func (a *Agent) Stats() UsageStats {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	return a.stats
}

// RestoreStats seeds cumulative usage stats (for example when resuming a session).
func (a *Agent) RestoreStats(s UsageStats) {
	a.statsMu.Lock()
	a.stats = s
	a.statsMu.Unlock()
}

// Snapshot returns race-free usage stats, estimated context tokens, and
// message count safe to read from another goroutine during a running turn.
func (a *Agent) Snapshot() (stats UsageStats, tokens, msgs int) {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	return a.stats, a.snapTokens, a.snapMsgs
}

func (a *Agent) recordUsage(u llm.Usage) {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	a.stats.Steps++
	a.stats.PromptTokens += u.PromptTokens
	a.stats.CachedTokens += u.CachedTokens()
	a.stats.CompletionTokens += u.CompletionTokens
	a.stats.ReasoningTokens += u.ReasoningTokens()
	if u.Cost != nil {
		a.stats.Cost += *u.Cost
		a.stats.HasCost = true
	} else if u.PromptTokens > 0 || u.CompletionTokens > 0 {
		// Published snapshots must remain immutable during concurrent /tokens calls.
		counts := maps.Clone(a.stats.Unpriced)
		if counts == nil {
			counts = make(map[string]llm.TokenCounts)
		}
		c := counts[a.Model]
		c.Input += u.PromptTokens
		c.Cached += u.CachedTokens()
		c.Output += u.CompletionTokens
		counts[a.Model] = c
		a.stats.Unpriced = counts
	}
}

func (a *Agent) updateSnapshot() {
	tokens := a.Tokens()
	msgs := len(a.Messages)
	a.statsMu.Lock()
	a.snapTokens = tokens
	a.snapMsgs = msgs
	a.statsMu.Unlock()
}

// Run sends a user message and returns the final answer after the run settles.
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	return a.RunWithImages(ctx, input, nil)
}

// RunWithImages also attaches inline images to the initial user message.
func (a *Agent) RunWithImages(ctx context.Context, input string, images []llm.Image) (answer string, runErr error) {
	a.queueMu.Lock()
	if a.running {
		a.queueMu.Unlock()
		return "", ErrRunActive
	}
	a.running, a.acceptingInput = true, true
	a.queueMu.Unlock()
	defer func() {
		a.queueMu.Lock()
		a.running = false
		a.queueMu.Unlock()
	}()

	a.runID, a.promptID = rand.Text(), rand.Text()
	a.step, a.sequence = 0, 0
	a.effects = Effects{}
	checkpoint := a.Messages
	savedUsage, savedUsageAt, savedProject := a.usage, a.usageAt, a.project
	start, prior := time.Now(), a.Stats()
	var picked []queuedInput
	defer func() {
		a.queueMu.Lock()
		a.acceptingInput = false
		if runErr != nil {
			for i := len(picked) - 1; i >= 0; i-- {
				pickedKind, pickedText := picked[i].kind, picked[i].text
				if pickedKind == "follow-up" {
					a.followUps = append([]string{pickedText}, a.followUps...)
				} else {
					a.steering = append([]string{pickedText}, a.steering...)
				}
			}
		}
		a.publishQueue(true)
		a.steering, a.followUps = nil, nil
		a.queueMu.Unlock()
		if runErr != nil {
			a.writers = nil // the caller cancels and joins attached jobs on failure
			a.Messages = checkpoint
			a.usage, a.usageAt, a.project = savedUsage, savedUsageAt, savedProject
		}
		a.updateSnapshot()
		cur := a.Stats()
		if a.Verbose && cur.Steps > prior.Steps {
			a.log(formatTurnSummary(UsageStats{
				Steps:            cur.Steps - prior.Steps,
				PromptTokens:     cur.PromptTokens - prior.PromptTokens,
				CachedTokens:     cur.CachedTokens - prior.CachedTokens,
				CompletionTokens: cur.CompletionTokens - prior.CompletionTokens,
				ReasoningTokens:  cur.ReasoningTokens - prior.ReasoningTokens,
			}, time.Since(start)))
		}
		a.emit(Event{Kind: RunEnd, Text: answer, Err: runErr, Outcome: outcomeFor(runErr)})
	}()
	a.emit(Event{Kind: RunStart})

	if len(a.Messages) > 0 {
		switch a.Messages[len(a.Messages)-1].Role {
		case "tool", "user":
			// Bridge an interrupted exchange to the new prompt.
			a.Messages = append(a.Messages, llm.Message{Role: "assistant", Content: "(interrupted)"})
		}
	}
	// Keep the first overview fixed for prefix caching. Subsequent rankings
	// travel with their own inputs instead of rewriting the system prompt.
	refreshProject := func(input *llm.Message) {
		if a.ProjectContext == nil {
			return
		}
		writable := a.tool("edit") != nil || a.tool("write") != nil
		next := a.ProjectContext(ctx, input.Content, a.editedFiles, writable, a.Verify != nil)
		if a.project == "" {
			if next != "" {
				a.project, a.usageAt = next, 0
			}
			return
		}
		previous := a.project
		for _, m := range slices.Backward(a.Messages) {
			if m.ProjectHint != "" {
				previous = m.ProjectHint
				break
			}
		}
		if next != previous {
			input.ProjectHint = next
		}
	}
	prompt := llm.Message{Role: "user", Content: input, Images: images}
	refreshProject(&prompt)
	pins := contextPins{prompt: prompt, at: len(a.Messages)}
	a.Messages = append(a.Messages, prompt)
	a.updateSnapshot()
	a.turnSeq++
	tracker := newTurnTracker(a.turnSeq)
	tracker.editedSinceVerify = a.Verification.Pending()
	pending := slices.Clone(a.Messages[len(checkpoint):])

	save := func() error {
		if a.Checkpoint != nil && len(pending) > 0 {
			if err := a.Checkpoint(pending); err != nil {
				return err
			}
		}
		pending = nil
		return nil
	}
	accept := func(kind, text string, attachment bool) {
		picked = append(picked, queuedInput{kind, text})
		a.promptID = rand.Text()
		a.showInput(kind, text)
		input := a.prepareQueued(text)
		refreshProject(&input)
		pending = append(pending, input)
		if kind == "follow-up" {
			pins = contextPins{prompt: input, at: len(a.Messages)}
		} else {
			if pins.steerAt > 0 {
				pins.earlier = append(pins.earlier, correction{pins.steerAt, textutil.Clip(pins.steer.Content, 800)})
				if len(pins.earlier) > 2 {
					pins.earlier = pins.earlier[1:]
				}
			}
			pins.steerAt, pins.steer = len(a.Messages), input
		}
		if attachment {
			pins.steerAt--
			a.Messages = slices.Clone(a.Messages)
			last := &a.Messages[pins.steerAt]
			last.Content += "\n\n" + input.Content
			last.Images = slices.Concat(last.Images, input.Images)
			last.ProjectHint = input.ProjectHint
		} else {
			a.Messages = append(a.Messages, input)
		}
		a.updateSnapshot()
	}
	maxStopChecks := defaultMaxStopChecks
	compactStopped := false
	for step := 0; a.MaxSteps <= 0 || step < a.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		a.step = step + 1
		canContinue := a.MaxSteps <= 0 || step+1 < a.MaxSteps
		result := a.runStep(ctx, tracker, &pins, &compactStopped, save)
		if result.Settled {
			pending = append(pending, a.Messages[result.Start:]...)
			picked = nil
			checkpoint = a.Messages
			savedUsage, savedUsageAt, savedProject = a.usage, a.usageAt, a.project
			if err := save(); err != nil {
				result.Err = errors.Join(result.Err, err)
			} else if result.Err == nil && result.ack != nil {
				result.Err = result.ack()
			}
		}
		var feedback string
		if result.Err == nil && (result.Outcome == Complete || !canContinue) && !a.pendingSteering(canContinue) {
			checks, stop := a.goalContext(ctx)
			feedback, result.Err = a.checkCompletion(checks, tracker, canContinue && tracker.stopRejections < maxStopChecks)
			if result.Err == nil {
				result.Err = checks.Err()
			}
			stop()
			if feedback != "" {
				tracker.stopRejections++
			}
			if feedback == "" && result.Err == nil && a.HasMail != nil && a.HasMail() {
				a.emit(Event{Kind: DraftRejected, Text: "new agent messages arrived"})
				result.Outcome = Continue
			}
			if a.GoalOwner && result.Outcome == Complete {
				if feedback == "" && result.Err == nil && a.Goal.Snapshot().Status == "active" && a.GoalBusy != nil && a.GoalBusy() {
					feedback = "Background work is still running. Wait for or stop it before requesting completion again."
				}
				passed := feedback == "" && result.Err == nil
				reminder := a.Goal.CheckCompletion(passed)
				if passed {
					feedback = reminder
				}
			}
			if feedback != "" {
				result.Outcome = Continue
			}
		}
		if result.Err != nil {
			result.Outcome = outcomeFor(result.Err)
		}
		a.emit(Event{Kind: TurnEnd, Text: result.Message.Content, Err: result.Err, Outcome: result.Outcome})
		if result.Err != nil && result.Outcome != Superseded {
			return result.Message.Content, result.Err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if canContinue {
			if _, steering := a.nextInput(false); steering != "" {
				accept("steer", steering, result.Attachment)
				tracker.stopRejections = 0
				continue
			}
		}
		if feedback != "" {
			notice := llm.Message{Role: "user", Content: feedback}
			pending = append(pending, notice)
			a.Messages = append(a.Messages, notice)
		}
		if result.Outcome == Continue || result.Outcome == Superseded {
			continue
		}
		answer = result.Message.Content
		if canContinue {
			if kind, next := a.nextInput(true); next != "" {
				accept(kind, next, false)
				tracker.stopRejections = 0
				continue
			}
		}
		return answer, nil
	}
	return "", maxStepsError{a.MaxSteps}
}

func (a *Agent) showInput(kind, text string) {
	a.emit(Event{Kind: InputEvent, InputKind: kind, Text: text})
	if !a.ToolDisplay {
		a.log("▸ " + kind + ": " + textutil.OneLine(text, 100))
	}
}

const toolImagePrefix = "Attached image(s) from tool output"

func toolImageMessage(toolImages []tools.ImageAttachment) llm.Message {
	// Chat Completions requires image_url parts to be sent as user content.
	var images []llm.Image
	var labels []string
	for _, img := range toolImages {
		images = append(images, llm.Image{MIMEType: img.MIMEType, Data: img.Data})
		if img.Label != "" {
			labels = append(labels, img.Label)
		}
	}
	content := toolImagePrefix + "."
	if len(labels) > 0 {
		content = toolImagePrefix + ": " + strings.Join(labels, ", ")
	}
	return llm.Message{Role: "user", Content: content, Images: images}
}

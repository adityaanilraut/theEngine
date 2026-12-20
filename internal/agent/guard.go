package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

const (
	defaultMaxStopChecks = 2
	repeatErrorThreshold = 3
	streakErrorThreshold = 4
)

// VerificationState describes the most recent change set, independent of
// whether the model produced a plausible final answer.
type VerificationState string

const (
	Unchecked          VerificationState = "unchecked"
	Verified           VerificationState = "passed"
	VerificationFailed VerificationState = "failed"
)

func (s VerificationState) Pending() bool { return s == Unchecked || s == VerificationFailed }

// TurnState summarizes tool activity during the current Agent.Run turn.
type TurnState struct {
	Turn              int
	EditedFiles       []string
	EditedSinceVerify bool // true if files were written/edited since the last passing stop check
	RanShellAfterEdit bool // true if a foreground bash command succeeded after the most recent edit
	ToolCalls         int
	UnknownEffects    bool
}

// StopCheck inspects the turn state when the model attempts to finish without
// calling tools. Returning a non-empty feedback string blocks completion and
// sends that feedback back to the model for another iteration.
type StopCheck func(ctx context.Context, state TurnState) (feedback string, err error)

// turnTracker records tool outcomes during a single Agent.Run turn to detect
// thrashing, track unverified edits, and warn about approaching step budgets.
type turnTracker struct {
	turn              int
	editedFiles       []string
	editedSinceVerify bool
	ranShellAfterEdit bool
	toolCalls         int
	unknownEffects    bool
	consecutiveErrors int
	warnedConsecutive bool
	warnedBudget      bool
	failureCounts     map[string]int
	repeatedWarning   string
}

func newTurnTracker(turn int) *turnTracker {
	return &turnTracker{turn: turn, failureCounts: map[string]int{}}
}

// Only the loop owner folds results, in model order. A failed task can
// still have made changes before returning its error.
func (t *turnTracker) record(result ToolResult, backgroundBash bool) {
	toolName, mainArg, callErr := result.Activity.Name, result.Activity.Target, result.Err
	if result.Effects.Unknown {
		t.unknownEffects = true
		t.editedSinceVerify = true
	}
	for _, path := range result.Effects.Changed {
		if !slices.Contains(t.editedFiles, path) {
			t.editedFiles = append(t.editedFiles, path)
		}
		t.editedSinceVerify = true
		t.ranShellAfterEdit = false
	}
	t.toolCalls++
	if callErr != nil {
		t.consecutiveErrors++
		sig := toolName + "\x00" + mainArg + "\x00" + textutil.OneLine(callErr.Error(), 120)
		t.failureCounts[sig]++
		if t.failureCounts[sig] == repeatErrorThreshold {
			t.repeatedWarning = fmt.Sprintf("%s (%s)", toolName, textutil.OneLine(callErr.Error(), 100))
		}
		return
	}
	t.consecutiveErrors = 0
	t.warnedConsecutive = false
	if toolName == "bash" && !backgroundBash {
		t.ranShellAfterEdit = true
	}
}

func (t *turnTracker) snapshot() TurnState {
	return TurnState{
		Turn:              t.turn,
		EditedFiles:       slices.Clone(t.editedFiles),
		EditedSinceVerify: t.editedSinceVerify,
		RanShellAfterEdit: t.ranShellAfterEdit,
		ToolCalls:         t.toolCalls,
		UnknownEffects:    t.unknownEffects,
	}
}

// checkCompletion keeps the repair budget separate from required checks.
// Even a final tool batch with no model budget left must be verified.
func (a *Agent) checkCompletion(ctx context.Context, tracker *turnTracker, repair bool) (string, error) {
	if a.Verify != nil && tracker.editedSinceVerify {
		a.emit(Event{Kind: ChecksStart})
		feedback, err := a.Verify(ctx, tracker.snapshot())
		if err != nil {
			return "", err
		}
		if feedback != "" {
			a.Verification = VerificationFailed
			a.emit(Event{Kind: DraftRejected, Text: "verification failed"})
			if !repair {
				return "", fmt.Errorf("%w: %s", ErrVerification, feedback)
			}
			return feedback, nil
		}
		tracker.editedSinceVerify = false
		a.Verification = Verified
	}
	if repair && len(a.StopChecks) > 0 {
		a.emit(Event{Kind: ChecksStart})
		feedback, err := a.runStopChecks(ctx, tracker.snapshot())
		if err != nil {
			return "", err
		}
		if feedback != "" {
			a.emit(Event{Kind: DraftRejected, Text: "completion check requested more work"})
			return feedback, nil
		}
		tracker.editedSinceVerify = false
	}
	return "", ctx.Err()
}

// stepNotice returns an engine-level reflection or budget warning to attach
// to the latest tool result, or "" if execution looks healthy.
func (t *turnTracker) stepNotice(step, maxSteps int) string {
	var notes []string
	if t.repeatedWarning != "" {
		notes = append(notes, fmt.Sprintf("[engine: %s has failed %d times with the same error. Stop retrying the same approach; inspect the root cause or try a different strategy.]", t.repeatedWarning, repeatErrorThreshold))
		t.repeatedWarning = ""
	} else if t.consecutiveErrors >= streakErrorThreshold && !t.warnedConsecutive {
		t.warnedConsecutive = true
		notes = append(notes, fmt.Sprintf("[engine: %d consecutive tool errors. Pause, verify your assumptions, and inspect the actual state before continuing.]", t.consecutiveErrors))
	}
	warnAt := maxSteps * 85 / 100
	if maxSteps < 10 {
		warnAt = maxSteps - 1
	}
	if maxSteps >= 2 && !t.warnedBudget && step+1 >= warnAt {
		t.warnedBudget = true
		if step+1 >= maxSteps-1 {
			notes = append(notes, fmt.Sprintf("[engine: %d/%d steps used. Wrap up remaining work and return your best verified answer on the next step.]", step+1, maxSteps))
		} else {
			notes = append(notes, fmt.Sprintf("[engine: %d/%d steps used. Wrap up remaining work and verify your changes soon.]", step+1, maxSteps))
		}
	}
	return strings.Join(notes, "\n")
}

// CheckUnfinishedTodos returns a StopCheck that rejects completion while any
// item in store is still pending or in_progress.
func CheckUnfinishedTodos(store *tools.TodoStore) StopCheck {
	return func(ctx context.Context, state TurnState) (string, error) {
		if store == nil {
			return "", nil
		}
		var open []string
		for _, item := range store.Items() {
			if item.Status != "completed" {
				mark := "[ ]"
				if item.Status == "in_progress" {
					mark = "[~]"
				}
				open = append(open, fmt.Sprintf("  %s %s", mark, item.Content))
			}
		}
		if len(open) == 0 {
			return "", nil
		}
		return "Your plan still has unfinished items:\n" + strings.Join(open, "\n") +
			"\nFinish them or update your plan with todo_write before concluding.", nil
	}
}

// CheckUnverifiedEdits returns a StopCheck that nudges the model once if it
// modified files without running a foreground shell command afterward.
func CheckUnverifiedEdits() StopCheck {
	var mu sync.Mutex
	nudgedTurn, nudgedAtCalls := -1, -1
	return func(ctx context.Context, state TurnState) (string, error) {
		if !state.EditedSinceVerify || state.RanShellAfterEdit || len(state.EditedFiles) == 0 {
			return "", nil
		}
		mu.Lock()
		defer mu.Unlock()
		if nudgedTurn == state.Turn && nudgedAtCalls == state.ToolCalls {
			return "", nil
		}
		nudgedTurn, nudgedAtCalls = state.Turn, state.ToolCalls
		return fmt.Sprintf("You modified %s without running any test, build, or verification command afterward. Run focused checks for the changed files before the broader suite, or explain why verification is not applicable.",
			strings.Join(state.EditedFiles, ", ")), nil
	}
}

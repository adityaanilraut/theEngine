// Package automation holds durable, session-scoped goals and schedules.
package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type Goal struct {
	Objective  string    `json:"objective"`
	Criterion  string    `json:"completion_criterion,omitempty"`
	Status     string    `json:"status"`
	Steps      int       `json:"steps"`
	Tokens     int       `json:"tokens"`
	StepLimit  int       `json:"step_limit,omitempty"`
	TokenLimit int       `json:"token_limit,omitempty"`
	Deadline   time.Time `json:"deadline,omitzero"`
}

func (g Goal) String() string {
	if g.Objective == "" {
		return "No goal"
	}
	data, _ := json.Marshal(g)
	return string(data)
}

// Tracker shares one ledger across the parent, its agents and compaction.
// Only requests with a finite token pool must serialize to avoid spending
// the same remaining tokens twice.
type Tracker struct {
	mu         sync.Mutex
	goal       Goal
	serial     chan struct{}
	generation int
	pending    string
}

func NewTracker(g Goal) *Tracker { return &Tracker{goal: g, serial: make(chan struct{}, 1)} }

func (t *Tracker) Snapshot() Goal {
	if t == nil {
		return Goal{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.goal
}

func (t *Tracker) Create(objective, criterion string, replace bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if strings.TrimSpace(objective) == "" {
		return errors.New("objective required")
	}
	if t.goal.Objective != "" && !replace {
		return errors.New("a goal already exists, explicitly replace or cancel it")
	}
	t.generation++
	t.pending = ""
	t.goal = Goal{Objective: objective, Criterion: criterion, Status: "active"}
	return nil
}

func (t *Tracker) Update(status string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.goal.Objective == "" {
		return errors.New("no current goal")
	}
	switch status {
	case "cancel":
		t.goal = Goal{}
		t.generation++
	case "active", "paused":
		t.goal.Status = status
	default:
		return errors.New("invalid goal status")
	}
	t.pending = ""
	return nil
}

// RequestFinish keeps the final response and verification retries metered.
// The terminal state is committed only after the stop checks pass.
func (t *Tracker) RequestFinish(status string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.goal.Status != "active" {
		return errors.New("no active goal")
	}
	if status != "complete" && status != "blocked" {
		return errors.New("expected complete or blocked")
	}
	t.pending = status
	return nil
}

func (t *Tracker) CheckCompletion(passed bool) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if passed && t.pending != "" {
		t.goal.Status = t.pending
	}
	t.pending = ""
	return t.goal.Reminder()
}

func (t *Tracker) Budget(unit string, value int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.goal.Objective == "" {
		return errors.New("no current goal")
	}
	if value < 1 {
		return errors.New("budget must be positive")
	}
	switch unit {
	case "turns", "steps":
		t.goal.StepLimit = value
	case "tokens":
		t.goal.TokenLimit = value
	case "seconds", "minutes", "hours":
		scale := map[string]time.Duration{"seconds": time.Second, "minutes": time.Minute, "hours": time.Hour}[unit]
		if value > int(365*24*time.Hour/scale) {
			return errors.New("deadline exceeds one year")
		}
		t.goal.Deadline = time.Now().Add(time.Duration(value) * scale)
	default:
		return errors.New("choose steps, tokens, seconds, minutes or hours")
	}
	return nil
}

var ErrBudget = errors.New("goal budget exhausted")

// Begin reserves one request and returns its output limit and accounting
// callback. The caller supplies estimates when the provider omits usage.
func (t *Tracker) Begin(ctx context.Context, input, limit int) (int, func(int), error) {
	g := t.Snapshot()
	if g.Status != "active" {
		return limit, func(int) {}, nil
	}
	release := func() {}
	if g.TokenLimit > 0 {
		select {
		case t.serial <- struct{}{}:
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
		release = func() { <-t.serial }
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	g = t.goal
	if g.Status != "active" || g.StepLimit > 0 && g.Steps >= g.StepLimit ||
		g.TokenLimit > 0 && input >= g.TokenLimit-g.Tokens ||
		!g.Deadline.IsZero() && !time.Now().Before(g.Deadline) {
		release()
		return 0, nil, ErrBudget
	}
	if g.TokenLimit > 0 {
		remaining := g.TokenLimit - g.Tokens - input
		if limit <= 0 || remaining < limit {
			limit = remaining
		}
	}
	gen := t.generation
	t.goal.Steps++
	return limit, func(tokens int) {
		t.mu.Lock()
		if t.generation == gen {
			t.goal.Tokens += tokens
		}
		t.mu.Unlock()
		release()
	}, nil
}

func (t *Tracker) Reminder() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending != "" {
		return "Goal completion requested (" + t.pending + "). Give the final response for verification now."
	}
	return t.goal.Reminder()
}

func (g Goal) Reminder() string {
	if g.Status != "active" {
		return ""
	}
	return fmt.Sprintf("Active goal %s. Continue until verified. Use update_goal with complete or blocked before concluding. Respect the remaining budget.", g.String())
}

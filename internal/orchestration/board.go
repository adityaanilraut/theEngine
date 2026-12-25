package orchestration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

type Task struct {
	ID, Prompt, Profile string
	Resume              string   `json:",omitempty"`
	DependsOn           []string `json:"depends_on,omitempty"`
	ReadOnly            bool
	Retries             int
	ReviewRounds        int `json:"review_rounds,omitempty"`
}

type Item struct {
	Task
	State, Owner, Report, Error string
	Attempts                    int
}

var validTaskID = regexp.MustCompile("^[A-Za-z0-9_.-]{1,64}$")

// Dependencies must already exist. Edges always point backwards in insertion
// order, so cycles cannot be introduced, even when retrying or reassigning.
func (r *Registry) Add(t Task) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.Resume != "" || !validTaskID.MatchString(t.ID) || strings.TrimSpace(t.Prompt) == "" || len(t.Prompt) > 16000 {
		return errors.New("provide a short task ID and 1–16000 bytes of instructions")
	}
	if t.Retries < 0 || t.Retries > 3 || t.ReviewRounds < 0 || t.ReviewRounds > 3 || !t.ReadOnly && t.Retries > 0 {
		return errors.New("use 0–3 review rounds; automatic retries (0–3) require readonly")
	}
	if _, ok := r.state.Board[t.ID]; ok {
		return errors.New("task ID already exists")
	}
	if len(r.state.Board) >= 128 {
		return errors.New("task board full")
	}
	for _, id := range t.DependsOn {
		if _, ok := r.state.Board[id]; !ok {
			return fmt.Errorf("unknown dependency %q", id)
		}
	}
	t.Prompt = protect.Redact(t.Prompt)
	t.DependsOn = slices.Clone(t.DependsOn)
	return r.put(Item{Task: t, State: "pending"})
}

func (r *Registry) Retry(id, profile string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.state.Board[id]
	if !ok || t.State != "failed" && t.State != "interrupted" && t.State != "pending" {
		return errors.New("choose a failed, interrupted or pending task")
	}
	if profile != "" {
		t.Profile = profile
	}
	t.State, t.Owner, t.Error, t.Report, t.Resume = "pending", "", "", "", ""
	return r.put(t)
}

// Handoff atomically assigns queued work and its supporting context. Only
// the supervisor may resume a direct child. A running worker cannot be
// repurposed and a read-only worker cannot accept a writable assignment.
func (r *Registry) Handoff(taskID, to, body string, artifacts []string) (Message, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := validateMessage(body, artifacts); err != nil {
		return Message{}, err
	}
	t, ok := r.state.Board[taskID]
	if !ok || t.State != "pending" {
		return Message{}, errors.New("handoff requires a pending task")
	}
	a, ok := r.state.Agents[to]
	if !ok || a.Parent != Main || a.Isolated || r.live[to] != nil || a.ReadOnly && !t.ReadOnly {
		return Message{}, errors.New("choose an idle direct child with compatible workspace and permissions")
	}
	t.Owner, t.Resume, t.Profile = to, to, a.Profile
	msg := newMessage(Main, to, "handoff", body, artifacts)
	msg.TaskID = taskID
	next := r.state
	next.Board = maps.Clone(next.Board)
	next.Board[taskID] = t
	next.Messages = append(slices.Clone(next.Messages), msg)
	if err := save(r.path, next); err != nil {
		return Message{}, err
	}
	r.state = next
	return msg, nil
}

func (r *Registry) put(items ...Item) error {
	next := r.state
	next.Board = maps.Clone(next.Board)
	for _, t := range items {
		next.Board[t.ID] = t
	}
	if err := save(r.path, next); err != nil {
		return err
	}
	r.state = next
	return nil
}

func (r *Registry) Board() []Item {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := make([]Item, 0, len(r.state.Board))
	for _, id := range slices.Sorted(maps.Keys(r.state.Board)) {
		t := r.state.Board[id]
		if t.State == "pending" && !r.ready(t) {
			t.State = "blocked"
		}
		items = append(items, t)
	}
	return items
}

func (r *Registry) ready(t Item) bool {
	for _, id := range t.DependsOn {
		if r.state.Board[id].State != "complete" {
			return false
		}
	}
	return true
}

func (r *Registry) claim() ([]Item, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	slots := r.limit - len(r.live)
	var batch []Item
	for _, id := range slices.Sorted(maps.Keys(r.state.Board)) {
		t := r.state.Board[id]
		if t.State != "pending" || !r.ready(t) {
			continue
		}
		if slots <= 0 {
			return nil, ErrCapacity
		}
		if len(batch) > 0 && (!t.ReadOnly || t.Resume != "" && slices.ContainsFunc(batch, func(b Item) bool { return b.Resume == t.Resume })) {
			continue
		}
		t.State = "running"
		batch = append(batch, t)
		if !t.ReadOnly || len(batch) == slots {
			break
		}
	}
	if len(batch) == 0 {
		return nil, nil
	}
	return batch, r.put(batch...)
}

// Execute receives only completed upstream reports. Persist ownership before
// the first inference so the operator can locate a worker after interruption.
type Execute func(ctx context.Context, task Task, inputs map[string]string, assign func(string) error) (string, error)

func (r *Registry) execute(ctx context.Context, t Item, work Execute) error {
	r.mu.Lock()
	inputs := make(map[string]string)
	for _, id := range t.DependsOn {
		inputs[id] = r.state.Board[id].Report
	}
	r.mu.Unlock()
	assign := func(id string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		t.Owner = id
		return r.put(t)
	}
	for attempt := 0; attempt <= t.Retries; attempt++ {
		if err := ctx.Err(); err != nil {
			t.State, t.Error = "interrupted", err.Error()
			break
		}
		t.State, t.Error = "running", ""
		t.Attempts++
		report, err := work(ctx, t.Task, inputs, assign)
		t.Report = textutil.Truncate(protect.Redact(report), 8000)
		if err == nil {
			t.State, t.Error = "complete", ""
			break
		}
		t.State, t.Error = "failed", textutil.OneLine(protect.Redact(err.Error()), 1000)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrCapacity) {
			break
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.put(t)
}

// Run schedules one wave at a time. A failed dependency blocks its descendants
// while independent branches continue. A cancelled writer is never replayed.
func (r *Registry) Run(ctx context.Context, work Execute) error {
	if !r.scheduler.TryLock() {
		return errors.New("board is already running")
	}
	defer r.scheduler.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := r.claim()
		if err != nil || len(batch) == 0 {
			return err
		}
		var wg sync.WaitGroup
		errs := make([]error, len(batch))
		for i, t := range batch {
			wg.Go(func() { errs[i] = r.execute(ctx, t, work) })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}
}

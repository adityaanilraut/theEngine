// Package orchestration coordinates agents belonging to a single locked session.
package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

const Main = "main"

type Agent struct {
	ID, Parent, Profile, Model, Task, State string
	Started, Ended                          time.Time
	Depth, Steps, Tokens                    int
	Cost                                    *float64
	Background, Isolated, ReadOnly          bool
	Report                                  string `json:",omitempty"`
}

type state struct {
	Board    map[string]Item
	Agents   map[string]Agent
	Messages []Message
}

type Registry struct {
	scheduler sync.Mutex
	mu        sync.Mutex
	path      string
	limit     int
	peers     bool
	state     state
	live      map[string]chan struct{}
	wake      map[string]func()
}

var ErrCapacity = errors.New("agent limit reached; wait for a running agent to finish before delegating")

func Open(path string, limit int, peers bool) (*Registry, error) {
	if limit == 0 {
		limit = 4
	}
	r := &Registry{path: path, limit: limit, peers: peers, live: make(map[string]chan struct{}), wake: make(map[string]func())}
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, &r.state); err != nil {
			return nil, fmt.Errorf("load agent registry: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if r.state.Agents == nil {
		r.state.Agents = make(map[string]Agent)
	}
	if r.state.Board == nil {
		r.state.Board = make(map[string]Item)
	}
	for id, t := range r.state.Board {
		if t.State == "running" {
			t.State = "interrupted"
			r.state.Board[id] = t
		}
	}
	// Never automatically replay work interrupted by a process exit.
	for id, a := range r.state.Agents {
		if a.Ended.IsZero() {
			a.State = "interrupted"
			a.Ended = time.Now()
			r.state.Agents[id] = a
		}
	}
	return r, nil
}

func save(path string, value any) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return tools.WriteFileAtomic(path, data, 0600, true)
}

// Reserve before allocating a worktree or launching a goroutine. Waiting for
// capacity here would deadlock a nested agent whose caller holds the last slot.
func (r *Registry) Start(a Agent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.live) >= r.limit {
		return ErrCapacity
	}
	if a.ID == "" || a.ID == Main || r.live[a.ID] != nil {
		return errors.New("invalid or already active agent")
	}
	if a.Parent != Main && r.live[a.Parent] == nil {
		return errors.New("parent is not active")
	}
	if old, ok := r.state.Agents[a.ID]; ok && old.Parent != a.Parent {
		return errors.New("agent belongs to another parent")
	}
	a.Task = textutil.OneLine(protect.Redact(a.Task), 256)
	a.Started = time.Now()
	a.State = "running"
	next := r.state
	next.Agents = maps.Clone(next.Agents)
	next.Agents[a.ID] = a
	if err := save(r.path, next); err != nil {
		return err
	}
	r.state = next
	r.live[a.ID] = make(chan struct{})
	return nil
}

func (r *Registry) Update(id, status string, steps, tokens int, cost *float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live[id] == nil {
		return
	}
	a := r.state.Agents[id]
	a.State, a.Steps, a.Tokens, a.Cost = status, steps, tokens, cost
	r.state.Agents[id] = a
}

// Finish persists the outcome and optional background report together before
// waking waiters. Even a disk error must release the slot.
func (r *Registry) Finish(id, status, report string, notify bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	done := r.live[id]
	if done == nil {
		return errors.New("agent is not running")
	}
	delete(r.live, id)
	delete(r.wake, id)
	defer close(done)
	a := r.state.Agents[id]
	a.State, a.Ended = status, time.Now()
	a.Report = textutil.Truncate(protect.Redact(report), tools.MaxOutput)
	r.state.Agents[id] = a
	if notify {
		r.state.Messages = append(r.state.Messages, newMessage(id, a.Parent, "result", a.Report, nil))
	}
	return save(r.path, r.state)
}

func (r *Registry) visible(from, to string) bool {
	if from == Main {
		_, ok := r.state.Agents[to]
		return ok
	}
	a, ok := r.state.Agents[from]
	if !ok {
		return false
	}
	if to == a.Parent || to == from {
		return true
	}
	b, ok := r.state.Agents[to]
	return ok && (b.Parent == from || r.peers && a.Parent == b.Parent)
}

func (r *Registry) List(from string) []Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []Agent
	for id, a := range r.state.Agents {
		if r.visible(from, id) {
			a.Report = ""
			result = append(result, a)
		}
	}
	slices.SortFunc(result, func(a, b Agent) int { return a.Started.Compare(b.Started) })
	return result
}

func (r *Registry) Status(ctx context.Context, from, id string, wait time.Duration) (Agent, error) {
	r.mu.Lock()
	a, ok := r.state.Agents[id]
	done := r.live[id]
	allowed := r.visible(from, id)
	r.mu.Unlock()
	if !ok || !allowed {
		return Agent{}, errors.New("unknown or inaccessible agent")
	}
	if done != nil && wait > 0 {
		if from != Main && a.Parent != from {
			return Agent{}, errors.New("only wait on your own children")
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return Agent{}, ctx.Err()
		case <-done:
		case <-timer.C:
		}
		return r.Status(ctx, from, id, 0)
	}
	return a, nil
}

func (r *Registry) Available() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limit - len(r.live)
}

func (r *Registry) Listen(id string, wake func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wake[id] = wake
}

func (r *Registry) Send(from, to, kind, body string, artifacts []string) ([]Message, error) {
	// Do not invoke model callbacks while holding the registry lock.
	var wakeups []func()
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		for _, wake := range wakeups {
			wake()
		}
	}()
	if err := validateMessage(body, artifacts); err != nil {
		return nil, err
	}
	var recipients []string
	if kind == "broadcast" {
		for id := range r.live {
			if id != from && r.visible(from, id) {
				recipients = append(recipients, id)
			}
		}
		slices.Sort(recipients)
	} else {
		if from == to || !r.visible(from, to) {
			return nil, errors.New("unknown or inaccessible recipient")
		}
		recipients = []string{to}
	}
	if len(recipients) == 0 {
		return nil, errors.New("no active recipients")
	}
	var sent []Message
	for _, id := range recipients {
		sent = append(sent, newMessage(from, id, kind, body, artifacts))
	}
	next := r.state
	next.Messages = slices.Concat(next.Messages, sent)
	if err := save(r.path, next); err != nil {
		return nil, err
	}
	r.state = next
	for _, recipient := range recipients {
		if wake := r.wake[recipient]; wake != nil {
			wakeups = append(wakeups, wake)
		}
	}
	return sent, nil
}

func validateMessage(body string, artifacts []string) error {
	if strings.TrimSpace(body) == "" || len(body) > 8000 || len(artifacts) > 24 {
		return errors.New("provide 1–8000 bytes of text and at most 24 artifact references")
	}
	for _, ref := range artifacts {
		if len(ref) > 512 {
			return errors.New("artifact reference exceeds 512 bytes")
		}
	}
	return nil
}

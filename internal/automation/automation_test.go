package automation

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSharedBudget(t *testing.T) {
	g := NewTracker(Goal{Objective: "test", Status: "active", TokenLimit: 100, StepLimit: 2})
	limit, finish, err := g.Begin(t.Context(), 20, 200)
	if err != nil || limit != 80 {
		t.Fatalf("limit %d: %v", limit, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := g.Begin(ctx, 25, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting child: %v", err)
	}
	finish(65)
	if err := g.RequestFinish("complete"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.Begin(t.Context(), 35, 100); !errors.Is(err, ErrBudget) {
		t.Fatalf("unmetered final draft: %v", err)
	}
	if reminder := g.CheckCompletion(false); reminder == "" || g.Snapshot().Status != "active" {
		t.Fatal("failed checks closed goal")
	}
	limit, finish, err = g.Begin(t.Context(), 20, 0)
	if err != nil || limit != 15 {
		t.Fatalf("remaining %d: %v", limit, err)
	}
	finish(30)
	if _, _, err := g.Begin(t.Context(), 1, 1); !errors.Is(err, ErrBudget) {
		t.Fatalf("step cap: %v", err)
	}
	if s := g.Snapshot(); s.Steps != 2 || s.Tokens != 95 {
		t.Fatal(s)
	}
	if err := g.RequestFinish("paused"); err == nil {
		t.Fatal("invalid termination accepted")
	}
	if err := g.RequestFinish("blocked"); err != nil {
		t.Fatal(err)
	}
	if g.CheckCompletion(true) != "" || g.Snapshot().Status != "blocked" {
		t.Fatal(g.Snapshot())
	}
}

func TestGoalDeadlineAndReplacement(t *testing.T) {
	g := NewTracker(Goal{Objective: "first", Status: "active", Deadline: time.Now().Add(-time.Second)})
	if _, _, err := g.Begin(t.Context(), 0, 1); !errors.Is(err, ErrBudget) {
		t.Fatalf("deadline: %v", err)
	}
	if err := g.Create("second", "ok", false); err == nil {
		t.Fatal("silently replaced goal")
	}
	if err := g.Create("second", "ok", true); err != nil {
		t.Fatal(err)
	}
	if err := g.Budget("minutes", 1); err != nil || !g.Snapshot().Deadline.After(time.Now()) {
		t.Fatal(err)
	}
	if err := g.Budget("tokens", 0); err == nil {
		t.Fatal("zero token budget")
	}
}

func TestScheduleLifecycle(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)
	var s Schedules
	if _, err := s.Add("invalid", "bad", false, now); err == nil {
		t.Fatal("invalid expression")
	}
	once, err := s.Add("* * * * *", "once", false, now)
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := s.Add("*/5 * * * *", "repeat", true, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Pop(now); ok {
		t.Fatal("fired early")
	}
	later := now.Add(26 * time.Minute)
	if item, ok, err := s.Pop(later); err != nil || !ok || item.ID != once.ID || len(s) != 1 {
		t.Fatalf("once: %+v %v", item, err)
	}
	if item, ok, err := s.Pop(later); err != nil || !ok || item.ID != repeat.ID || !s[0].Next.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("repeat: %+v %v", item, err)
	}
	if _, ok, _ := s.Pop(later); ok {
		t.Fatal("replayed missed intervals")
	}
	if item, _, err := s.Pop(now.Add(8 * 24 * time.Hour)); err != nil || len(s) != 0 || item.Prompt != "" {
		t.Fatal("expired recurrence fired")
	}
	if err := s.Delete(once.ID); err == nil {
		t.Fatal("unknown id")
	}
}

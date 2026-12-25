package orchestration

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func registry(t *testing.T, path string, peers bool) *Registry {
	t.Helper()
	r, err := Open(path, 2, peers)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDurableMailbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.json")
	r := registry(t, path, true)
	for _, id := range []string{"a", "b"} {
		if err := r.Start(Agent{ID: id, Parent: Main}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Start(Agent{ID: "c", Parent: Main}); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	if _, err := r.Send("a", "b", "message", "first", []string{"contract.go"}); err != nil {
		t.Fatal(err)
	}
	first, ack := r.Inbox("b")
	if !strings.Contains(first, "contract.go") {
		t.Fatal(first)
	}
	if msgs, err := r.Send(Main, "", "broadcast", "second", nil); err != nil || len(msgs) != 2 {
		t.Fatal(msgs, err)
	}
	if err := ack(); err != nil {
		t.Fatal(err)
	}
	r = registry(t, path, false)
	if r.Available() != 2 || r.List(Main)[0].State != "interrupted" {
		t.Fatal("lost crash recovery")
	}
	if _, err := r.Send("a", "b", "message", "private", nil); err == nil {
		t.Fatal("peer messaging disabled")
	}
	if _, err := r.Send("a", "outside", "message", "private", nil); err == nil {
		t.Fatal("unknown recipient")
	}
	if len(r.List("a")) != 1 {
		t.Error("peer visibility leaked")
	}
	data, ack := r.Inbox("b")
	if strings.Contains(data, "first") || !strings.Contains(data, "second") {
		t.Fatal(data)
	}
	if err := ack(); err != nil || r.Pending("b") || !r.Pending("a") {
		t.Fatal("incorrect ack", err)
	}
	if len(r.History("b")) != 2 {
		t.Fatal("lost delivery history")
	}
}

func TestStatusWaitAndReports(t *testing.T) {
	r := registry(t, "", false)
	if err := r.Start(Agent{ID: "a", Parent: Main}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Status(ctx, Main, "a", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := r.Status(t.Context(), "a", "a", time.Second); err == nil {
		t.Fatal("self wait")
	}
	go func() {
		if err := r.Finish("a", "complete", "report", true); err != nil {
			t.Error(err)
		}
	}()
	a, err := r.Status(t.Context(), Main, "a", time.Second)
	if err != nil || a.State != "complete" || a.Report != "report" || !r.Pending(Main) {
		t.Fatal(a, err)
	}
}

func TestBoardDependencyWaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.json")
	r := registry(t, path, false)
	for _, bad := range []Task{{ID: "cycle", Prompt: "x", DependsOn: []string{"cycle"}}, {ID: "unsafe", Prompt: "x", Retries: 1}} {
		if r.Add(bad) == nil {
			t.Fatal("accepted invalid task", bad)
		}
	}
	for _, task := range []Task{{ID: "a", Prompt: "one", ReadOnly: true, Retries: 1}, {ID: "b", Prompt: "two", ReadOnly: true}, {ID: "c", Prompt: "join", DependsOn: []string{"a", "b"}}} {
		if err := r.Add(task); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	attempts := map[string]int{}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	work := func(ctx context.Context, task Task, inputs map[string]string, assign func(string) error) (string, error) {
		if err := assign(task.ID + "-worker"); err != nil {
			return "", err
		}
		mu.Lock()
		attempts[task.ID]++
		n := attempts[task.ID]
		mu.Unlock()
		if task.ReadOnly && n == 1 {
			ready <- struct{}{}
			<-release
		}
		if task.ID == "a" && n == 1 || task.ID == "b" && task.Profile != "replacement" {
			return "", errors.New("retry")
		}
		if task.ID == "c" && (inputs["a"] != "one" || inputs["b"] != "two") {
			t.Errorf("missing input %v", inputs)
		}
		return task.Prompt, nil
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(t.Context(), work) }()
	for range 2 {
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("no parallelism")
		}
	}
	crashed := registry(t, path, false)
	if crashed.Board()[0].State != "interrupted" {
		t.Error("uncertain task could replay")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	items := r.Board()
	if items[0].Attempts != 2 || items[1].State != "failed" || items[2].State != "blocked" {
		t.Fatal(items)
	}
	r = registry(t, path, false)
	if err := r.Retry("b", "replacement"); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(t.Context(), work); err != nil {
		t.Fatal(err)
	}
	if item := r.Board()[2]; item.State != "complete" || item.Owner != "c-worker" || attempts["a"] != 2 {
		t.Fatal(item, attempts)
	}
}

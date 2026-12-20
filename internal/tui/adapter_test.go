package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/permissions"
)

type fakeSink struct {
	mu     sync.Mutex
	prints []string
	msgs   []tea.Msg
}

func (f *fakeSink) Println(args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prints = append(f.prints, fmt.Sprint(args...))
}

func (f *fakeSink) Send(msg tea.Msg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, msg)
}

func (f *fakeSink) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, p := range f.prints {
		out = append(out, strings.Split(p, "\n")...)
	}
	return out
}

func (f *fakeSink) lastPartial() (partialMsg, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, msg := range slices.Backward(f.msgs) {
		if p, ok := msg.(partialMsg); ok {
			return p, true
		}
	}
	return "", false
}

func newTestAdapter() (*Adapter, *fakeSink) {
	a := newAdapter(false)
	f := &fakeSink{}
	a.p = f
	return a, f
}

func TestTextStreamsCompletedLines(t *testing.T) {
	a, f := newTestAdapter()
	a.Text("ab")
	a.Text("c\nde")
	if got := f.lines(); !slices.Equal(got, []string{"", "Assistant", "abc"}) {
		t.Fatalf("printed %q, want [abc]", got)
	}
	if p, _ := f.lastPartial(); p != "de" {
		t.Fatalf("partial = %+v, want de", p)
	}
	a.EndTurn()
	if got := f.lines(); !slices.Equal(got, []string{"", "Assistant", "abc", "de"}) {
		t.Fatalf("after EndTurn printed %q", got)
	}
	if p, _ := f.lastPartial(); p != "" {
		t.Fatalf("partial not cleared: %+v", p)
	}
}

func TestReasoningFlushesBeforeText(t *testing.T) {
	a, f := newTestAdapter()
	a.Reasoning("thinking")
	if !slices.Contains(f.msgs, tea.Msg(reasoningMsg("thinking"))) {
		t.Fatalf("thinking was not made available to inspect: %v", f.msgs)
	}
	a.Text("answer\n")
	got := f.lines()
	if !slices.Equal(got, []string{"Thinking · Ctrl+T details", "", "Assistant", "answer"}) {
		t.Fatalf("printed %q", got)
	}
}

func TestLogFlushesPartialFirst(t *testing.T) {
	a, f := newTestAdapter()
	a.Text("partial")
	a.Log("▸ shell ls")
	got := f.lines()
	if !slices.Equal(got, []string{"", "Assistant", "partial", "▸ shell ls"}) {
		t.Fatalf("printed %q", got)
	}
}

func TestBlankLinesSurvive(t *testing.T) {
	a, f := newTestAdapter()
	a.Text("\n")
	if got := f.lines(); !slices.Equal(got, []string{"", "Assistant", " "}) {
		t.Fatalf("blank line printed as %q", got)
	}
}

func TestConcurrentLogsKeepPerGoroutineOrder(t *testing.T) {
	a, f := newTestAdapter()
	const workers, n = 50, 20
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range n {
				a.Log(fmt.Sprintf("w%d-%d", w, i))
			}
		})
	}
	wg.Wait()
	got := f.lines()
	if len(got) != workers*n {
		t.Fatalf("got %d lines, want %d", len(got), workers*n)
	}
	next := map[int]int{}
	for _, line := range got {
		var w, i int
		fmt.Sscanf(line, "w%d-%d", &w, &i)
		if i != next[w] {
			t.Fatalf("worker %d: got %d, want %d", w, i, next[w])
		}
		next[w]++
	}
}

func TestBusySubmissionKeepsItsHandlerAfterSettlement(t *testing.T) {
	a, f := newTestAdapter()
	m := newModel(a, false)
	var steered []string
	m.Update(busyMsg(func(s string) {
		steered = append(steered, s)
	}))
	typeText(m, "use tabs")
	press(m, "enter")
	ev := nextEvent(t, a)
	m.Update(busyMsg(nil))
	a.submit(ev.text, ev.handler)
	if len(steered) != 1 || steered[0] != "use tabs" {
		t.Fatalf("steered = %q", steered)
	}
	a.submit("hello", nil)
	line, ok := a.Input(defaultPrompt)
	if !ok || line != "hello" {
		t.Fatalf("Input = %q, %v", line, ok)
	}
	if got := f.lines(); !slices.Equal(got, []string{"", "You", "hello"}) {
		t.Fatalf("echo = %q", got)
	}
}

func TestInputEndsWhenProgramExits(t *testing.T) {
	a, _ := newTestAdapter()
	close(a.done)
	if _, ok := a.Input(defaultPrompt); ok {
		t.Fatal("Input should report false after exit")
	}
	if _, err := a.Ask(context.Background(), permissions.Request{Tool: "test", Arguments: []byte(`{}`)}); !errors.Is(err, io.EOF) {
		t.Fatalf("Ask after exit = %v, want EOF", err)
	}
}

func askOf(f *fakeSink) (askMsg, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.msgs {
		if q, ok := m.(askMsg); ok {
			return q, true
		}
	}
	return askMsg{}, false
}

func TestAskReturnsReply(t *testing.T) {
	a, f := newTestAdapter()
	go func() {
		for {
			if q, ok := askOf(f); ok {
				q.reply <- "y"
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	ans, err := a.Ask(context.Background(), permissions.Request{Tool: "test", Arguments: []byte(`{}`)})
	if err != nil || ans != "y" {
		t.Fatalf("Ask = %q, %v", ans, err)
	}
	if got := f.lines(); len(got) != 1 || got[0] != "Allowed once · test" {
		t.Fatalf("recorded %q", got)
	}
}

func TestAskCanceled(t *testing.T) {
	a, f := newTestAdapter()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Ask(ctx, permissions.Request{Tool: "test", Arguments: []byte(`{}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.msgs[len(f.msgs)-1].(askCancelMsg); !ok {
		t.Fatal("expected askCancelMsg to be sent")
	}
}

func TestInterruptQuitsWhenIdle(t *testing.T) {
	a, f := newTestAdapter()
	a.Bind(func() bool { return false }, nil, nil)
	a.interrupt()
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.msgs[len(f.msgs)-1].(tea.QuitMsg); !ok {
		t.Fatalf("expected QuitMsg, got %T", f.msgs[len(f.msgs)-1])
	}
}

func TestInterruptCancelsTurn(t *testing.T) {
	a, f := newTestAdapter()
	called := false
	a.Bind(func() bool { called = true; return true }, nil, nil)
	a.interrupt()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !called {
		t.Fatal("interrupt callback not called")
	}
	for _, m := range f.msgs {
		if _, ok := m.(tea.QuitMsg); ok {
			t.Fatal("should not quit while a turn was cancelled")
		}
	}
}

func TestIdleShortcutsRunInInputOrder(t *testing.T) {
	a, _ := newTestAdapter()
	var calls []string
	a.SetShortcuts(
		func() { calls = append(calls, "mode") },
		func() { calls = append(calls, "thinking") },
	)
	go a.dispatch()
	defer close(a.done)
	a.events <- event{kind: evTogglePlan}
	a.events <- event{kind: evSubmit, text: "hello"}
	a.events <- event{kind: evCycleThinking}
	for i, want := range []string{"", "hello", ""} {
		line, open, due := a.InputUntil(defaultPrompt, time.Now().Add(time.Second))
		if !open || due || line != want {
			t.Fatalf("input %d got %q, open=%v due=%v", i, line, open, due)
		}
		if i == 1 && !slices.Equal(calls, []string{"mode"}) {
			t.Fatalf("shortcuts before submission = %v", calls)
		}
	}
	if !slices.Equal(calls, []string{"mode", "thinking"}) {
		t.Fatalf("shortcut order = %v", calls)
	}
}

func TestConsecutiveReadsPreserveInspectorAndOrder(t *testing.T) {
	a, f := newTestAdapter()
	for i, path := range []string{"a.go", "b.go", "a.go"} {
		entry := agent.NewToolActivity("read_file", path)
		a.ToolActivity(entry)
		entry.State, entry.Output, entry.Duration = agent.ToolDone, fmt.Sprint(i), time.Millisecond
		a.ToolActivity(entry)
	}
	a.ToolActivity(agent.ToolActivity{Name: "bash", State: agent.ToolFailed, Output: "ok a\nok b\nok c\n--- FAIL: TestAdd\nmath_test.go:90: expected 5\nFAIL\nerror: exit status 1"})
	a.ToolActivity(agent.ToolActivity{Name: "read", Target: "c.go", State: agent.ToolDone})
	a.EndTurn()
	lines := f.lines()
	if len(lines) != 7 || !strings.Contains(lines[0], "Read 2 files · 3ms") || !strings.Contains(lines[2], "TestAdd") || !strings.Contains(lines[3], "expected 5") || !strings.Contains(lines[6], "Read c.go") {
		t.Fatal(lines)
	}
	m := newModel(a, false)
	for _, msg := range f.msgs {
		m.Update(msg)
	}
	m.openTools()
	if len(m.picker.items) != 5 || m.picker.items[2].tool.Output != "2" {
		t.Fatal(m.picker.items)
	}
}

package app

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type recordedAgentEvent struct {
	run   *ui.AgentRun
	event agent.Event
	usage agent.UsageStats
}

type recordedAgentMode struct {
	reset, canStop bool
}

type monitorFrontend struct {
	replayView
	mu         sync.Mutex
	events     []recordedAgentEvent
	modes      []recordedAgentMode
	toolEvents []agent.ToolActivity
	onStarted  func(*ui.AgentRun)
}

func (f *monitorFrontend) ToolActivity(e agent.ToolActivity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.toolEvents = append(f.toolEvents, e)
}

func (f *monitorFrontend) AgentActivity(run *ui.AgentRun, e agent.Event, usage agent.UsageStats) {
	f.mu.Lock()
	f.events = append(f.events, recordedAgentEvent{run, e, usage})
	cb := f.onStarted
	if e.Kind == agent.RunStart {
		f.onStarted = nil
	}
	f.mu.Unlock()
	if e.Kind == agent.RunStart && cb != nil {
		cb(run)
	}
}

func (f *monitorFrontend) AgentMode(reset, canStop bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modes = append(f.modes, recordedAgentMode{reset, canStop})
}

func TestDelegateReportsAgentMonitorEventsAndModes(t *testing.T) {
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.TextDelta("done inspecting"))
	})
	fe := &monitorFrontend{}
	a.ui = fe
	a.workspace = fe

	if err := a.Load(session.New(a.sess.Dir, a.cfg.Model)); err != nil {
		t.Fatal(err)
	}
	a.setPlanning(true)
	a.setPlanning(false)

	fe.mu.Lock()
	if len(fe.modes) != 3 ||
		fe.modes[0] != (recordedAgentMode{reset: true, canStop: true}) ||
		fe.modes[1] != (recordedAgentMode{reset: false, canStop: false}) ||
		fe.modes[2] != (recordedAgentMode{reset: false, canStop: true}) {
		t.Fatalf("unexpected agent modes: %+v", fe.modes)
	}
	fe.mu.Unlock()

	var logged []string
	out, err := a.delegate(t.Context(), delegation{Profile: "explore", Description: "Audit", Prompt: "check repo"}, func(s string) {
		logged = append(logged, s)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(logged) != 0 {
		t.Fatalf("subagent logs should not leak to parent log when AgentMonitor is active, got %q", logged)
	}
	if !strings.Contains(out, "done inspecting") {
		t.Fatalf("unexpected delegate output: %s", out)
	}

	fe.mu.Lock()
	defer fe.mu.Unlock()
	if len(fe.events) < 2 {
		t.Fatalf("expected start and end events, got %d", len(fe.events))
	}
	first := fe.events[0]
	last := fe.events[len(fe.events)-1]
	if first.event.Kind != agent.RunStart || first.run.Profile != "explore" || first.run.Description != "Audit" || first.run.Cancel == nil {
		t.Fatalf("unexpected start event: %+v run=%+v", first.event, first.run)
	}
	if last.event.Kind != agent.RunEnd || last.event.Outcome != agent.Complete || last.run != first.run {
		t.Fatalf("unexpected end event: %+v", last.event)
	}
	if len(fe.toolEvents) != 0 {
		t.Fatalf("child tool events should stay in AgentMonitor, leaked %d to parent ToolActivity", len(fe.toolEvents))
	}
	for _, ev := range fe.events {
		if ev.event.Kind == agent.ReasoningDelta {
			t.Fatal("reasoning deltas should not be forwarded to agent monitor")
		}
	}
}

func TestDelegateCancelViaAgentRun(t *testing.T) {
	started := make(chan *ui.AgentRun, 1)
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		<-unblock
		return llmtest.SSE(llmtest.TextDelta("late"))
	})
	fe := &monitorFrontend{
		onStarted: func(run *ui.AgentRun) { started <- run },
	}
	a.ui = fe
	a.workspace = fe

	done := make(chan error, 1)
	go func() {
		_, err := a.delegate(context.Background(), delegation{Profile: "explore", Description: "Slow", Prompt: "wait"}, nil)
		done <- err
	}()

	run := <-started
	run.Cancel()

	if err := <-done; err == nil {
		t.Fatal("expected cancelled delegate error")
	}

	fe.mu.Lock()
	defer fe.mu.Unlock()
	last := fe.events[len(fe.events)-1]
	if last.event.Kind != agent.RunEnd || last.event.Outcome != agent.Cancelled {
		t.Fatalf("expected cancelled RunEnd, got %+v", last.event)
	}
}

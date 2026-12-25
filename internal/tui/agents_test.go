package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

func pressCtrlG(m *model) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	return cmd
}

func TestAgentPanelLivePreviewFocusInspectAndStop(t *testing.T) {
	m, _ := newTestModel()
	m.width, m.height = 90, 24
	m.Update(agentModeMsg{reset: false, canStop: true})

	stopped := 0
	r1 := &ui.AgentRun{
		ID:          "a1",
		Profile:     "explore",
		Description: "Auth audit",
		Model:       "test-model",
		Prompt:      "Inspect middleware",
		Background:  true,
		Cancel:      func() { stopped++ },
	}
	r2 := &ui.AgentRun{
		ID:          "a2",
		Profile:     "coder",
		Description: "Fix handler",
		Model:       "test-model",
		Prompt:      "Patch bug",
		Background:  true,
		Cancel:      func() {},
	}

	_, cmd := m.Update(agentMsg{run: r1, event: agent.Event{Kind: agent.RunStart}})
	if cmd == nil || !m.ticking {
		t.Fatal("starting first agent should start spinner tick")
	}
	m.Update(agentMsg{run: r2, event: agent.Event{Kind: agent.RunStart}})
	m.Update(agentMsg{
		run:   r1,
		event: agent.Event{Kind: agent.ToolEvent, Tool: agent.ToolActivity{ID: 1, Name: "read", Target: "auth.go", State: agent.ToolRunning}},
		usage: agent.UsageStats{PromptTokens: 120, CompletionTokens: 30},
	})
	m.Update(agentMsg{
		run:   r1,
		event: agent.Event{Kind: agent.ToolEvent, Tool: agent.ToolActivity{ID: 2, Name: "grep", Target: "token", State: agent.ToolRunning, Update: "Searching tokens"}},
		usage: agent.UsageStats{PromptTokens: 120, CompletionTokens: 30},
	})

	view := m.View().Content
	if !strings.Contains(view, "Ctrl+G Agents · 2 running · 0 finished") {
		t.Fatalf("missing footer summary:\n%s", view)
	}
	if strings.Contains(view, "explore · Auth audit") || strings.Contains(view, "Searching tokens") {
		t.Fatalf("main view should not be bloated with subagent calls:\n%s", view)
	}

	// Open focused agent panel and select r1.
	pressCtrlG(m)
	if !m.agents.focused {
		t.Fatal("ctrl+g should focus agent panel")
	}
	press(m, "up")
	panel := m.View().Content
	if !strings.Contains(panel, "Agents · 2 running") || !strings.Contains(panel, "Main · Idle") || !strings.Contains(panel, "x stop") {
		t.Fatalf("unexpected panel view:\n%s", panel)
	}
	if !strings.Contains(panel, "explore · Auth audit") || !strings.Contains(panel, "Searching tokens +1") || !strings.Contains(panel, "150 tok") {
		t.Fatalf("missing live subagent details inside agent panel:\n%s", panel)
	}

	// Inspect transcript while streaming.
	press(m, "enter")
	if m.details == nil || !m.agents.inspecting {
		t.Fatal("enter should open agent transcript")
	}
	m.Update(agentMsg{run: r1, event: agent.Event{Kind: agent.TextDelta, Text: "Found issue in middleware."}})
	detail := m.View().Content
	if !strings.Contains(detail, "Inspect middleware") || !strings.Contains(detail, "Found issue in middleware.") {
		t.Fatalf("inspect view missing prompt or streamed draft:\n%s", detail)
	}

	// Back to panel, stop r1 once; repeat x should not cancel twice.
	press(m, "esc")
	if m.details != nil || m.agents.inspecting || !m.agents.focused {
		t.Fatal("esc from inspect should return to agent panel")
	}
	stopCmd := press(m, "x")
	if stopCmd == nil {
		t.Fatal("x should return cancel command")
	}
	stopCmd()
	if stopped != 1 {
		t.Fatalf("expected cancel called once, got %d", stopped)
	}
	if !strings.Contains(m.View().Content, "Stopping") {
		t.Fatalf("expected Stopping label after x:\n%s", m.View().Content)
	}
	if press(m, "x") != nil {
		t.Fatal("second x while stopping should be ignored")
	}

	// Complete r1 and cancel r2; verify ticker shuts down when idle.
	m.Update(agentMsg{run: r1, event: agent.Event{Kind: agent.RunEnd, Outcome: agent.Complete}})
	m.Update(agentMsg{run: r2, event: agent.Event{Kind: agent.RunEnd, Outcome: agent.Cancelled}})
	if running, _, _ := m.agents.counts(); running != 0 {
		t.Fatalf("expected 0 running, got %d", running)
	}
	panel = m.View().Content
	if !strings.Contains(panel, "✓ Completed") || !strings.Contains(panel, "■ Cancelled") {
		t.Fatalf("missing outcome indicators:\n%s", panel)
	}
	_, tickCmd := m.Update(tickMsg{})
	if m.ticking || tickCmd != nil {
		t.Fatal("ticker should stop when main and all agents are idle")
	}

	// Collapse back to prompt.
	press(m, "esc")
	if m.agents.focused || !m.agents.collapsed {
		t.Fatal("esc from panel should unfocus and collapse")
	}
	if !strings.Contains(m.View().Content, "Ctrl+G Agents · 0 running · 2 finished") {
		t.Fatalf("footer should retain finished count:\n%s", m.View().Content)
	}
}

func TestAgentPanelStopBlockedInReadOnlyMode(t *testing.T) {
	m, _ := newTestModel()
	m.Update(agentModeMsg{reset: false, canStop: false})
	stopped := false
	run := &ui.AgentRun{Profile: "explore", Description: "Scan", Prompt: "scan", Background: true, Cancel: func() { stopped = true }}
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.RunStart}})
	pressCtrlG(m)
	if strings.Contains(m.View().Content, "x stop") {
		t.Fatal("read-only mode should not advertise stop hint")
	}
	if cmd := press(m, "x"); cmd != nil || stopped {
		t.Fatal("x should not stop agents when canStop is false")
	}
	if !strings.Contains(m.View().Content, "read-only") {
		t.Fatalf("expected read-only hint when stopping is blocked:\n%s", m.View().Content)
	}
}

func TestAgentActivityDoesNotBloatMainScrollback(t *testing.T) {
	a, f := newTestAdapter()
	run := &ui.AgentRun{Profile: "explore", Description: "Auth scan", Model: "m1", Background: true}
	a.AgentActivity(run, agent.Event{Kind: agent.RunStart}, agent.UsageStats{})
	a.AgentActivity(run, agent.Event{
		Kind: agent.ToolEvent,
		Tool: agent.ToolActivity{ID: 1, Name: "read", Target: "auth.go", State: agent.ToolDone},
	}, agent.UsageStats{PromptTokens: 1200, CompletionTokens: 300})
	a.AgentActivity(run, agent.Event{
		Kind:    agent.RunEnd,
		Outcome: agent.Failed,
		Err:     errors.New("timeout"),
	}, agent.UsageStats{PromptTokens: 1200, CompletionTokens: 300})

	if lines := f.lines(); len(lines) != 0 {
		t.Fatalf("expected no subagent spam in main scrollback, got %q", lines)
	}
	if got := textutil.FormatTokens(1500); got != "1.5k" {
		t.Fatalf("FormatTokens(1500) = %q", got)
	}

	m, _ := newTestModel()
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.RunStart}})
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.RunEnd, Outcome: agent.Failed}})
	if got := m.View().Content; !strings.Contains(got, "0 running · 1 finished · 1 failed") {
		t.Fatalf("footer should surface failed count:\n%s", got)
	}
}

func TestAgentPanelMidStreamFailureAndOutcomes(t *testing.T) {
	m, _ := newTestModel()
	m.width, m.height = 80, 24
	failRun := &ui.AgentRun{Profile: "coder", Description: "Patch", Prompt: "do it"}
	m.Update(agentMsg{run: failRun, event: agent.Event{Kind: agent.RunStart}})
	m.Update(agentMsg{run: failRun, event: agent.Event{Kind: agent.TextDelta, Text: "partial answer"}})
	m.Update(agentMsg{run: failRun, event: agent.Event{Kind: agent.RunEnd, Outcome: agent.Failed, Err: errors.New("boom")}})

	row := m.agents.rows[0]
	if row.draft != "" {
		t.Fatalf("draft should be cleared on RunEnd, got %q", row.draft)
	}
	if strings.Contains(row.transcript, " · \n") {
		t.Fatalf("empty model/id should not produce trailing separator:\n%s", row.transcript)
	}
	partialIdx := strings.Index(row.transcript, "partial answer")
	errIdx := strings.Index(row.transcript, "boom")
	if partialIdx < 0 || errIdx < 0 || partialIdx > errIdx {
		t.Fatalf("expected partial draft flushed before error:\n%s", row.transcript)
	}
	if status, _ := row.status(0); status != "✗ Failed" {
		t.Fatalf("unexpected failed status: %q", status)
	}

	blockedRun := &ui.AgentRun{Profile: "plan", Description: "Design", Prompt: "plan it"}
	m.Update(agentMsg{run: blockedRun, event: agent.Event{Kind: agent.RunStart}})
	m.Update(agentMsg{run: blockedRun, event: agent.Event{Kind: agent.RunEnd, Outcome: agent.Blocked}})
	if status, _ := m.agents.rows[1].status(0); status != "⊘ Blocked" {
		t.Fatalf("unexpected blocked status: %q", status)
	}
}

func TestAgentPanelResetAndNarrowRendering(t *testing.T) {
	m, _ := newTestModel()
	m.width, m.height = 8, 4
	run := &ui.AgentRun{Profile: "explore", Description: "Long title here", Prompt: "check", Background: true}
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.RunStart}})
	pressCtrlG(m)
	_ = m.View() // must not panic on narrow terminal
	press(m, "enter")
	_ = m.View()

	m.Update(agentModeMsg{reset: true, canStop: true})
	if len(m.agents.rows) != 0 || m.agents.focused || m.agents.inspecting || m.details != nil {
		t.Fatal("reset should clear agent state and close inspected agent detail")
	}

	// Non-agent details should remain open on reset.
	m.details = &detailPage{title: "Tool output", text: "ok"}
	m.Update(agentModeMsg{reset: true, canStop: true})
	if m.details == nil {
		t.Fatal("reset should not close non-agent detail pages")
	}
}

func TestAgentPanelTrimPreservesLiveAndSelectedRows(t *testing.T) {
	p := agentPanel{focused: true}
	live := &ui.AgentRun{Profile: "explore", Description: "Active", Prompt: "work", Background: true}
	p.update(agentMsg{run: live, event: agent.Event{Kind: agent.RunStart}})
	for i := range 45 {
		r := &ui.AgentRun{Profile: "coder", Description: fmt.Sprintf("Done %d", i), Prompt: "p"}
		p.update(agentMsg{run: r, event: agent.Event{Kind: agent.RunStart}})
		p.update(agentMsg{run: r, event: agent.Event{Kind: agent.RunEnd, Outcome: agent.Complete}})
	}
	if len(p.rows) != 40 {
		t.Fatalf("expected trim to 40 rows, got %d", len(p.rows))
	}
	if p.rows[0].live != live {
		t.Fatal("active row should never be evicted")
	}
	if p.rows[p.selected].started.IsZero() {
		t.Fatal("selected row should remain valid")
	}
}

func TestAgentHierarchyMailAndCost(t *testing.T) {
	m, _ := newTestModel()
	m.width, m.height = 110, 25
	run := &ui.AgentRun{ID: "worker", Parent: "lead", Depth: 2, Profile: "explore", Description: "Check API"}
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.RunStart}})
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.TurnStart}})
	m.Update(agentMsg{run: run, event: agent.Event{Kind: agent.MailEvent, Text: "API changed"}, usage: agent.UsageStats{HasCost: true, Cost: 0.002}})
	pressCtrlG(m)
	if v := m.View().Content; !strings.Contains(v, "↳") || !strings.Contains(v, "$0.0020") {
		t.Fatal(v)
	}
	press(m, "enter")
	v := m.View().Content
	for _, want := range []string{"parent lead", "Step 1", "API changed"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %s in %s", want, v)
		}
	}
}

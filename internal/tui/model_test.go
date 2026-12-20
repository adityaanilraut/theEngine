package tui

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

func newTestModel() (*model, *Adapter) {
	a, _ := newTestAdapter()
	return newModel(a, false), a
}

func press(m *model, s string) tea.Cmd {
	var k tea.KeyPressMsg
	switch s {
	case "enter":
		k = tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		k = tea.KeyPressMsg{Code: tea.KeyEscape}
	case "up":
		k = tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		k = tea.KeyPressMsg{Code: tea.KeyDown}
	case "end":
		k = tea.KeyPressMsg{Code: tea.KeyEnd}
	case "tab":
		k = tea.KeyPressMsg{Code: tea.KeyTab}
	case "alt+enter":
		k = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}
	case "ctrl+c":
		k = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+d":
		k = tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
	case "ctrl+o":
		k = tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}
	default:
		r := []rune(s)[0]
		k = tea.KeyPressMsg{Code: r, Text: s}
	}
	_, cmd := m.Update(k)
	return cmd
}

func typeText(m *model, s string) {
	for _, r := range s {
		press(m, string(r))
	}
}

func nextEvent(t *testing.T, a *Adapter) event {
	t.Helper()
	select {
	case ev := <-a.events:
		return ev
	default:
		t.Fatal("no event emitted")
		return event{}
	}
}

func noEvent(t *testing.T, a *Adapter) {
	t.Helper()
	select {
	case ev := <-a.events:
		t.Fatalf("unexpected event %+v", ev)
	default:
	}
}

func TestEnterSubmitsAndAltEnterAddsNewline(t *testing.T) {
	m, a := newTestModel()
	typeText(m, "hi")
	press(m, "alt+enter")
	typeText(m, "there")
	press(m, "enter")
	if ev := nextEvent(t, a); ev.kind != evSubmit || ev.text != "hi\nthere" {
		t.Fatalf("event %+v", ev)
	}
	if !m.ed.empty() {
		t.Fatal("editor not cleared after submit")
	}
	press(m, "enter") // empty input while idle does nothing
	noEvent(t, a)
}

func TestCtrlCIdleClearsThenQuitsViaAdapter(t *testing.T) {
	m, a := newTestModel()
	typeText(m, "draft")
	press(m, "ctrl+c")
	noEvent(t, a)
	if !m.ed.empty() {
		t.Fatal("first ctrl+c should clear input")
	}
	press(m, "ctrl+c")
	if ev := nextEvent(t, a); ev.kind != evInterrupt {
		t.Fatalf("event %+v", ev)
	}
}

func TestCtrlCBusyInterrupts(t *testing.T) {
	m, a := newTestModel()
	m.Update(busyMsg(func(string) {}))
	typeText(m, "typing")
	press(m, "ctrl+c")
	if ev := nextEvent(t, a); ev.kind != evInterrupt {
		t.Fatalf("event %+v", ev)
	}
	if m.ed.value() != "typing" {
		t.Fatal("busy ctrl+c should keep typed input")
	}
}

func TestCtrlDQuitsOnlyWhenEmpty(t *testing.T) {
	m, _ := newTestModel()
	typeText(m, "x")
	if cmd := press(m, "ctrl+d"); cmd != nil {
		t.Fatal("ctrl+d with input should not quit")
	}
	m.ed.reset()
	cmd := press(m, "ctrl+d")
	if cmd == nil {
		t.Fatal("ctrl+d on empty input should quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("expected tea.Quit")
	}
}

func TestAskRequiresConfirmation(t *testing.T) {
	m, _ := newTestModel()
	typeText(m, "draft") // typed before the prompt; must not answer it
	reply := make(chan string, 1)
	m.Update(askMsg{request: permissions.Request{Tool: "bash", Arguments: []byte(`{}`)}, reply: reply})
	press(m, "a")
	select {
	case <-reply:
		t.Fatal("approval was sent without Enter")
	default:
	}
	press(m, "enter")
	if got := <-reply; got != "a" {
		t.Fatalf("reply %q", got)
	}
	if len(m.asks) != 0 || m.ed.value() != "draft" {
		t.Fatalf("asks %d, editor %q", len(m.asks), m.ed.value())
	}
}

func TestFreeTextQuestionPreservesDraft(t *testing.T) {
	m, _ := newTestModel()
	typeText(m, "draft")
	reply := make(chan string, 1)
	ask := askMsg{request: permissions.Request{Question: "Which format?\n1. CSV\n2. PDF"}, reply: reply}
	m.Update(ask)
	if !strings.Contains(m.View().Content, "Which format?") {
		t.Fatal("missing question")
	}
	typeText(m, "another")
	press(m, "enter")
	if got := <-reply; got != "another" || m.ed.value() != "draft" {
		t.Fatalf("answer %q, editor %q", got, m.ed.value())
	}
	m.Update(ask)
	press(m, "esc")
	if got := <-reply; got != "" {
		t.Fatalf("skip: %q", got)
	}
}

func TestAskFeedback(t *testing.T) {
	m, _ := newTestModel()
	reply := make(chan string, 1)
	m.Update(askMsg{request: permissions.Request{Tool: "bash", Arguments: []byte(`{}`)}, reply: reply})
	press(m, "f")
	typeText(m, "yes")
	press(m, "enter")
	if got := <-reply; got != "feedback: yes" {
		t.Fatalf("reply %q", got)
	}
}

func TestApprovalCanScrollToEndOfFullArguments(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 9})
	args := fmt.Appendf(nil, `{"command":"%s full-tail"}`, strings.Repeat("x", 360))
	m.Update(askMsg{request: permissions.Request{Tool: "bash", Arguments: args}, reply: make(chan string, 1)})
	if strings.Contains(m.View().Content, "full-tail") {
		t.Fatal("expected the command to exceed the viewport")
	}
	press(m, "end")
	if got := m.View().Content; !strings.Contains(got, "full-tail") || !strings.Contains(got, "Allow until exit") {
		t.Fatalf("missing command tail or approval choices:\n%s", got)
	}
}

func TestAskEscDeniesAndCancelRemoves(t *testing.T) {
	m, _ := newTestModel()
	r1, r2 := make(chan string, 1), make(chan string, 1)
	m.Update(askMsg{request: permissions.Request{Tool: "one", Arguments: []byte(`{}`)}, reply: r1})
	m.Update(askMsg{request: permissions.Request{Tool: "two", Arguments: []byte(`{}`)}, reply: r2})
	press(m, "esc")
	if got := <-r1; got != "n" {
		t.Fatalf("reply %q", got)
	}
	m.Update(askCancelMsg{reply: r2})
	if len(m.asks) != 0 {
		t.Fatal("cancelled ask not removed")
	}
}

func TestPasteGoesToActiveEditor(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.PasteMsg{Content: "line1\nline2"})
	if m.ed.value() != "line1\nline2" {
		t.Fatalf("editor %q", m.ed.value())
	}
}

func TestTabCompletes(t *testing.T) {
	m, _ := newTestModel()
	m.Update(commandsMsg{{Name: "/model"}, {Name: "/new"}})
	typeText(m, "/mo")
	press(m, "tab")
	if m.ed.value() != "/model " {
		t.Fatalf("editor %q", m.ed.value())
	}
}

func TestSlashOpensMenuAndEnterInsertsCommand(t *testing.T) {
	m, a := newTestModel()
	m.Update(commandsMsg([]ui.Command{
		{Name: "/new", Description: "Start a new session"},
		{Name: "/resume", Arguments: "[id]", Description: "Open a saved session"},
	}))
	typeText(m, "/")
	if got := m.View().Content; !strings.Contains(got, "/resume [id]  Open a saved session") {
		t.Fatalf("menu missing a command description:\n%s", got)
	}
	press(m, "down")
	press(m, "enter")
	noEvent(t, a)
	press(m, "enter")
	if ev := nextEvent(t, a); strings.TrimSpace(ev.text) != "/resume" {
		t.Fatalf("selected submission = %+v", ev)
	}
}

func TestSessionPickerSearchAndEscapePreserveDraft(t *testing.T) {
	m, _ := newTestModel()
	m.ed.set("draft")
	reply := make(chan string, 1)
	items := []pickerItem{
		{id: "first", title: "Layout fixes", detail: "Dec 19 · local"},
		{id: "second", title: "Parser changes", detail: "Dec 18 · cloud"},
	}
	m.Update(pickSessionMsg{items: items, reply: reply})
	typeText(m, "parser cloud")
	v := m.View().Content
	if strings.Contains(v, "Layout fixes") || !strings.Contains(v, "Parser changes") {
		t.Fatalf("filter result:\n%s", v)
	}
	press(m, "enter")
	if id := <-reply; id != "second" {
		t.Fatalf("selected id = %q", id)
	}
	m.Update(pickSessionMsg{items: items, reply: reply})
	press(m, "esc")
	if id := <-reply; id != "" || m.ed.value() != "draft" {
		t.Fatalf("cancelled picker returned %q and editor %q", id, m.ed.value())
	}
}

func TestProgressAndToolInspector(t *testing.T) {
	m, a := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 16})
	m.Update(progressMsg{label: "Retry 1", retryUntil: time.Now().Add(2 * time.Second)})
	if got := m.View().Content; !strings.Contains(got, "Retry 1 in") {
		t.Fatalf("retry countdown missing:\n%s", got)
	}
	entry := agent.NewToolActivity("edit", "test.go")
	m.Update(toolMsg(entry))
	if got := m.View().Content; !strings.Contains(got, "Running edit") {
		t.Fatalf("running tool missing:\n%s", got)
	}
	entry.State, entry.Output, entry.Diff = agent.ToolDone, "edited test.go", "- old\n+ new"
	m.Update(toolMsg(entry))
	m.Update(progressMsg{})
	press(m, "ctrl+o")
	press(m, "enter")
	if got := m.View().Content; !strings.Contains(got, "+ new") || !strings.Contains(got, "edited test.go") {
		t.Fatalf("tool details missing:\n%s", got)
	}
	press(m, "esc")
	press(m, "esc")
	m.Update(progressMsg{label: "Compacting context"})
	typeText(m, "draft")
	press(m, "enter")
	noEvent(t, a)
	press(m, "esc")
	if ev := nextEvent(t, a); ev.kind != evInterrupt || m.ed.value() != "draft" {
		t.Fatalf("interrupt lost draft or routed the wrong event: %+v", ev)
	}
}

func TestSelectQuotedPathAtCursor(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"design brief.md", "design notes.md"} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, a := newTestModel()
	m.ed.set("read @des this week")
	m.ed.pos = len([]rune("read @des"))
	press(m, "tab")
	press(m, "down")
	press(m, "enter")
	noEvent(t, a)
	if got := m.ed.value(); got != `read @"design notes.md" this week` {
		t.Fatalf("completion = %q", got)
	}
}

func TestShortViewportKeepsDraftAndPermissionVisible(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 12})
	m.Update(statusMsg{Permission: "Read-only", Model: "provider/a-model-name-that-is-very-long"})
	var input strings.Builder
	for i := 1; i <= 32; i++ {
		fmt.Fprintf(&input, "draft %02d\n", i)
	}
	m.Update(tea.PasteMsg{Content: input.String()})
	for range 15 {
		press(m, "up")
	}
	view := m.View()
	if len(strings.Split(view.Content, "\n")) > 12 || view.Cursor.Y >= 12 ||
		!strings.Contains(view.Content, "draft 18") || !strings.Contains(view.Content, "Read-only") {
		t.Fatalf("viewport lost its place or status:\n%s", view.Content)
	}
}

func TestRecoveredInputPreservesCurrentDraft(t *testing.T) {
	m, _ := newTestModel()
	m.ed.set("unfinished draft")
	m.ed.pos = 4
	m.Update(restoreInputMsg{"!literal shell example", "queued follow-up"})
	prefix := "/queue !literal shell example\n\nqueued follow-up\n\n"
	if m.ed.value() != prefix+"unfinished draft" || m.ed.pos != len([]rune(prefix))+4 {
		t.Fatalf("recovered editor = %q at %d", m.ed.value(), m.ed.pos)
	}
}

func TestViewShowsStatusPartialAndAsk(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 20})
	m.Update(statusMsg{Model: "gpt-x", Tokens: 1000})
	m.Update(partialMsg("streaming"))
	m.Update(busyMsg(func(string) {}))
	v := m.View().Content
	for _, want := range []string{"streaming", "Working", "gpt-x", "› "} {
		if !strings.Contains(v, want) {
			t.Fatalf("view missing %q:\n%s", want, v)
		}
	}
	m.Update(askMsg{request: permissions.Request{Tool: "bash", Arguments: []byte(`{}`)}, reply: make(chan string, 1)})
	v = m.View().Content
	if !strings.Contains(v, "Approve bash?") || !strings.Contains(v, "Allow once") {
		t.Fatalf("ask not shown:\n%s", v)
	}
	m.Update(quittingMsg{})
	if m.View().Content != "" {
		t.Fatal("view should be empty when quitting")
	}
}

func TestCompletionStickyScrollAndAtAutoTrigger(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("alpha.go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 16})
	var cmds []ui.Command
	for i := range 9 {
		cmds = append(cmds, ui.Command{Name: fmt.Sprintf("/cmd%d", i), Description: "desc"})
	}
	m.Update(commandsMsg(cmds))
	typeText(m, "/")
	// Moving down inside the initial 6-row window keeps offset at 0.
	press(m, "down")
	press(m, "down")
	_ = m.View()
	if m.matches.selected != 2 || m.matches.offset != 0 {
		t.Fatalf("sticky scroll jumped early: selected=%d offset=%d", m.matches.selected, m.matches.offset)
	}
	// Moving past the 6th item scrolls offset to 1.
	for range 4 {
		press(m, "down")
	}
	_ = m.View()
	if m.matches.selected != 6 || m.matches.offset != 1 {
		t.Fatalf("expected scroll advance: selected=%d offset=%d", m.matches.selected, m.matches.offset)
	}
	// Typing @al auto-opens file completion without Tab.
	m.ed.reset()
	typeText(m, "@al")
	if len(m.matches.choices) != 1 || m.matches.choices[0] != "@alpha.go" {
		t.Fatalf("expected @ auto-completion, got %q", m.matches.choices)
	}
}

func TestBorderColorAndShellTitle(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	m.Update(statusMsg{Permission: "Auto-approve", Model: "gpt-x", Thinking: "high"})
	if got := m.borderColor(); got != sgrThinkHigh {
		t.Fatalf("thinking high border = %q, want %q", got, sgrThinkHigh)
	}
	typeText(m, "!ls")
	if got := m.borderColor(); got != sgrBash {
		t.Fatalf("!shell border = %q, want %q", got, sgrBash)
	}
	if v := m.View().Content; !strings.Contains(v, "! shell") {
		t.Fatalf("expected shell title in top border:\n%s", v)
	}
}

func TestDetailViewVimKeys(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 8})
	var b strings.Builder
	for i := range 20 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	m.details = &detailPage{title: "Output", text: b.String()}
	press(m, "j")
	if m.details.offset != 1 {
		t.Fatalf("j offset = %d, want 1", m.details.offset)
	}
	press(m, "k")
	if m.details.offset != 0 {
		t.Fatalf("k offset = %d, want 0", m.details.offset)
	}
	press(m, "G")
	_ = m.View()
	if m.details.offset == 0 {
		t.Fatal("G did not scroll to bottom")
	}
	press(m, "g")
	if m.details.offset != 0 {
		t.Fatalf("g offset = %d, want 0", m.details.offset)
	}
	press(m, "q")
	if m.details != nil {
		t.Fatal("q did not close detail viewer")
	}
}

func TestApprovalFeedbackContinuationNotRepeatedPrompt(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 16, Height: 10})
	reply := make(chan string, 1)
	m.Update(askMsg{request: permissions.Request{Tool: "bash", Arguments: []byte(`{}`)}, reply: reply})
	press(m, "f")
	typeText(m, "first")
	press(m, "alt+enter")
	typeText(m, "second")
	view := m.View()
	if strings.Count(view.Content, "› ") != 1 {
		t.Fatalf("expected prompt once on feedback continuation lines:\n%s", view.Content)
	}
}

func TestParallelActiveToolsAndApprovalDiffStyling(t *testing.T) {
	m, _ := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 70, Height: 16})
	m.Update(busyMsg(func(string) {}))
	t1 := agent.ToolActivity{ID: 1, Name: "read", Target: "a.go", State: agent.ToolRunning}
	t2 := agent.ToolActivity{ID: 2, Name: "grep", Target: "foo", State: agent.ToolRunning}
	m.Update(toolMsg(t1))
	m.Update(toolMsg(t2))
	v := m.View().Content
	if !strings.Contains(v, "read a.go") || !strings.Contains(v, "grep foo") {
		t.Fatalf("expected both active tools shown:\n%s", v)
	}

	cm := newModel(m.a, true)
	if got := cm.styleApprovalDetails("- old"); !strings.Contains(got, "\x1b["+sgrRed+"m") {
		t.Fatalf("expected red diff approval line, got %q", got)
	}
	if got := cm.styleApprovalDetails(`  "command": "ls -la"`); !strings.Contains(got, "\x1b["+sgrBash+"m") {
		t.Fatalf("expected bash color for command value, got %q", got)
	}
}

func TestCursorSyncAndKeyHintsWidth(t *testing.T) {
	a, _ := newTestAdapter()
	m := newModel(a, true)
	m.Update(tea.WindowSizeMsg{Width: 76, Height: 24})
	m.Update(statusMsg{Permission: "Ask approval", Model: "test-model"})
	v1 := m.View()
	if v1.Cursor == nil || v1.Cursor.X != 2 || v1.Cursor.Y != 1 {
		t.Fatalf("unexpected startup cursor: %+v\n%s", v1.Cursor, v1.Content)
	}
	for _, line := range strings.Split(v1.Content, "\n") {
		if w := textWidth(line); w > 76 {
			t.Fatalf("line exceeded width 76 (%d): %q", w, line)
		}
	}
	// After Println, cursorSyncMsg forces Bubble Tea to re-apply view.Cursor.
	m.Update(cursorSyncMsg{})
	v2 := m.View()
	if v2.Content == v1.Content {
		t.Fatal("expected cursorSyncMsg to trigger a fresh view comparison")
	}
	if v2.Cursor == nil || v2.Cursor.X != 2 || v2.Cursor.Y != 1 {
		t.Fatalf("unexpected cursor after sync: %+v", v2.Cursor)
	}
}

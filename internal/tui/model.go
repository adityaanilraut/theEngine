package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

const defaultPrompt = "› "

// Messages from the adapter to the model.
type (
	partialMsg   string
	statusMsg    ui.Status
	busyMsg      func(string)
	promptMsg    string
	commandsMsg  []ui.Command
	quittingMsg  struct{}
	tickMsg      struct{}
	askCancelMsg struct{ reply chan string }
	askMsg       struct {
		request permissions.Request
		reply   chan string
	}
	queueMsg        struct{ steering, followUps []string }
	restoreInputMsg []string
	cursorSyncMsg   struct{}
)

// model draws the live region below the scrollback: the unfinished streamed
// line, the status line and the input editor or approval prompt.
type activeTool struct {
	entry   agent.ToolActivity
	started time.Time
	tail    []string
}

type model struct {
	a           *Adapter
	st          styler
	width       int
	height      int
	busy        func(string)
	ticking     bool
	started     time.Time
	frame       int
	status      ui.Status
	partial     partialMsg
	prompt      string
	ed          editor
	approval    approvalState
	asks        []askMsg // pending approvals, first is shown
	commands    []ui.Command
	matches     completion
	queue       queueMsg
	quitting    bool
	progress    progressMsg
	activeTools map[uint64]activeTool
	toolHistory []agent.ToolActivity
	reasoning   string
	picker      *picker
	details     *detailPage
	agents      agentPanel
	cursorSync  bool
}

func newModel(a *Adapter, color bool) *model {
	return &model{a: a, st: styler{color: color}, prompt: defaultPrompt}
}

func (m *model) Init() tea.Cmd { return nil }

func tick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

// emit hands an event to the adapter without blocking the event loop.
func (m *model) emit(ev event) bool {
	select {
	case m.a.events <- ev:
		return true
	default:
		return false
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.a.width.Store(int32(msg.Width))
	case partialMsg:
		m.partial = msg
	case statusMsg:
		m.status = ui.Status(msg)
	case promptMsg:
		m.prompt = string(msg)
	case commandsMsg:
		m.commands = msg
	case progressMsg:
		if !m.operating() {
			m.started = time.Time{}
		}
		m.progress = msg
		if m.operating() {
			return m, m.startSpinner()
		}
	case busyMsg:
		if !m.operating() {
			m.started = time.Time{}
		}
		m.busy = msg
		if m.operating() {
			return m, m.startSpinner()
		}
	case agentModeMsg:
		if msg.reset {
			if m.agents.inspecting {
				m.details = nil
			}
			m.agents = agentPanel{}
		}
		m.agents.canStop = msg.canStop
	case agentMsg:
		m.agents.update(msg)
		if msg.event.Kind == agent.RunStart && !m.ticking {
			m.ticking = true
			return m, tick()
		}
	case tickMsg:
		running, _, _ := m.agents.counts()
		if !m.operating() && running == 0 {
			m.ticking = false
			return m, nil
		}
		m.frame++
		return m, tick()
	case askMsg:
		m.asks = append(m.asks, msg)
		if len(m.asks) == 1 {
			m.approval = approvalState{}
			m.matches = completion{}
		}
	case askCancelMsg:
		for i, q := range m.asks {
			if q.reply == msg.reply {
				m.asks = append(m.asks[:i], m.asks[i+1:]...)
				if i == 0 {
					m.approval = approvalState{}
				}
				break
			}
		}
	case quittingMsg:
		m.quitting = true
	case cursorSyncMsg:
		m.cursorSync = !m.cursorSync
	case queueMsg:
		m.queue = msg
	case toolMsg:
		m.updateTool(agent.ToolActivity(msg))
	case toolHistoryMsg:
		m.toolHistory = msg
		m.activeTools = nil
	case reasoningMsg:
		m.reasoning = string(msg)
	case pickSessionMsg:
		m.picker = &picker{title: "Resume session", items: msg.items, reply: msg.reply}
		m.details = nil
	case inspectToolsMsg:
		m.details = nil
		m.openTools()
	case restoreInputMsg:
		m.restoreInput(msg)
	case tea.InterruptMsg: // SIGINT from outside the terminal
		m.emit(event{kind: evInterrupt})
	case tea.PasteMsg:
		switch {
		case len(m.asks) > 0 && (m.approval.feedback || m.asks[0].request.Question != ""):
			m.approval.editor.insert(msg.Content)
		case len(m.asks) > 0 || m.details != nil || m.agents.focused:
		case m.picker != nil:
			m.picker.query.insert(strings.ReplaceAll(msg.Content, "\n", " "))
			m.picker.selected, m.picker.offset = 0, 0
		default:
			m.ed.insert(msg.Content)
			m.refreshCompletions()
		}
	case tea.KeyPressMsg:
		return m, m.key(msg)
	}
	return m, nil
}

func (m *model) operating() bool {
	return m.busy != nil || m.progress.label != ""
}

func (m *model) startSpinner() tea.Cmd {
	if m.ticking && !m.started.IsZero() {
		return nil
	}
	m.started = time.Now()
	if m.ticking {
		return nil
	}
	m.ticking = true
	return tick()
}

func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	if len(m.asks) > 0 {
		m.approvalKey(msg)
		return nil
	}
	if m.details != nil {
		m.detailKey(msg)
		if m.details == nil {
			m.agents.inspecting = false
		}
		return nil
	}
	if m.picker != nil {
		m.pickerKey(msg)
		return nil
	}
	k := msg.String()
	if m.agents.focused {
		return m.agentKey(k)
	}
	if k == "ctrl+g" && len(m.agents.rows) > 0 {
		m.agents.focused = true
		m.agents.collapsed = false
		return nil
	}
	ed := &m.ed
	if len(m.matches.choices) > 0 {
		switch k {
		case "esc":
			m.matches = completion{}
			return nil
		case "tab", "enter":
			m.applyCompletion()
			return nil
		case "up", "ctrl+p":
			m.matches.selected = max(0, m.matches.selected-1)
			return nil
		case "down", "ctrl+n":
			m.matches.selected = min(len(m.matches.choices)-1, m.matches.selected+1)
			return nil
		}
	}
	m.matches = completion{}

	switch k {
	case "ctrl+o":
		m.openTools()
	case "ctrl+t":
		text := m.reasoning
		if text == "" {
			text = "No thinking to show yet"
		}
		m.details = &detailPage{title: "Latest thinking", text: text}
	case "ctrl+c":
		if !m.operating() && !ed.empty() {
			ed.reset()
			return nil
		}
		m.emit(event{kind: evInterrupt}) // the adapter quits when nothing is running
	case "esc":
		if m.operating() {
			m.emit(event{kind: evInterrupt})
		} else {
			ed.reset()
		}
	case "ctrl+d":
		if !m.operating() && ed.empty() {
			m.quitting = true
			return tea.Quit
		}
		ed.deleteForward()
	case "enter":
		line := ed.value()
		if strings.TrimSpace(line) == "" || (m.operating() && m.busy == nil) {
			return nil
		}
		// Carry the run's handler with the submission so dispatch after
		// cancellation cannot turn it into an idle prompt for the next run.
		if m.emit(event{kind: evSubmit, text: line, handler: m.busy}) {
			ed.take()
		}
	case "alt+enter", "ctrl+j", "shift+enter":
		ed.insert("\n")
	case "tab":
		m.matches = complete(ed.value(), len(string(ed.buf[:ed.pos])), m.commandNames())
		if len(m.matches.choices) == 1 {
			m.applyCompletion()
		}
	case "up", "ctrl+p":
		if !ed.moveRow(-1, textWidth(m.editorPrompt()), m.w()) {
			ed.histPrev()
		}
	case "down", "ctrl+n":
		if !ed.moveRow(1, textWidth(m.editorPrompt()), m.w()) {
			ed.histNext()
		}
	case "ctrl+l":
		return tea.ClearScreen
	default:
		ed.editKey(msg)
		m.refreshCompletions()
	}
	return nil
}

func (m *model) commandNames() []string {
	names := make([]string, 0, len(m.commands))
	for _, command := range m.commands {
		names = append(names, command.Name)
	}
	return names
}

func (m *model) refreshCompletions() {
	m.matches = completion{}
	value := m.ed.value()
	if m.operating() {
		return
	}
	if strings.HasPrefix(value, "/") && m.ed.pos == len(m.ed.buf) &&
		strings.IndexFunc(value, unicode.IsSpace) < 0 {
		for _, command := range m.commands {
			if command.Name == value {
				return
			}
		}
		m.matches = complete(value, len(value), m.commandNames())
		return
	}
	// Auto-open @path completion once at least one character follows @.
	cursor := len(string(m.ed.buf[:m.ed.pos]))
	m.matches = fileCompletion(value, cursor, 1)
}

func (ed *editor) editKey(msg tea.KeyPressMsg) {
	switch msg.String() {
	case "left", "ctrl+b":
		ed.left()
	case "right", "ctrl+f":
		ed.right()
	case "home", "ctrl+a":
		ed.home()
	case "end", "ctrl+e":
		ed.end()
	case "alt+left", "ctrl+left", "alt+b":
		ed.wordLeft()
	case "alt+right", "ctrl+right", "alt+f":
		ed.wordRight()
	case "backspace", "ctrl+h":
		ed.backspace()
	case "delete":
		ed.deleteForward()
	case "ctrl+w", "alt+backspace":
		ed.killWord()
	case "alt+d":
		ed.killWordForward()
	case "ctrl+u":
		ed.killToStart()
	case "ctrl+k":
		ed.killToEnd()
	case "ctrl+z", "ctrl+_":
		ed.undoEdit()
	default:
		if msg.Text != "" && msg.Mod&(tea.ModCtrl|tea.ModAlt) == 0 {
			ed.insert(msg.Text)
		}
	}
}

func (m *model) applyCompletion() {
	match := m.matches
	replacement := match.choices[match.selected]
	input := m.ed.value()
	suffix := input[match.end:]
	if strings.HasPrefix(suffix, " ") {
		replacement = strings.TrimSuffix(replacement, " ")
	}
	prefix := input[:match.start] + replacement
	m.ed.set(prefix + suffix)
	m.ed.pos = len([]rune(prefix))
	m.matches = completion{}
}

func (m *model) restoreInput(lines []string) {
	if len(lines) == 0 {
		return
	}
	prefix := strings.Join(lines, "\n\n")
	if strings.HasPrefix(prefix, "/") || strings.HasPrefix(prefix, "!") {
		// Recover the text as a prompt even when it starts with a command.
		prefix = "/queue " + prefix
	}
	if m.ed.empty() {
		m.ed.set(prefix)
	} else {
		prefix += "\n\n"
		pos := m.ed.pos
		m.ed.set(prefix + m.ed.value())
		m.ed.pos = pos + len([]rune(prefix))
	}
	m.ed.hIdx, m.ed.draft = len(m.ed.history), ""
	m.matches = completion{}
}

func (m *model) editorPrompt() string {
	if textWidth(m.prompt) < m.w() {
		return m.prompt
	}
	return ""
}

func (m *model) w() int {
	if m.width > 0 {
		return m.width
	}
	return 80
}

func (m *model) h() int {
	if m.height > 0 {
		return m.height
	}
	return 24
}

func (m *model) thinkingColor(effort string) string {
	switch strings.ToLower(effort) {
	case "xhigh", "max":
		return sgrThinkMax
	case "high":
		return sgrThinkHigh
	case "medium":
		return sgrThinkMed
	case "low", "minimal":
		return sgrThinkLow
	default:
		return ""
	}
}

func (m *model) borderColor() string {
	trimmed := strings.TrimSpace(m.ed.value())
	switch {
	case strings.HasPrefix(trimmed, "!!"):
		return sgrMuted
	case strings.HasPrefix(trimmed, "!"):
		return sgrBash
	case m.operating() && m.busy != nil:
		return sgrSteer
	}
	if c := m.thinkingColor(m.status.Thinking); c != "" {
		return c
	}
	return sgrBorder
}

func (m *model) renderStatus(width int) string {
	st := m.status
	var parts []string
	add := func(text, color string) {
		if text == "" {
			return
		}
		if m.st.color && color != "" {
			text = m.st.paint(color, text)
		}
		parts = append(parts, text)
	}
	if st.Plan {
		add("Plan", sgrBold)
	}
	permColor := sgrMuted
	switch st.Permission {
	case "Auto-approve":
		permColor = sgrYellow
	case "Ask approval":
		permColor = sgrCyan
	case "Read-only":
		permColor = sgrGreen
	}
	add(st.Permission, permColor)
	add(st.Model, sgrBold)
	if st.ContextSize > 0 {
		pct := min(100, (st.Tokens*100)/st.ContextSize)
		tokColor := sgrMuted
		if pct >= 85 {
			tokColor = sgrRed
		} else if pct >= 70 {
			tokColor = sgrYellow
		}
		add(fmt.Sprintf("~%dk/%dk (%d%%)", st.Tokens/1000, st.ContextSize/1000, pct), tokColor)
	} else {
		add(fmt.Sprintf("~%dk tokens", st.Tokens/1000), sgrMuted)
	}
	if st.PromptTok > 0 || st.CompTok > 0 {
		usage := fmt.Sprintf("↑%s ↓%s", textutil.FormatTokens(st.PromptTok), textutil.FormatTokens(st.CompTok))
		if st.CachedTok > 0 {
			usage += fmt.Sprintf(" CH%d%%", min(100, (st.CachedTok*100)/max(1, st.PromptTok)))
		}
		add(usage, sgrMuted)
	}
	if st.Thinking != "" {
		add("thinking "+st.Thinking, m.thinkingColor(st.Thinking))
	}
	sep := " · "
	if m.st.color {
		sep = m.st.paint(sgrBorderMuted, sep)
	}
	return truncate(strings.Join(parts, sep), width)
}

func (m *model) renderCompletionRow(choice string, selected bool, width int) string {
	marker := "  "
	if selected {
		marker = "› "
	}
	raw := strings.TrimSpace(choice)
	var cmd *ui.Command
	for i := range m.commands {
		if m.commands[i].Name == raw {
			cmd = &m.commands[i]
			break
		}
	}
	if !m.st.color {
		label := raw
		if cmd != nil {
			label = strings.TrimSpace(raw+" "+cmd.Arguments) + "  " + terminalText(cmd.Description)
		}
		return truncate(marker+label, width)
	}
	if cmd == nil {
		line := truncate(marker+raw, width)
		if selected {
			return m.st.highlightRow(line, width)
		}
		return line
	}
	name := raw
	args := ""
	if cmd.Arguments != "" {
		args = " " + cmd.Arguments
	}
	desc := ""
	if cmd.Description != "" {
		desc = "  " + terminalText(cmd.Description)
	}
	plain := marker + name + args + desc
	if textWidth(plain) > width {
		line := truncate(plain, width)
		if selected {
			return m.st.highlightRow(line, width)
		}
		return m.st.paint(sgrBold, truncate(marker+name+args, width))
	}
	if selected {
		return m.st.highlightRow(plain, width)
	}
	return marker + m.st.paint(sgrBold, name) + m.st.paint(sgrDim, args) + m.st.paint(sgrMuted, desc)
}

func (m *model) View() tea.View {
	if m.quitting {
		return tea.NewView("")
	}
	if len(m.asks) > 0 {
		return m.approvalView()
	}
	if m.details != nil {
		if m.agents.inspecting {
			r := m.agents.rows[m.agents.selected]
			m.details.text = r.transcript
			if r.draft != "" {
				m.details.text += "\n\nAssistant\n" + r.draft
			}
		}
		return m.detailView()
	}
	if m.picker != nil {
		return m.pickerView()
	}
	if m.agents.focused {
		return m.agentView()
	}
	width, height := m.w(), m.h()
	var rows []string

	if m.partial != "" {
		rows = append(rows, wrapWords(string(m.partial), width)...)
	}

	var activity []string
	topTitle := ""
	topTitleColor := sgrCyan
	trimmed := strings.TrimSpace(m.ed.value())
	if m.operating() {
		frame := spinnerFrames[m.frame%len(spinnerFrames)]
		elapsed := time.Since(m.started).Seconds()
		label := m.progress.label
		if label == "" {
			label = "Working"
		}
		if !m.progress.retryUntil.IsZero() {
			if wait := time.Until(m.progress.retryUntil); wait > 0 {
				label += fmt.Sprintf(" in %.1fs", wait.Seconds())
			} else {
				label += " · waiting for model"
			}
		}
		var ids []uint64
		for id := range m.activeTools {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		var latest activeTool
		if len(ids) > 0 {
			latest = m.activeTools[ids[len(ids)-1]]
			label = "Running " + terminalText(latest.entry.Name)
			if len(ids) > 1 {
				label += fmt.Sprintf(" +%d", len(ids)-1)
			}
		}
		info := fmt.Sprintf("%s %s · %.1fs · Esc stop", frame, label, elapsed)
		if m.busy != nil {
			info += " · Enter steer · /queue follow-up"
			topTitleColor = sgrSteer
		}
		topTitle = info
		if len(ids) == 1 {
			if len(latest.tail) > 1 && (latest.entry.Name == "bash" || latest.entry.Name == "shell") {
				for _, line := range latest.tail {
					activity = append(activity, m.st.paint(sgrMuted, truncate("  │ "+textutil.OneLine(terminalText(line), width), width)))
				}
			} else if latest.entry.Update != "" {
				activity = append(activity, m.st.paint(sgrMuted, truncate("  "+textutil.OneLine(terminalText(latest.entry.Update), width), width)))
			} else if latest.entry.Target != "" {
				activity = append(activity, m.st.paint(sgrMuted, truncate("  "+textutil.OneLine(terminalText(latest.entry.Target), width), width)))
			}
		} else if len(ids) > 1 {
			const maxShown = 3
			start := max(0, len(ids)-maxShown)
			for _, id := range ids[start:] {
				at := m.activeTools[id]
				dur := ""
				if !at.started.IsZero() {
					dur = fmt.Sprintf(" · %.1fs", time.Since(at.started).Seconds())
				}
				detail := textutil.OneLine(terminalText(at.entry.Update), width)
				if detail == "" {
					detail = textutil.OneLine(terminalText(at.entry.Target), width)
				}
				line := "  " + terminalText(at.entry.Name)
				if detail != "" {
					line += " " + detail
				}
				activity = append(activity, m.st.paint(sgrMuted, truncate(line+dur, width)))
			}
			if start > 0 {
				activity = append(activity, m.st.paint(sgrDim, truncate(fmt.Sprintf("  … +%d more running", start), width)))
			}
		}
		for _, pending := range []struct {
			icon  string
			label string
			color string
			lines []string
		}{
			{"↳", "Steering", sgrSteer, m.queue.steering},
			{"↪", "Follow-up", sgrCyan, m.queue.followUps},
		} {
			if n := len(pending.lines); n > 0 {
				prefix := fmt.Sprintf("  %s %s (%d)  ", pending.icon, pending.label, n)
				line := truncate(prefix+textutil.OneLine(pending.lines[0], width), width)
				activity = append(activity, m.st.paint(pending.color, line))
			}
		}
	} else {
		if strings.HasPrefix(trimmed, "!!") {
			topTitle, topTitleColor = "!! shell (no context)", sgrMuted
		} else if strings.HasPrefix(trimmed, "!") {
			topTitle, topTitleColor = "! shell", sgrBash
		}
	}

	prompt := m.editorPrompt()
	pw := textWidth(prompt)
	edRows, cx, cy, start, total := m.ed.render(pw, width, max(1, height/3))
	framed := height >= 6
	borderColor := m.borderColor()
	var topBorder, botBorder string
	if framed {
		upHint := ""
		if start > 0 {
			upHint = fmt.Sprintf("↑ %d more", start)
		}
		topBorder = m.st.titledRule(topTitle, upHint, borderColor, topTitleColor, width)
		downHint := ""
		if rem := total - (start + len(edRows)); rem > 0 {
			downHint = fmt.Sprintf("↓ %d more", rem)
		}
		botBorder = m.st.titledRule("", downHint, borderColor, borderColor, width)
	} else if m.operating() {
		activity = append([]string{m.st.paint(topTitleColor, truncate(topTitle, width))}, activity...)
	}

	var footer []string
	if len(m.agents.rows) > 0 {
		running, failed, blocked := m.agents.counts()
		summary := fmt.Sprintf("Ctrl+G Agents · %d running · %d finished", running, len(m.agents.rows)-running)
		color := sgrCyan
		if failed > 0 {
			summary += fmt.Sprintf(" · %d failed", failed)
			color = sgrRed
		} else if blocked > 0 {
			summary += fmt.Sprintf(" · %d blocked", blocked)
			color = sgrYellow
		}
		footer = append(footer, m.st.paint(color, truncate(summary, width)))
	}
	if m.status != (ui.Status{}) {
		footer = append(footer, m.renderStatus(width))
	}
	if total > len(edRows) {
		footer = append(footer, m.st.paint(sgrMuted, truncate(fmt.Sprintf("Draft lines %d–%d of %d", start+1, start+len(edRows), total), width)))
	} else if !m.operating() && m.ed.empty() && len(m.matches.choices) == 0 {
		hints := [][2]string{{"/", "commands"}, {"Ctrl+O", "output"}}
		if m.st.color && width >= 78 {
			hints = append(hints, [2]string{"Ctrl+T", "thinking"}, [2]string{"Alt+Enter", "newline"}, [2]string{"↑↓", "history"})
		} else if !m.st.color && width >= 65 {
			hints = append(hints, [2]string{"Alt+Enter", "newline"}, [2]string{"↑↓", "history"})
		}
		footer = append(footer, m.st.keyHints(width, "", hints...))
	}

	borderRows := 0
	if framed {
		borderRows = 2
	}
	footer = footer[:min(len(footer), max(0, height-len(edRows)-borderRows))]
	room := max(0, height-len(edRows)-len(footer)-borderRows)
	activity = activity[:min(len(activity), room)]
	room -= len(activity)
	count := min(6, len(m.matches.choices), room)
	room -= count
	showMore := count > 0 && len(m.matches.choices) > count && room > 0
	if showMore {
		room--
	}
	rows = rows[max(0, len(rows)-room):]
	rows = append(rows, activity...)
	if count > 0 {
		m.matches.offset = clampScroll(m.matches.offset, m.matches.selected, count, len(m.matches.choices))
		first := m.matches.offset
		for i, choice := range m.matches.choices[first : first+count] {
			rows = append(rows, m.renderCompletionRow(choice, first+i == m.matches.selected, width))
		}
		if showMore {
			more := fmt.Sprintf("  ↑↓ (%d/%d)", m.matches.selected+1, len(m.matches.choices))
			rows = append(rows, m.st.paint(sgrMuted, truncate(more, width)))
		}
	}
	if framed {
		rows = append(rows, topBorder)
	}
	top := len(rows)
	pad := strings.Repeat(" ", pw)
	promptColor := sgrPrompt
	if m.operating() && m.busy != nil {
		promptColor = sgrSteer
	} else if strings.HasPrefix(trimmed, "!") && !strings.HasPrefix(trimmed, "!!") {
		promptColor = sgrBash
	}
	for i, r := range edRows {
		if i == 0 && start == 0 {
			rows = append(rows, m.st.paint(promptColor, prompt)+r)
		} else {
			rows = append(rows, pad+r)
		}
	}
	if framed {
		rows = append(rows, botBorder)
	}
	rows = append(rows, footer...)

	content := strings.Join(rows, "\n")
	if m.cursorSync {
		content += "\x1b[0m"
	}
	v := tea.NewView(content)
	v.Cursor = tea.NewCursor(cx, top+cy)
	return v
}

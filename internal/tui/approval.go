package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/textutil"
)

type approvalState struct {
	choice   string
	feedback bool
	editor   editor
	scroll   int
	width    int
	details  []string
	raw      bool
	command  string
}

func (m *model) answer(answer string) {
	q := m.asks[0]
	m.asks = m.asks[1:]
	m.approval = approvalState{}
	q.reply <- answer
}

func (m *model) approvalKey(msg tea.KeyPressMsg) {
	a := &m.approval
	key := msg.String()
	if m.asks[0].request.Question != "" && key != "ctrl+c" {
		switch key {
		case "esc":
			m.answer("")
		case "enter":
			m.answer(strings.TrimSpace(a.editor.value()))
		case "pgup", "up":
			a.scroll = max(0, a.scroll-1)
		case "pgdown", "down":
			a.scroll++
		default:
			a.editor.editKey(msg)
		}
		return
	}
	if key == "ctrl+c" {
		m.emit(event{kind: evInterrupt})
		return
	}
	if a.feedback {
		switch key {
		case "esc":
			a.feedback = false
		case "enter":
			if text := strings.TrimSpace(a.editor.value()); text != "" {
				m.answer("feedback: " + text)
			}
		case "alt+enter", "ctrl+j", "shift+enter":
			a.editor.insert("\n")
		case "up", "ctrl+p":
			a.editor.moveRow(-1, min(2, m.w()-1), m.w())
		case "down", "ctrl+n":
			a.editor.moveRow(1, min(2, m.w()-1), m.w())
		default:
			a.editor.editKey(msg)
		}
		return
	}
	switch key {
	case "esc":
		m.answer("n")
	case "d":
		if m.asks[0].request.Tool == "bash" {
			a.raw = !a.raw
			a.width, a.scroll = 0, 0
		}
	case "y", "n", "a":
		a.choice = key
	case "f":
		a.choice, a.feedback = "", true
	case "enter":
		if a.choice != "" {
			m.answer(a.choice)
		}
	case "up", "down", "pgup", "pgdown", "home", "end":
		a.scroll = min(max(a.scroll, 0), max(len(a.details)-1, 0))
		switch key {
		case "up":
			a.scroll--
		case "down":
			a.scroll++
		case "pgup":
			a.scroll -= max(1, m.h()-5)
		case "pgdown":
			a.scroll += max(1, m.h()-5)
		case "home":
			a.scroll = 0
		case "end":
			a.scroll = len(a.details)
		}
	default:
		if msg.Text != "" {
			a.choice = ""
		}
	}
}

func (m *model) styleApprovalDetails(line string) string {
	if !m.st.color {
		return line
	}
	trimmed := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(trimmed, "$ "):
		return m.st.paint(sgrBash, line)
	case strings.HasPrefix(trimmed, "Modify "), strings.HasPrefix(trimmed, "Edit "), strings.HasPrefix(trimmed, "Create "),
		strings.HasPrefix(trimmed, "+ "), strings.HasPrefix(trimmed, "- "),
		strings.HasPrefix(trimmed, "@@"), strings.HasPrefix(trimmed, "... (+"):
		return m.st.paintDiffLine(line)
	case trimmed == "{" || trimmed == "}" || trimmed == "[" || trimmed == "]" || trimmed == "}," || trimmed == "],":
		return m.st.paint(sgrMuted, line)
	case strings.HasPrefix(trimmed, `"`):
		if idx := strings.Index(line, `":`); idx >= 0 {
			key := line[:idx+1]
			val := line[idx+2:]
			if strings.TrimSpace(key) == `"command"` {
				val = m.st.paint(sgrBash, val)
			}
			return m.st.paint(sgrBold, key) + m.st.paint(sgrMuted, ":") + val
		}
	}
	return line
}

func (m *model) approvalActions(width int, choiceKey string) []string {
	compact := width < 34
	labels := [4][3]string{
		{"y", "Allow once", sgrGreen},
		{"n", "Deny", sgrRed},
		{"a", "Allow until exit", sgrYellow},
		{"f", "Feedback", sgrCyan},
	}
	scope := textutil.OneLine(m.asks[0].request.ApprovalScope(), width)
	if textWidth(scope)+36 <= width && choiceKey != "a" {
		labels[2][1] = "Allow " + scope + " until exit"
	}
	if compact {
		labels[0][1], labels[1][1], labels[2][1], labels[3][1] = "once", "deny", "until exit", "feedback"
	}
	btn := func(b [3]string) string {
		key, label, color := b[0], b[1], b[2]
		plain := "[" + key + "] " + label
		if compact {
			plain = key + " " + label
		}
		if !m.st.color {
			return plain
		}
		if choiceKey == key {
			return m.st.paint(sgrSelectBg, plain)
		}
		if compact {
			return m.st.paint(color, key) + " " + label
		}
		return m.st.paint(color, "["+key+"]") + " " + label
	}
	sep := " · "
	if m.st.color {
		sep = m.st.paint(sgrBorderMuted, sep)
	}
	return []string{
		btn(labels[0]) + sep + btn(labels[1]),
		btn(labels[2]) + sep + btn(labels[3]),
	}
}

func (m *model) approvalView() tea.View {
	a := &m.approval
	width, height := m.w(), m.h()
	if question := m.asks[0].request.Question; question != "" {
		lines := wrapWords(terminalText(question), width)
		editor, x, y, _, _ := a.editor.render(2, width, max(1, height/3))
		count := max(1, height-len(editor)-1)
		a.scroll = min(a.scroll, max(0, len(lines)-count))
		rows := slices.Clone(lines[a.scroll:min(len(lines), a.scroll+count)])
		top := len(rows)
		for i, line := range editor {
			prefix := "  "
			if i == 0 {
				prefix = "› "
			}
			rows = append(rows, prefix+line)
		}
		if len(rows) < height {
			rows = append(rows, truncate("Enter answer · Esc skip · ↑↓ scroll", width))
		}
		v := tea.NewView(strings.Join(rows, "\n"))
		v.Cursor = tea.NewCursor(x, top+y)
		return v
	}
	tool := textutil.OneLine(m.asks[0].request.Tool, width)
	heading := "Approve " + tool + "?"
	title := m.st.paint(sgrYellow, truncate(heading, width))
	if height >= 5 {
		title = m.st.titledRule(heading, "", sgrYellow, sgrYellow, width)
	}
	if a.feedback {
		prompt := "› "
		if width <= 2 {
			prompt = ""
		}
		pw := textWidth(prompt)
		pad := strings.Repeat(" ", pw)
		chrome := 0
		if height >= 5 {
			chrome = 2
		}
		edit, x, y, start, _ := a.editor.render(pw, width, max(1, height-2-chrome))
		var rows []string
		if height >= 5 {
			rows = append(rows, m.st.titledRule("Deny with feedback", "", sgrYellow, sgrYellow, width))
		} else if height > len(edit) {
			rows = append(rows, m.st.paint(sgrYellow, truncate("Deny with feedback", width)))
		}
		top := len(rows)
		for i, row := range edit {
			if i == 0 && start == 0 {
				rows = append(rows, m.st.paint(sgrPrompt, prompt)+row)
			} else {
				rows = append(rows, pad+row)
			}
		}
		if height >= 5 && len(rows) < height-1 {
			rows = append(rows, m.st.rule(width, sgrYellow))
		}
		if len(rows) < height {
			rows = append(rows, m.st.keyHints(width, "", [2]string{"Enter", "send"}, [2]string{"Esc", "back"}))
		}
		v := tea.NewView(strings.Join(rows, "\n"))
		v.Cursor = tea.NewCursor(x, y+top)
		return v
	}

	request := m.asks[0].request
	if a.width != width {
		a.width = width
		a.command = request.CommandPreview()
		if a.command != "" && !a.raw {
			a.details = wrap(terminalText(a.command), width)
		} else {
			a.details = wrap(terminalText(request.Details()), width)
		}
	}
	actions := m.approvalActions(width, a.choice)
	choice := "Esc deny"
	if a.command != "" {
		if a.raw {
			choice += " · d command"
		} else {
			choice += " · d full arguments"
		}
	}
	choiceColor := sgrMuted
	switch a.choice {
	case "y":
		choice, choiceColor = "Enter to allow once", sgrGreen
	case "n":
		choice, choiceColor = "Enter to deny", sgrRed
	case "a":
		choice, choiceColor = "Enter allows "+terminalText(request.ApprovalScope())+" until exit", sgrYellow
	}
	controls := actions
	for _, line := range wrapWords(choice, width) {
		controls = append(controls, m.st.paint(choiceColor, line))
	}
	if height <= 3 || height < len(controls)+2 {
		if a.choice == "" {
			choice = "y/n/a/f · ↑↓ inspect · Esc deny"
		}
		controls = []string{m.st.paint(choiceColor, truncate(choice, width))}
	} else {
		for i := range controls {
			controls[i] = truncate(controls[i], width)
		}
	}
	if height == 1 {
		return tea.NewView(controls[len(controls)-1])
	}
	rows := []string{title}
	if height == 2 {
		rows = nil
	}
	bottomRule := 0
	if height >= 7 {
		bottomRule = 1
	}
	budget := max(0, height-len(rows)-len(controls)-bottomRule)
	if budget > 0 && len(a.details) > budget {
		budget = max(1, budget-1)
		a.scroll = min(max(0, a.scroll), len(a.details)-budget)
		last := a.scroll + budget
		if height > len(rows)+len(controls)+bottomRule+budget {
			rows = append(rows, m.st.paint(sgrMuted, truncate(fmt.Sprintf("Lines %d–%d of %d · ↑↓ scroll", a.scroll+1, last, len(a.details)), width)))
		}
		for _, line := range a.details[a.scroll:last] {
			rows = append(rows, m.styleApprovalDetails(line))
		}
	} else if budget > 0 {
		a.scroll = 0
		for _, line := range a.details {
			rows = append(rows, m.styleApprovalDetails(line))
		}
	}
	if bottomRule > 0 && len(rows) < height-len(controls) {
		rows = append(rows, m.st.rule(width, sgrBorder))
	}
	rows = append(rows, controls[:min(len(controls), height-len(rows))]...)
	return tea.NewView(strings.Join(rows, "\n"))
}

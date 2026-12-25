package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

// A setup field owns its editor. In particular, secret input never goes
// through evSubmit, the prompt history, completion or the busy handler.
type fieldMsg struct {
	title  string
	secret bool
	reply  chan string
}
type setupField struct {
	fieldMsg
	ed editor
}

func (a *Adapter) ReadField(title string, secret bool) (string, bool) {
	reply := make(chan string, 1)
	a.send(fieldMsg{title, secret, reply})
	select {
	case value, ok := <-reply:
		return value, ok
	case <-a.done:
		return "", false
	}
}

func (m *model) fieldKey(msg tea.KeyPressMsg) {
	f := m.field
	switch msg.String() {
	case "enter":
		f.reply <- strings.TrimSpace(f.ed.value())
	case "esc", "ctrl+c", "ctrl+d":
		close(f.reply)
	default:
		f.ed.editKey(msg)
		return
	}
	m.field = nil
}

func (m *model) fieldView() tea.View {
	f := m.field
	ed := f.ed
	if f.secret {
		ed.buf = []rune(strings.Repeat("•", len(ed.buf)))
	}
	w := m.w()
	prompt := "› "
	input, x, _, _, _ := ed.render(textWidth(prompt), w, 1)
	rows := []string{m.st.paint(sgrBold, truncate(terminalText(f.title), w)), m.st.paint(sgrPrompt, prompt) + input[0]}
	if m.h() > 2 {
		rows = append(rows, m.st.paint(sgrMuted, truncate("Enter continue · Esc cancel", w)))
	}
	v := tea.NewView(strings.Join(rows, "\n"))
	v.Cursor = tea.NewCursor(x, 1)
	return v
}

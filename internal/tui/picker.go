package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

type pickerItem struct {
	id, title, detail string
	tool              *agent.ToolActivity
}

type picker struct {
	title    string
	items    []pickerItem
	reply    chan string // present for the session picker
	query    editor
	selected int
	offset   int
}

func (p *picker) results() []pickerItem {
	fields := strings.Fields(strings.ToLower(p.query.value()))
	if len(fields) == 0 {
		return p.items
	}
	var matches []pickerItem
	for _, item := range p.items {
		search := strings.ToLower(item.title + " " + item.detail + " " + item.id)
		matchesAll := true
		for _, field := range fields {
			if !strings.Contains(search, field) {
				matchesAll = false
				break
			}
		}
		if matchesAll {
			matches = append(matches, item)
		}
	}
	return matches
}

func (m *model) openTools() {
	p := &picker{title: "Tool output"}
	for _, entry := range slices.Backward(m.toolHistory) {
		meta := string(entry.State)
		if entry.Duration > 0 {
			meta += fmt.Sprintf(" · %.2fs", entry.Duration.Seconds())
		}
		p.items = append(p.items, pickerItem{id: strconv.FormatUint(entry.ID, 10), title: toolTitle(entry), detail: meta, tool: &entry})
	}
	m.picker = p
}

func (m *model) closePicker() {
	if m.picker.reply != nil {
		m.picker.reply <- ""
	}
	m.picker = nil
}

func (m *model) pickerKey(msg tea.KeyPressMsg) {
	p := m.picker
	key := msg.String()
	switch key {
	case "esc", "ctrl+c":
		m.closePicker()
	case "up", "ctrl+p":
		p.selected = max(0, p.selected-1)
	case "down", "ctrl+n":
		p.selected = min(p.selected+1, max(0, len(p.results())-1))
	case "pgup":
		p.selected = max(0, p.selected-m.pickerPageSize())
	case "pgdown":
		p.selected = min(p.selected+m.pickerPageSize(), max(0, len(p.results())-1))
	case "enter":
		items := p.results()
		if len(items) == 0 {
			return
		}
		item := items[p.selected]
		if p.reply != nil {
			p.reply <- item.id
			m.picker = nil
		} else if item.tool != nil {
			m.details = &detailPage{title: "Tool output", text: toolDetails(*item.tool), diff: item.tool.Diff != ""}
		}
	default:
		before := p.query.value()
		p.query.editKey(msg)
		if p.query.value() != before {
			p.selected, p.offset = 0, 0
		}
	}
}

func (m *model) pickerPageSize() int {
	chrome := 3
	if m.h() >= 6 {
		chrome = 4
	}
	rows := max(1, m.h()-chrome)
	if m.w() < 72 {
		rows /= 2
	}
	return max(1, min(9, rows))
}

func (m *model) detailColor(detail string) string {
	lower := strings.ToLower(detail)
	switch {
	case strings.HasPrefix(lower, "failed"), strings.HasPrefix(lower, "denied"):
		return sgrRed
	case strings.HasPrefix(lower, "cancelled"), strings.HasPrefix(lower, "saved"):
		return sgrYellow
	case strings.HasPrefix(lower, "done"):
		return sgrGreen
	default:
		return sgrMuted
	}
}

func (m *model) pickerView() tea.View {
	p := m.picker
	width, height := m.w(), m.h()
	prompt := "Search › "
	if width < 18 {
		prompt = "› "
	}
	if width < 3 {
		prompt = ""
	}
	input, x, _, _, _ := p.query.render(textWidth(prompt), width, 1)
	if height < 3 {
		v := tea.NewView(prompt + input[0])
		v.Cursor = tea.NewCursor(x, 0)
		return v
	}
	items := p.results()
	framed := height >= 6
	titleRight := ""
	if len(items) > 0 {
		titleRight = fmt.Sprintf("%d/%d", p.selected+1, len(items))
	}
	header := m.st.paint(sgrBold, truncate(p.title, width))
	if framed {
		header = m.st.titledRule(p.title, titleRight, sgrBorder, sgrBold, width)
	}
	rows := []string{header, m.st.paint(sgrPrompt, prompt) + input[0]}
	pageSize := m.pickerPageSize()
	if len(items) == 0 {
		empty := "No matches"
		if len(p.items) == 0 {
			empty = "No tool results yet"
		}
		rows = append(rows, m.st.paint(sgrMuted, truncate(empty, width)))
	} else {
		p.offset = clampScroll(p.offset, p.selected, pageSize, len(items))
		end := min(len(items), p.offset+pageSize)
		for i, item := range items[p.offset:end] {
			selected := p.offset+i == p.selected
			marker := "  "
			if selected {
				marker = "› "
			}
			title := textutil.OneLine(terminalText(item.title), 250)
			detail := textutil.OneLine(terminalText(item.detail), 250)
			if width < 72 {
				tLine := truncate(marker+title, width)
				dLine := truncate("    "+detail, width)
				if m.st.color && selected {
					tLine = m.st.highlightRow(tLine, width)
				} else {
					tLine = m.st.paint(sgrBold, tLine)
				}
				rows = append(rows, tLine)
				if len(rows) < height-1 {
					rows = append(rows, m.st.paint(m.detailColor(detail), dLine))
				}
			} else {
				detail = truncate(detail, width/2-2)
				padding := max(2, width-textWidth(detail)-2)
				title = truncate(marker+title, padding)
				gap := strings.Repeat(" ", padding-textWidth(title)+2)
				if m.st.color && selected {
					rows = append(rows, m.st.highlightRow(title+gap+detail, width))
				} else {
					rows = append(rows, title+gap+m.st.paint(m.detailColor(detail), detail))
				}
			}
		}
	}
	if framed && len(rows) < height-1 {
		rows = append(rows, m.st.rule(width, sgrBorder))
	}
	if len(rows) < height {
		prefix := ""
		if len(items) > pageSize {
			last := min(len(items), p.offset+pageSize)
			prefix = fmt.Sprintf("%d–%d/%d", p.offset+1, last, len(items))
		}
		rows = append(rows, m.st.keyHints(width, prefix,
			[2]string{"↑↓", "move"},
			[2]string{"Enter", "open"},
			[2]string{"Esc", "back"},
		))
	}
	v := tea.NewView(strings.Join(rows, "\n"))
	v.Cursor = tea.NewCursor(x, 1)
	return v
}

type detailPage struct {
	title, text string
	diff        bool
	markdown    bool
	offset      int
}

func (m *model) detailKey(msg tea.KeyPressMsg) {
	half := max(1, (m.h()-2)/2)
	switch msg.String() {
	case "esc", "ctrl+c", "q":
		m.details = nil
	case "up", "k":
		m.details.offset--
	case "down", "j":
		m.details.offset++
	case "ctrl+u":
		m.details.offset -= half
	case "ctrl+d":
		m.details.offset += half
	case "pgup":
		m.details.offset -= max(1, m.h()-2)
	case "pgdown":
		m.details.offset += max(1, m.h()-2)
	case "home", "g":
		m.details.offset = 0
	case "end", "G":
		m.details.offset = len(m.details.text)
	}
}

func (m *model) detailView() tea.View {
	d := m.details
	width, height := m.w(), m.h()
	var lines []string
	if d.diff {
		lines = wrap(d.text, width)
	} else {
		lines = wrapWords(d.text, width)
	}
	framed := height >= 5
	chrome := 2
	if framed {
		chrome = 3
	}
	visible := max(1, height-chrome)
	d.offset = min(max(0, d.offset), max(0, len(lines)-visible))
	last := min(len(lines), d.offset+visible)
	pct := 100
	if len(lines) > 0 {
		pct = min(100, (last*100)/len(lines))
	}
	var rows []string
	if height > 1 {
		if framed {
			right := fmt.Sprintf("%d–%d/%d (%d%%)", d.offset+1, last, len(lines), pct)
			rows = append(rows, m.st.titledRule(d.title, right, sgrBorder, sgrBold, width))
		} else {
			rows = append(rows, m.st.paint(sgrBold, truncate(d.title, width)))
		}
	}
	var md mdState
	for _, line := range lines[d.offset:last] {
		if d.markdown {
			trimmed := strings.TrimLeft(line, " ")
			if md.fence == "" && (strings.HasPrefix(trimmed, "+ ") || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "@@")) {
				line = m.st.paintDiffLine(line)
			} else {
				line = m.st.markdown(line, &md)
			}
		} else if d.diff {
			display := strings.TrimLeft(line, " ")
			if inner, hasBar := strings.CutPrefix(display, "│ "); hasBar {
				switch {
				case strings.HasPrefix(inner, "+ "):
					line = m.st.paint(sgrGreen, line)
				case strings.HasPrefix(inner, "- "):
					line = m.st.paint(sgrRed, line)
				}
			} else if strings.HasPrefix(display, "@@") || strings.HasPrefix(display, "--- ") || strings.HasPrefix(display, "+++ ") || strings.HasPrefix(display, "+ ") || strings.HasPrefix(display, "- ") {
				line = m.st.paintDiffLine(line)
			}
		}
		rows = append(rows, line)
	}
	if framed && len(rows) < height-1 {
		rows = append(rows, m.st.rule(width, sgrBorder))
	}
	if len(rows) < height {
		if m.st.color {
			rows = append(rows, m.st.keyHints(width, "",
				[2]string{"↑↓/jk", "scroll"},
				[2]string{"g/G", "top/end"},
				[2]string{"q/Esc", "back"},
			))
		} else {
			rows = append(rows, m.st.keyHints(width,
				fmt.Sprintf("%d–%d/%d (%d%%)", d.offset+1, last, len(lines), pct),
				[2]string{"↑↓/jk", "scroll"},
				[2]string{"q/Esc", "back"},
			))
		}
	}
	return tea.NewView(strings.Join(rows, "\n"))
}

func (m *model) updateTool(entry agent.ToolActivity) {
	if entry.State == agent.ToolRunning {
		if entry.Name != "" {
			if m.activeTools == nil {
				m.activeTools = make(map[uint64]activeTool)
			}
			m.activeTools[entry.ID] = activeTool{entry: entry, started: time.Now()}
		} else if active, ok := m.activeTools[entry.ID]; ok {
			active.entry.Update = entry.Update
			if line := strings.TrimSpace(entry.Update); line != "" {
				active.tail = append(active.tail, line)
				if len(active.tail) > 3 {
					active.tail = active.tail[len(active.tail)-3:]
				}
			}
			m.activeTools[entry.ID] = active
		}
		return
	}
	delete(m.activeTools, entry.ID)
	m.toolHistory = append(m.toolHistory, entry)
	if len(m.toolHistory) > recentToolLimit {
		m.toolHistory = m.toolHistory[1:]
	}
}

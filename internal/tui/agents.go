package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type agentMsg struct {
	run   *ui.AgentRun
	event agent.Event
	usage agent.UsageStats
}
type agentModeMsg struct{ reset, canStop bool }

var _ ui.AgentMonitor = (*Adapter)(nil)

func (a *Adapter) AgentActivity(run *ui.AgentRun, e agent.Event, usage agent.UsageStats) {
	a.send(agentMsg{run, e, usage})
}
func (a *Adapter) AgentMode(reset, canStop bool) { a.send(agentModeMsg{reset, canStop}) }

type agentPanel struct {
	rows                                    []*agentRow
	selected                                int
	focused, collapsed, canStop, inspecting bool
}

type agentRow struct {
	cost                               string
	live                               *ui.AgentRun
	title, activity, transcript, draft string
	tools                              map[uint64]string
	recentTools                        []string
	started, ended                     time.Time
	outcome                            agent.Outcome
	tokens, cached, turns              int
	stopping                           bool
}

func (p *agentPanel) counts() (running, failed, blocked int) {
	for _, r := range p.rows {
		switch {
		case r.live != nil:
			running++
		case r.outcome == agent.Blocked:
			blocked++
		case r.outcome != agent.Complete && r.outcome != agent.Cancelled && r.outcome != "":
			failed++
		}
	}
	return running, failed, blocked
}

func (p *agentPanel) update(msg agentMsg) {
	run, e := msg.run, msg.event
	if e.Kind == agent.RunStart {
		mode := "foreground"
		if run.Background {
			mode = "background"
		}
		title := textutil.OneLine(terminalText(run.Profile+" · "+run.Description), 200)
		if run.Depth > 1 {
			title = strings.Repeat("  ", run.Depth-1) + "↳ " + title
		}
		r := &agentRow{live: run, title: title, started: time.Now(), activity: "Starting", tools: make(map[uint64]string)}
		meta := []string{mode}
		if run.Parent != "" {
			meta = append(meta, "parent "+run.Parent)
		}
		if run.Model != "" {
			meta = append(meta, run.Model)
		}
		if run.ID != "" {
			meta = append(meta, run.ID)
		}
		r.add(strings.Join(meta, " · ") + "\n\nPrompt\n" + run.Prompt)
		p.rows = append(p.rows, r)
		if !p.focused {
			p.selected = len(p.rows) - 1
		}
		return
	}
	for i := len(p.rows) - 1; i >= 0; i-- {
		r := p.rows[i]
		if r.live != run {
			continue
		}
		r.tokens = msg.usage.PromptTokens + msg.usage.CompletionTokens
		r.cached = msg.usage.CachedTokens
		if msg.usage.HasCost {
			r.cost = fmt.Sprintf(" · $%.4f", msg.usage.Cost)
		}
		switch e.Kind {
		case agent.MailEvent:
			r.add("Inbox\n" + e.Text)
		case agent.TurnStart:
			r.add(fmt.Sprintf("Step %d · %s", r.turns+1, time.Now().Format("15:04:05")))
			r.turns++
			r.activity = "Waiting for model"
		case agent.RetryEvent:
			r.activity = fmt.Sprintf("Retry %d", e.Attempt)
			r.draft = ""
		case agent.ChecksStart:
			r.activity = "Verifying changes"
		case agent.CompactionStart:
			r.activity = "Compacting context"
		case agent.TextDelta:
			r.activity = "Responding"
			r.draft = textutil.Truncate(r.draft+terminalText(e.Text), 16000)
		case agent.ToolEvent:
			t := e.Tool
			if t.State == agent.ToolRunning {
				if t.Name != "" {
					r.tools[t.ID] = toolTitle(t)
				}
				if t.Update != "" {
					r.tools[t.ID] = textutil.OneLine(terminalText(t.Update), 160)
				}
			} else {
				delete(r.tools, t.ID)
				if t.Name != "" {
					r.recentTools = append(r.recentTools, toolTitle(t))
					if len(r.recentTools) > 3 {
						r.recentTools = r.recentTools[len(r.recentTools)-3:]
					}
				}
				body := textutil.Truncate(t.Output, 2000)
				if t.Diff != "" {
					body = textutil.Truncate(t.Diff, 2000)
					if t.Output != "" {
						body += "\n\n" + textutil.Truncate(t.Output, 800)
					}
				}
				r.add(toolTitle(t) + " · " + string(t.State) + "\n" + body)
				r.activity = "Working"
			}
		case agent.TurnEnd:
			if e.Text != "" {
				r.add("Assistant\n" + e.Text)
			}
			r.draft = ""
		case agent.RunEnd:
			if r.draft != "" {
				r.add("Assistant\n" + r.draft)
				r.draft = ""
			}
			r.live = nil
			r.ended = time.Now()
			r.outcome = e.Outcome
			if e.Err != nil {
				r.add(e.Err.Error())
			}
			r.add(string(e.Outcome))
			p.trim()
		}
		return
	}
}

func (r *agentRow) add(s string) {
	r.transcript = textutil.Truncate(strings.TrimSpace(r.transcript+"\n\n"+terminalText(s)), 32000)
}

// Keep recent runs without evicting active work or an open transcript.
func (p *agentPanel) trim() {
	for len(p.rows) > 40 {
		removed := false
		for i, r := range p.rows {
			if r.live != nil || (p.focused && i == p.selected) {
				continue
			}
			p.rows = slices.Delete(p.rows, i, i+1)
			if p.selected > i {
				p.selected--
			}
			p.selected = min(p.selected, len(p.rows)-1)
			removed = true
			break
		}
		if !removed {
			break
		}
	}
}

func (m *model) agentKey(k string) tea.Cmd {
	p := &m.agents
	switch k {
	case "q", "esc", "ctrl+g", "ctrl+c":
		p.focused = false
		p.collapsed = true
	case "up", "k":
		if len(p.rows) > 0 {
			p.selected = max(0, p.selected-1)
		}
	case "down", "j":
		if len(p.rows) > 0 {
			p.selected = min(len(p.rows)-1, p.selected+1)
		}
	case "enter":
		if len(p.rows) > 0 {
			p.inspecting = true
			m.details = &detailPage{title: p.rows[p.selected].title, markdown: true}
		}
	case "x":
		if len(p.rows) > 0 {
			r := p.rows[p.selected]
			if p.canStop && r.live != nil && !r.stopping && r.live.Cancel != nil {
				r.stopping = true
				cancel := r.live.Cancel
				return func() tea.Msg { cancel(); return nil }
			}
		}
	}
	return nil
}

func (r *agentRow) status(frame int) (string, string) {
	switch r.outcome {
	case agent.Complete:
		return "✓ Completed", sgrGreen
	case agent.Cancelled:
		return "■ Cancelled", sgrYellow
	case agent.Blocked:
		return "⊘ Blocked", sgrYellow
	case "":
		label := r.activity
		var latest uint64
		for id, target := range r.tools {
			if id >= latest {
				latest, label = id, target
			}
		}
		if len(r.tools) > 1 {
			label += fmt.Sprintf(" +%d", len(r.tools)-1)
		}
		if r.stopping {
			label = "Stopping"
		}
		return spinnerFrames[frame%len(spinnerFrames)] + " " + label, sgrCyan
	default:
		return "✗ Failed", sgrRed
	}
}

func (m *model) agentLine(r *agentRow, selected bool) string {
	width := m.w()
	end := r.ended
	if end.IsZero() {
		end = time.Now()
	}
	meta := end.Sub(r.started).Truncate(time.Second).String()
	if r.turns > 0 {
		meta += fmt.Sprintf(" · %dt", r.turns)
	}
	if r.tokens > 0 {
		meta += " · " + textutil.FormatTokens(r.tokens) + " tok"
	}
	if width >= 84 {
		meta += r.cost
	}
	if r.cached > 0 && width >= 68 {
		meta += " R" + textutil.FormatTokens(r.cached)
	}
	status, color := r.status(m.frame)
	marker := "  "
	if selected {
		marker = "› "
	}
	if width < 38 {
		meta = ""
	}
	available := max(0, width-textWidth(meta)-4)
	name := truncate(r.title, available/2)
	label := truncate(status, available-textWidth(name))
	left := marker + name + " " + label
	line := left + strings.Repeat(" ", max(0, width-textWidth(left+meta))) + meta
	if selected {
		return m.st.highlightRow(truncate(line, width), width)
	}
	if width < 5 {
		return truncate(line, width)
	}
	return marker + m.st.paint(sgrBold, name) + " " + m.st.paint(color, label) + strings.Repeat(" ", max(0, width-textWidth(left+meta))) + m.st.paint(sgrMuted, meta)
}

func (m *model) agentView() tea.View {
	p := &m.agents
	n, _, _ := p.counts()
	main := "Idle"
	if m.operating() {
		main = "Working"
	}
	h, w := m.h(), m.w()
	var rows []string
	if h >= 3 {
		rows = append(rows, m.st.titledRule(fmt.Sprintf("Agents · %d running", n), "Main · "+main, sgrBorder, sgrBold, w))
	}
	count := min(len(p.rows), max(1, h-len(rows)-1))
	first := clampScroll(0, p.selected, count, len(p.rows))
	for i, r := range p.rows[first : first+count] {
		if len(rows) >= h-1 {
			break
		}
		isSel := first+i == p.selected
		rows = append(rows, m.agentLine(r, isSel))
		if isSel && len(r.recentTools) > 0 && len(rows)+len(r.recentTools) < h-1 {
			for _, t := range r.recentTools {
				rows = append(rows, m.st.paint(sgrDim, truncate("    → "+t, w)))
			}
		}
	}
	if len(rows) < h {
		hints := "↑↓ select · Enter inspect"
		if len(p.rows) > 0 && p.selected >= 0 && p.selected < len(p.rows) && p.rows[p.selected].live != nil {
			if p.canStop {
				hints += " · x stop"
			} else {
				hints += " · read-only"
			}
		}
		rows = append(rows, m.st.paint(sgrMuted, truncate(hints+" · Esc collapse", w)))
	}
	return tea.NewView(strings.Join(rows, "\n"))
}

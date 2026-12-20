package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

const recentToolLimit = 200

type progressMsg struct {
	label      string
	retryUntil time.Time
}

type toolMsg agent.ToolActivity
type toolHistoryMsg []agent.ToolActivity
type reasoningMsg string
type inspectToolsMsg struct{}
type pickSessionMsg struct {
	items []pickerItem
	reply chan string
}

var _ ui.Workspace = (*Adapter)(nil)

func (a *Adapter) Progress(label string, retryUntil time.Time) {
	a.send(progressMsg{label, retryUntil})
}

func (a *Adapter) ToolActivity(entry agent.ToolActivity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if entry.State == agent.ToolRunning {
		if entry.Name != "" {
			a.flushPartialsLocked()
		}
	} else {
		width := int(a.width.Load())
		if width <= 0 {
			width = 80
		}
		block := []string{a.st.toolSummary(entry, width)}
		if width >= 40 {
			block = append(block, a.st.toolPreviewLines(entry, width)...)
		}
		a.println(strings.Join(block, "\n"))
	}
	a.send(toolMsg(entry))
}

func (a *Adapter) QueuedMessage(kind, text string) {
	label := "Steering"
	if kind == "follow-up" {
		label = "Follow-up"
	}
	a.turnBlock(label, text)
}

func (a *Adapter) Replay(history []llm.Message, entries []agent.ToolActivity) {
	a.send(toolHistoryMsg(entries))
	a.send(reasoningMsg(""))
	var turns int
	start := len(history)
	for i, h := range slices.Backward(history) {
		if h.Role == "user" && !internalUserMessage(h) {
			turns++
			if turns == 2 {
				start = i
				break
			}
			start = i
		}
	}
	for _, msg := range history[start:] {
		text := msg.Content
		if msg.Role == "user" {
			if internalUserMessage(msg) {
				continue
			}
			// Input expansion appends file bodies to the stored prompt.
			text, _, _ = strings.Cut(text, "\n\n<file path=")
			a.turnBlock("You · saved", transcriptPreview(text))
		}
		if msg.Role == "assistant" && (text != "" || msg.ReasoningContent != "") {
			a.mu.Lock()
			if text != "" {
				var md mdState
				a.println("\n" + a.st.paint(sgrBold, "Assistant · saved"))
				for line := range strings.SplitSeq(transcriptPreview(text), "\n") {
					a.println(a.st.markdown(line, &md))
				}
			}
			if msg.ReasoningContent != "" {
				a.send(reasoningMsg(textutil.Truncate(terminalText(msg.ReasoningContent), 30000)))
			}
			a.mu.Unlock()
		}
	}
}

func internalUserMessage(msg llm.Message) bool {
	return strings.HasPrefix(msg.Content, "[Summary of the earlier conversation]") ||
		(len(msg.Images) > 0 && strings.HasPrefix(msg.Content, "Attached image(s) from tool output"))
}

func transcriptPreview(text string) string {
	text = textutil.Truncate(terminalText(text), 1000)
	if lines := strings.SplitN(text, "\n", 9); len(lines) == 9 {
		return strings.Join(lines[:8], "\n") + "\n…"
	}
	return text
}

func (a *Adapter) turnBlock(label, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushPartialsLocked()
	a.println("\n" + a.st.paint(sgrPrompt, label) + "\n" + terminalText(text))
}

func (a *Adapter) PickSession(sessions []*session.Session, current string) (string, bool) {
	items := make([]pickerItem, 0, len(sessions))
	for _, saved := range sessions {
		meta := saved.Updated.Local().Format("Jan 02 15:04")
		if saved.Model != "" {
			meta += " · " + saved.Model
		}
		if saved.ID == current {
			meta += " · current"
		}
		items = append(items, pickerItem{id: saved.ID, title: saved.Title(), detail: meta})
	}
	reply := make(chan string, 1)
	a.send(pickSessionMsg{items: items, reply: reply})
	select {
	case id := <-reply:
		return id, id != ""
	case <-a.done:
		return "", false
	}
}

func (a *Adapter) InspectTools() { a.send(inspectToolsMsg{}) }

func (s styler) toolSummary(entry agent.ToolActivity, width int) string {
	state := string(entry.State)
	if state == "" {
		state = "tool"
	}
	color := sgrGreen
	icon := "✓"
	switch entry.State {
	case agent.ToolFailed:
		color, icon = sgrRed, "✗"
	case agent.ToolDenied:
		color, icon = sgrRed, "⊘"
	case agent.ToolStopped:
		color, icon = sgrYellow, "■"
	case agent.ToolUnknown:
		color, icon = sgrYellow, "?"
	case agent.ToolSaved:
		color, icon = sgrYellow, "◐"
	}
	state = strings.ToUpper(state[:1]) + state[1:]
	suffix := ""
	if entry.Duration > 0 {
		suffix += " · " + entry.Duration.Round(time.Millisecond).String()
	}
	if width >= 60 && (entry.Output != "" || entry.Diff != "") {
		suffix += " · Ctrl+O details"
	}
	prefix := "  " + icon + " " + state + " · "
	available := width - textWidth(prefix+suffix)
	if available < 4 {
		return truncate(icon+" "+state+" · "+toolTitle(entry), width)
	}
	return "  " + s.paint(color, icon+" "+state) + s.paint(sgrBorderMuted, " · ") + s.paint(sgrBold, truncate(toolTitle(entry), available)) + s.paint(sgrMuted, suffix)
}

func toolTitle(entry agent.ToolActivity) string {
	name := textutil.OneLine(terminalText(entry.Name), 50)
	if name == "" {
		name = "tool"
	}
	return strings.TrimSpace(name + " " + textutil.OneLine(terminalText(entry.Target), 100))
}

func terminalText(s string) string { return textutil.TerminalText(s) }

// toolPreviewLines formats compact inline diffs, failure snippets, or shell
// tails beneath a completed tool summary line.
func (s styler) toolPreviewLines(entry agent.ToolActivity, width int) []string {
	gutter := s.paint(sgrBorderMuted, "    │ ")
	innerW := max(4, width-6)
	if entry.Diff != "" {
		return s.formatDiff(terminalText(entry.Diff), 10, width)
	}
	if entry.Output == "" || entry.Output == "(no output)" {
		return nil
	}
	isFailure := entry.State == agent.ToolFailed || entry.State == agent.ToolDenied
	isShell := entry.Name == "bash" || entry.Name == "shell"
	if !isFailure && !isShell {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(terminalText(entry.Output)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	var out []string
	if isFailure {
		const maxErr = 3
		color := sgrRed
		extra := len(lines) - maxErr
		if extra > 0 {
			lines = lines[:maxErr]
		}
		for _, l := range lines {
			out = append(out, gutter+s.paint(color, truncate(l, innerW)))
		}
		if extra > 0 {
			out = append(out, gutter+s.paint(sgrMuted, fmt.Sprintf("… +%d more lines · Ctrl+O details", extra)))
		}
		return out
	}
	const maxTail = 4
	hidden := len(lines) - maxTail
	if hidden > 0 {
		out = append(out, gutter+s.paint(sgrMuted, fmt.Sprintf("… %d earlier lines · Ctrl+O details", hidden)))
		lines = lines[hidden:]
	}
	for _, l := range lines {
		out = append(out, gutter+s.paint(sgrDim, truncate(l, innerW)))
	}
	return out
}

func toolDetails(entry agent.ToolActivity) string {
	parts := []string{toolTitle(entry), string(entry.State)}
	if entry.Duration > 0 {
		parts[1] = fmt.Sprintf("%s · %s", entry.State, entry.Duration.Round(time.Millisecond))
	}
	if len(entry.Target) > 100 {
		parts = append(parts, "Full target\n"+terminalText(entry.Target))
	}
	if entry.Diff != "" {
		parts = append(parts, "Diff\n"+terminalText(entry.Diff))
	}
	if entry.Output != "" {
		parts = append(parts, "Output\n"+terminalText(entry.Output))
	} else if entry.Diff == "" {
		parts = append(parts, "No text output")
	}
	return strings.Join(parts, "\n\n")
}

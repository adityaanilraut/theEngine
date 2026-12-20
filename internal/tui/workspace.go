package tui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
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
	title string
	items []pickerItem
	reply chan string
}

var _ ui.Workspace = (*Adapter)(nil)

func (a *Adapter) Progress(label string, retryUntil time.Time) {
	a.mu.Lock()
	a.flushReadsLocked()
	a.mu.Unlock()
	a.send(progressMsg{label, retryUntil})
}

// Only scrollback is grouped. The inspector receives every result immediately.
type readGroup struct {
	first agent.ToolActivity
	paths map[string]bool
}

func (a *Adapter) flushReadsLocked() {
	g := a.reads
	if g.paths == nil {
		return
	}
	a.reads = readGroup{}
	if len(g.paths) > 1 {
		g.first.Target = fmt.Sprintf("%d files", len(g.paths))
	}
	a.printToolLocked(g.first)
}

func (a *Adapter) printToolLocked(entry agent.ToolActivity) {
	width := int(a.width.Load())
	if width <= 0 {
		width = 80
	}
	block := []string{a.st.toolSummary(entry, width)}
	if width >= 40 || (width >= 20 && (entry.State == agent.ToolFailed || entry.State == agent.ToolDenied)) {
		block = append(block, a.st.toolPreviewLines(entry, width)...)
	}
	a.println(strings.Join(block, "\n"))
}

func (a *Adapter) ToolActivity(entry agent.ToolActivity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	read := tools.CanonicalName(entry.Name) == "read"
	if entry.Name != "" && (a.text != "" || a.reason != "") {
		a.flushPartialsLocked()
	} else if !read || entry.RunID != a.reads.first.RunID {
		a.flushReadsLocked()
	}
	switch {
	case entry.State == agent.ToolRunning:
		// The live region renders in-progress calls.
	case read && entry.State == agent.ToolDone && entry.Diff == "":
		if a.reads.paths == nil {
			a.reads = readGroup{first: entry, paths: make(map[string]bool)}
		} else {
			a.reads.first.Duration += entry.Duration
		}
		a.reads.paths[entry.Target] = true
	default:
		a.flushReadsLocked()
		a.printToolLocked(entry)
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
	return a.pick("Resume session", items)
}

func (a *Adapter) PickChoice(title string, choices []ui.Choice) (string, bool) {
	items := make([]pickerItem, 0, len(choices))
	for _, c := range choices {
		items = append(items, pickerItem{id: c.ID, title: c.Title, detail: c.Detail})
	}
	return a.pick(title, items)
}

func (a *Adapter) pick(title string, items []pickerItem) (string, bool) {
	reply := make(chan string, 1)
	a.send(pickSessionMsg{title: title, items: items, reply: reply})
	select {
	case id := <-reply:
		return id, id != ""
	case <-a.done:
		return "", false
	}
}

func (a *Adapter) InspectTools() { a.send(inspectToolsMsg{}) }

func (s styler) toolSummary(entry agent.ToolActivity, width int) string {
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
	suffix := ""
	if entry.Duration > 0 {
		suffix = " · " + entry.Duration.Round(time.Millisecond).String()
	}
	title := toolTitle(entry)
	state := ""
	if entry.State == agent.ToolDone {
		verb := ""
		switch tools.CanonicalName(entry.Name) {
		case "read":
			verb = "Read"
		case "edit":
			verb = "Edited"
		case "write":
			verb = "Wrote"
		case "grep":
			verb = "Searched"
		}
		if verb != "" || (entry.Name == "bash" && entry.Target != "") {
			title = strings.TrimSpace(verb + " " + textutil.OneLine(terminalText(entry.Target), 100))
		}
	} else if name := string(entry.State); name != "" {
		state = " " + strings.ToUpper(name[:1]) + name[1:] + " ·"
	}
	prefix := "  " + icon + state + " "
	available := width - textWidth(prefix+suffix)
	if available < 4 {
		return truncate(icon+state+" "+title, width)
	}
	return "  " + s.paint(color, icon+state) + " " + s.paint(sgrBold, truncate(title, available)) + s.paint(sgrMuted, suffix)
}

func toolTitle(entry agent.ToolActivity) string {
	name := textutil.OneLine(terminalText(entry.Name), 50)
	if name == "" {
		name = "tool"
	}
	return strings.TrimSpace(name + " " + textutil.OneLine(terminalText(entry.Target), 100))
}

func terminalText(s string) string { return textutil.TerminalText(s) }

var diagnostic = regexp.MustCompile(`(?i)(--- FAIL:|\b(?:error|exception|panic|fatal|failed|failure)\b|:[0-9]+(:[0-9]+)?:|^FAIL\b)`)

// Prefer the first diagnostic with its context. A trailing exit status is
// normally less informative than the command output just above it.
func failurePreview(lines []string) []string {
	if len(lines) <= 3 {
		return lines
	}
	start := len(lines) - 3
	for i, line := range lines {
		if diagnostic.MatchString(line) {
			start = min(i, start)
			break
		}
	}
	return lines[start : start+3]
}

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
		preview := failurePreview(lines)
		extra := len(lines) - len(preview)
		for _, l := range preview {
			out = append(out, gutter+s.paint(sgrRed, truncate(l, innerW)))
		}
		if extra > 0 {
			noun := "lines"
			if extra == 1 {
				noun = "line"
			}
			out = append(out, gutter+s.paint(sgrMuted, truncate(fmt.Sprintf("… %d %s hidden", extra, noun), innerW)))
		}
		return out
	}
	const maxTail = 4
	hidden := len(lines) - maxTail
	if hidden > 0 {
		out = append(out, gutter+s.paint(sgrMuted, fmt.Sprintf("… %d earlier lines", hidden)))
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

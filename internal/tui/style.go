package tui

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// ANSI SGR codes used by the TUI.
const (
	sgrBold        = "1"
	sgrDim         = "2"
	sgrItalic      = "3"
	sgrStrike      = "9"
	sgrRed         = "31"
	sgrGreen       = "32"
	sgrYellow      = "33"
	sgrCyan        = "36"
	sgrPrompt      = "36;1"
	sgrHeading     = "1;36"
	sgrMuted       = "38;5;245"
	sgrBorder      = "38;5;240"
	sgrBorderMuted = "38;5;238"
	sgrSelectBg    = "48;5;237;1"
	sgrBash        = "38;5;114"
	sgrSteer       = "38;5;215"
	sgrThinkLow    = "38;5;75"
	sgrThinkMed    = "38;5;111"
	sgrThinkHigh   = "38;5;141"
	sgrThinkMax    = "38;5;176"
	sgrInverse     = "7"
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// styler paints strings with ANSI codes unless colour is disabled.
type styler struct{ color bool }

func (s styler) paint(code, str string) string {
	if !s.color || str == "" {
		return str
	}
	return "\x1b[" + code + "m" + str + "\x1b[0m"
}

// rule draws a horizontal border line of width cells.
func (s styler) rule(width int, color string) string {
	if width <= 0 {
		return ""
	}
	return s.paint(color, strings.Repeat("─", width))
}

// titledRule embeds an optional title and right-aligned label into a
// horizontal rule (e.g. "── Working... ──────── ↑ 3 more ──") without
// exceeding width cells.
func (s styler) titledRule(title, right, color, titleColor string, width int) string {
	if width <= 0 {
		return ""
	}
	if title == "" && right == "" {
		return s.rule(width, color)
	}
	if titleColor == "" {
		titleColor = color
	}
	// Very narrow terminals: drop right label first, then truncate the kept label.
	rw, tw := textWidth(right), textWidth(title)
	if right != "" && width < tw+rw+8 {
		right, rw = "", 0
	}
	if title == "" || right == "" {
		label, labelColor, leftRule := title, titleColor, true
		if title == "" {
			label, labelColor, leftRule = right, sgrMuted, false
		}
		if width <= 4 {
			return s.paint(labelColor, truncate(label, width))
		}
		label = truncate(label, width-4)
		fill := strings.Repeat("─", max(0, width-textWidth(label)-4))
		if leftRule {
			return s.paint(color, "── ") + s.paint(labelColor, label) + s.paint(color, " "+fill)
		}
		return s.paint(color, fill+" ") + s.paint(labelColor, label) + s.paint(color, " ──")
	}
	fill := max(1, width-tw-rw-8)
	return s.paint(color, "── ") +
		s.paint(titleColor, title) +
		s.paint(color, " "+strings.Repeat("─", fill)+" ") +
		s.paint(sgrMuted, right) +
		s.paint(color, " ──")
}

// keyHint renders a keyboard shortcut hint with dimmed key and muted label.
func (s styler) keyHint(key, desc string) string {
	return s.paint(sgrDim, key) + " " + s.paint(sgrMuted, desc)
}

// keyHints renders an optional muted prefix followed by key/description pairs
// separated by " · ", falling back to truncated plain text without color.
func (s styler) keyHints(width int, prefix string, pairs ...[2]string) string {
	parts := make([]string, 0, len(pairs)+1)
	if prefix != "" {
		parts = append(parts, s.paint(sgrMuted, prefix))
	}
	for _, p := range pairs {
		if s.color {
			parts = append(parts, s.keyHint(p[0], p[1]))
		} else {
			parts = append(parts, p[0]+" "+p[1])
		}
	}
	sep := " · "
	if s.color {
		sep = s.paint(sgrBorderMuted, sep)
	}
	return truncate(strings.Join(parts, sep), width)
}

// highlightRow pads line to width cells and paints it with the selection background.
func (s styler) highlightRow(line string, width int) string {
	return s.paint(sgrSelectBg, line+strings.Repeat(" ", max(0, width-textWidth(line))))
}

// clampScroll adjusts offset so pos stays inside a viewport of visible rows
// within total items without scrolling past the end.
func clampScroll(offset, pos, visible, total int) int {
	offset = min(offset, pos, max(0, total-visible))
	return max(offset, pos-visible+1)
}

// isHorizontalRule reports whether trimmed is a Markdown thematic break.
func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case ch:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

// mdState carries Markdown context between streamed lines.
type mdState struct{ fence string }

// markdown applies light, line-level Markdown styling: fenced code blocks,
// headings, bullets, **bold** and `inline code`.
func (s styler) markdown(line string, st *mdState) string {
	trimmed := strings.TrimSpace(line)
	if st.fence != "" {
		if strings.HasPrefix(trimmed, st.fence) && strings.Trim(trimmed, st.fence[:1]) == "" {
			st.fence = ""
			return s.paint(sgrDim, "  └")
		}
		return s.paint(sgrDim, "  │ ") + s.paint(sgrCyan, line)
	}
	if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
		language := strings.TrimLeft(trimmed, trimmed[:1])
		st.fence = trimmed[:len(trimmed)-len(language)]
		label := strings.TrimSpace(language)
		if label == "" {
			label = "code"
		}
		return s.paint(sgrDim, "  ┌ ") + s.paint(sgrBold, label)
	}
	if isHorizontalRule(trimmed) {
		return s.paint(sgrBorderMuted, strings.Repeat("─", 24))
	}
	if h := strings.TrimLeft(trimmed, "#"); len(h) < len(trimmed) && len(trimmed)-len(h) <= 6 && strings.HasPrefix(h, " ") {
		level := len(trimmed) - len(h)
		code := sgrBold
		if level == 1 {
			code = sgrHeading
		}
		return s.paint(code, strings.TrimSpace(h))
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	rest := line[len(indent):]
	bullet := ""
	switch {
	case strings.HasPrefix(rest, "- "), strings.HasPrefix(rest, "* "), strings.HasPrefix(rest, "+ "):
		bullet, rest = "• ", rest[2:]
	case strings.HasPrefix(rest, "> "):
		bullet, rest = "│ ", rest[2:]
	default:
		if i := strings.Index(rest, ". "); i > 0 && i <= 3 && isDigits(rest[:i]) {
			bullet, rest = rest[:i+2], rest[i+2:]
		}
	}
	return indent + s.paint(sgrDim, bullet) + s.inline(rest)
}

// inline styles **bold**, *italic*, ~~strike~~, [links](url) and `code` spans;
// unmatched markers stay literal.
func (s styler) inline(line string) string {
	var b strings.Builder
	for len(line) > 0 {
		switch {
		case strings.HasPrefix(line, "`"):
			if end := strings.Index(line[1:], "`"); end >= 0 {
				b.WriteString(s.paint(sgrCyan, line[1:1+end]))
				line = line[end+2:]
				continue
			}
		case strings.HasPrefix(line, "**"):
			if end := strings.Index(line[2:], "**"); end > 0 {
				b.WriteString(s.paint(sgrBold, line[2:2+end]))
				line = line[end+4:]
				continue
			}
		case strings.HasPrefix(line, "~~"):
			if end := strings.Index(line[2:], "~~"); end > 0 {
				b.WriteString(s.paint(sgrStrike, line[2:2+end]))
				line = line[end+4:]
				continue
			}
		case strings.HasPrefix(line, "*") && len(line) > 2 && line[1] != ' ' && line[1] != '\t' && line[1] != '*':
			if end := strings.IndexByte(line[1:], '*'); end > 0 && line[end] != ' ' && line[end] != '\t' {
				b.WriteString(s.paint(sgrItalic, line[1:1+end]))
				line = line[end+2:]
				continue
			}
		case strings.HasPrefix(line, "["):
			if split := strings.Index(line, "]("); split > 1 {
				link := line[split+2:]
				if end := strings.IndexByte(link, ')'); end > 0 {
					url := link[:end]
					if strings.IndexFunc(url, unicode.IsSpace) < 0 && !strings.ContainsAny(line[1:split], "[]") {
						b.WriteString(s.paint(sgrCyan, line[1:split]))
						b.WriteString(" (" + url + ")")
						line = link[end+1:]
						continue
					}
				}
			}
		}
		i := strings.IndexAny(line[1:], "`*[~")
		if i < 0 {
			b.WriteString(line)
			break
		}
		b.WriteString(line[:i+1])
		line = line[i+1:]
	}
	return b.String()
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// runeWidth returns the terminal cell width of r.
func runeWidth(r rune) int {
	if r < 32 || r == 0x7f {
		return 0
	}
	if r < 127 {
		return 1
	}
	return ansi.StringWidth(string(r))
}

// textWidth is the display width of s in terminal cells.
func textWidth(s string) int {
	return ansi.StringWidth(s)
}

// wrap hard-wraps text to width cells per row.
func wrap(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	return strings.Split(ansi.Hardwrap(s, width, true), "\n")
}

// wrapWords wraps plain text at word boundaries when possible, falling back
// to hard-wrapping words longer than width.
func wrapWords(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	return strings.Split(ansi.Wrap(s, width, " "), "\n")
}

// intraLineHighlight paints only the changed middle span between oldText and
// newText with inverse video when color is enabled.
func (s styler) intraLineHighlight(oldColor, newColor, oldText, newText string) (string, string) {
	if !s.color || oldText == newText {
		return s.paint(oldColor, oldText), s.paint(newColor, newText)
	}
	oldR, newR := []rune(oldText), []rune(newText)
	prefix := 0
	for prefix < len(oldR) && prefix < len(newR) && oldR[prefix] == newR[prefix] {
		prefix++
	}
	oldEnd, newEnd := len(oldR), len(newR)
	for oldEnd > prefix && newEnd > prefix && oldR[oldEnd-1] == newR[newEnd-1] {
		oldEnd--
		newEnd--
	}
	paintParts := func(color string, r []rune, end int) string {
		if end == prefix {
			return s.paint(color, string(r))
		}
		var b strings.Builder
		if prefix > 0 {
			b.WriteString(s.paint(color, string(r[:prefix])))
		}
		b.WriteString(s.paint(color+";"+sgrInverse, string(r[prefix:end])))
		if end < len(r) {
			b.WriteString(s.paint(color, string(r[end:])))
		}
		return b.String()
	}
	return paintParts(oldColor, oldR, oldEnd), paintParts(newColor, newR, newEnd)
}

// paintDiffLine colors one unified/compact diff line.
func (s styler) paintDiffLine(line string) string {
	trimmed := strings.TrimLeft(line, " ")
	switch {
	case strings.HasPrefix(trimmed, "@@"):
		return s.paint(sgrCyan, line)
	case strings.HasPrefix(trimmed, "--- "), strings.HasPrefix(trimmed, "+++ "), strings.HasPrefix(trimmed, "Edit "), strings.HasPrefix(trimmed, "Create "):
		return s.paint(sgrBold, line)
	case strings.HasPrefix(trimmed, "+ "):
		return s.paint(sgrGreen, line)
	case strings.HasPrefix(trimmed, "- "):
		return s.paint(sgrRed, line)
	case strings.HasPrefix(trimmed, "... (+"):
		return s.paint(sgrMuted, line)
	default:
		return s.paint(sgrDim, line)
	}
}

// formatDiff formats compact "- " / "+ " / "  " diff lines with a subtle gutter,
// intra-line highlighting for single-line edits, and optional line capping.
func (s styler) formatDiff(diff string, maxLines, width int) []string {
	raw := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	var lines []string
	for _, l := range raw {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	truncated := 0
	if maxLines > 0 && len(lines) > maxLines {
		truncated = len(lines) - maxLines
		lines = lines[:maxLines]
	}
	gutter := s.paint(sgrBorderMuted, "    │ ")
	var out []string
	for i := 0; i < len(lines); {
		if strings.HasPrefix(lines[i], "- ") {
			rStart := i
			for i < len(lines) && strings.HasPrefix(lines[i], "- ") {
				i++
			}
			rEnd := i
			aStart := i
			for i < len(lines) && strings.HasPrefix(lines[i], "+ ") {
				i++
			}
			aEnd := i
			if rEnd-rStart == 1 && aEnd-aStart == 1 {
				oldBody := truncate(lines[rStart][2:], max(4, width-8))
				newBody := truncate(lines[aStart][2:], max(4, width-8))
				if s.color {
					oldS, newS := s.intraLineHighlight(sgrRed, sgrGreen, oldBody, newBody)
					out = append(out, gutter+s.paint(sgrRed, "- ")+oldS)
					out = append(out, gutter+s.paint(sgrGreen, "+ ")+newS)
				} else {
					out = append(out, gutter+"- "+oldBody)
					out = append(out, gutter+"+ "+newBody)
				}
				continue
			}
			for _, l := range lines[rStart:rEnd] {
				out = append(out, gutter+s.paint(sgrRed, truncate(l, max(4, width-6))))
			}
			for _, l := range lines[aStart:aEnd] {
				out = append(out, gutter+s.paint(sgrGreen, truncate(l, max(4, width-6))))
			}
			continue
		}
		l := truncate(lines[i], max(4, width-6))
		if strings.HasPrefix(lines[i], "+ ") {
			out = append(out, gutter+s.paint(sgrGreen, l))
		} else if strings.HasPrefix(lines[i], "... (+") {
			out = append(out, gutter+s.paint(sgrMuted, l))
		} else {
			out = append(out, gutter+s.paint(sgrDim, l))
		}
		i++
	}
	if truncated > 0 {
		out = append(out, gutter+s.paint(sgrMuted, fmt.Sprintf("… +%d more lines · Ctrl+O details", truncated)))
	}
	return out
}

// truncate cuts text to at most width cells, adding an ellipsis.
func truncate(s string, width int) string {
	if textWidth(s) <= width {
		return s
	}
	if width < 2 {
		return ""
	}
	return ansi.Truncate(s, width, "…")
}

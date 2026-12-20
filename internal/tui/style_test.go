package tui

import (
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

func TestMarkdownStyling(t *testing.T) {
	s := styler{color: true}
	var st mdState
	if got := s.markdown("# Title", &st); got != "\x1b[1;36mTitle\x1b[0m" {
		t.Errorf("h1 heading: %q", got)
	}
	if got := s.markdown("## Subtitle", &st); got != "\x1b[1mSubtitle\x1b[0m" {
		t.Errorf("h2 heading: %q", got)
	}
	if got := s.markdown("---", &st); got != "\x1b["+sgrBorderMuted+"m"+strings.Repeat("─", 24)+"\x1b[0m" {
		t.Errorf("horizontal rule: %q", got)
	}
	if got := s.markdown("use `go test`, **care**, *focus* and ~~old~~", &st); got != "use \x1b[36mgo test\x1b[0m, \x1b[1mcare\x1b[0m, \x1b[3mfocus\x1b[0m and \x1b[9mold\x1b[0m" {
		t.Errorf("inline: %q", got)
	}
	if got := s.markdown("a * b ` c", &st); got != "a * b ` c" {
		t.Errorf("unmatched markers changed: %q", got)
	}
	if got := s.markdown("- item", &st); got != "\x1b[2m• \x1b[0mitem" {
		t.Errorf("bullet: %q", got)
	}
	s.markdown("```go", &st)
	if st.fence == "" {
		t.Fatal("fence not opened")
	}
	if got := s.markdown("# not a heading", &st); got != "\x1b[2m  │ \x1b[0m\x1b[36m# not a heading\x1b[0m" {
		t.Errorf("fenced line: %q", got)
	}
	s.markdown("```", &st)
	if st.fence != "" {
		t.Fatal("fence not closed")
	}
}

func TestNoColorIsPlain(t *testing.T) {
	s := styler{}
	var st mdState
	for _, line := range [][2]string{
		{"# Title", "Title"},
		{"**b** `c` and [guide](https://example.test)", "b c and guide (https://example.test)"},
		{"```", "  ┌ code"},
		{"x", "  │ x"},
		{"```", "  └"},
	} {
		if got := s.markdown(line[0], &st); got != line[1] {
			t.Errorf("%q became %q", line[0], got)
		}
	}
}

func TestWrapAndTruncate(t *testing.T) {
	if got := wrap("abcdef", 4); len(got) != 2 || got[0] != "abcd" || got[1] != "ef" {
		t.Errorf("wrap: %q", got)
	}
	if got := wrapWords("hello world again", 11); len(got) != 2 || got[0] != "hello world" || got[1] != "again" {
		t.Errorf("wrapWords: %q", got)
	}
	if got := wrapWords("superlongword ok", 5); len(got) != 4 || got[0] != "super" || got[1] != "longw" || got[2] != "ord" || got[3] != "ok" {
		t.Errorf("wrapWords long word: %q", got)
	}
	if got := truncate("abcdef", 4); got != "abc…" {
		t.Errorf("truncate: %q", got)
	}
	if got := textWidth("a日b"); got != 4 {
		t.Errorf("width: %d", got)
	}
	s := styler{}
	if got := s.titledRule("Working", "↑ 2 more", sgrBorder, sgrCyan, 30); textWidth(got) != 30 || !strings.Contains(got, "Working") || !strings.Contains(got, "↑ 2 more") {
		t.Errorf("titledRule width=%d got=%q", textWidth(got), got)
	}
	if got := s.titledRule("Very long title here", "right", sgrBorder, sgrCyan, 12); textWidth(got) > 12 {
		t.Errorf("titledRule narrow width=%d got=%q", textWidth(got), got)
	}
}

func TestDetailColorAndHelpers(t *testing.T) {
	if got := (&model{}).detailColor(string(agent.ToolStopped)); got != sgrYellow {
		t.Errorf("detailColor(ToolStopped) = %q, want %q", got, sgrYellow)
	}
	if got := clampScroll(0, 6, 6, 9); got != 1 {
		t.Errorf("clampScroll = %d, want 1", got)
	}
	if got := (styler{}).keyHints(12, "1-2/5", [2]string{"Esc", "back"}); textWidth(got) > 12 {
		t.Errorf("keyHints plain width=%d got=%q", textWidth(got), got)
	}
	if got := (styler{color: true}).keyHints(40, "1-2/5", [2]string{"Esc", "back"}); !strings.Contains(got, "Esc") || !strings.Contains(got, "back") {
		t.Errorf("keyHints colored got=%q", got)
	}
}

func TestFormatTokensAndDiffPreview(t *testing.T) {
	if got := textutil.FormatTokens(150); got != "150" {
		t.Errorf("FormatTokens(150) = %q", got)
	}
	if got := textutil.FormatTokens(1540); got != "1.5k" {
		t.Errorf("FormatTokens(1540) = %q", got)
	}
	if got := textutil.FormatTokens(45600); got != "46k" {
		t.Errorf("FormatTokens(45600) = %q", got)
	}
	if got := textutil.FormatTokens(1250000); got != "1.2M" {
		t.Errorf("FormatTokens(1250000) = %q", got)
	}

	diff := "- return foo()\n+ return bar()\n  ok\n"
	plain := (styler{}).formatDiff(diff, 10, 60)
	if len(plain) != 3 || !strings.Contains(plain[0], "- return foo()") || !strings.Contains(plain[1], "+ return bar()") {
		t.Fatalf("plain formatDiff = %q", plain)
	}
	colored := (styler{color: true}).formatDiff(diff, 2, 60)
	if len(colored) != 3 || !strings.Contains(colored[0], "\x1b["+sgrRed+";"+sgrInverse+"mfoo") ||
		!strings.Contains(colored[1], "\x1b["+sgrGreen+";"+sgrInverse+"mbar") ||
		!strings.Contains(colored[2], "+1 more lines") {
		t.Fatalf("colored formatDiff = %q", colored)
	}
}

func TestToolPreviewLines(t *testing.T) {
	s := styler{}
	bash := agent.ToolActivity{Name: "bash", State: agent.ToolDone, Output: "l1\nl2\nl3\nl4\nl5\nl6"}
	got := s.toolPreviewLines(bash, 60)
	if len(got) != 5 || !strings.Contains(got[0], "2 earlier lines") || !strings.Contains(got[4], "l6") {
		t.Fatalf("bash tail preview = %q", got)
	}
	failed := agent.ToolActivity{Name: "bash", State: agent.ToolFailed, Output: "e1\ne2\ne3\ne4"}
	got = s.toolPreviewLines(failed, 60)
	if len(got) != 4 || !strings.Contains(got[2], "e4") || !strings.Contains(got[3], "1 line hidden") {
		t.Fatalf("failed preview = %q", got)
	}
	edit := agent.ToolActivity{Name: "edit", State: agent.ToolDone, Diff: "- a\n+ b"}
	got = s.toolPreviewLines(edit, 60)
	if len(got) != 2 || !strings.Contains(got[0], "- a") || !strings.Contains(got[1], "+ b") {
		t.Fatalf("edit diff preview = %q", got)
	}
}

package textutil

import (
	"strings"
	"testing"
)

func TestTruncate(t *testing.T) {
	s := strings.Repeat("a", 100) + strings.Repeat("b", 100)
	out := Truncate(s, 50)
	if !strings.HasPrefix(out, strings.Repeat("a", 25)) || !strings.HasSuffix(out, strings.Repeat("b", 25)) || !strings.Contains(out, "150 characters truncated") {
		t.Errorf("truncate: %q", out)
	}
	if out := Truncate(s, 51); !strings.Contains(out, "150 characters truncated") {
		t.Errorf("truncate odd n: %q", out)
	}
	if Clip("héllo", 2) != "h…" {
		t.Errorf("clip: %q", Clip("héllo", 2))
	}
	if OneLine("a\n  b\tc", 10) != "a b c" {
		t.Errorf("oneLine: %q", OneLine("a\n  b\tc", 10))
	}
	if Truncate("abc", 0) != "" || Truncate("abc", -5) != "" {
		t.Errorf("truncate non-positive n")
	}
	if Clip("abc", 0) != "" || Clip("abc", -5) != "" {
		t.Errorf("clip non-positive n")
	}
}

func TestFrontmatter(t *testing.T) {
	meta, body := Frontmatter("plain body")
	if len(meta) != 0 || body != "plain body" {
		t.Errorf("plain: meta=%v body=%q", meta, body)
	}
	meta, body = Frontmatter("\ufeff---\r\nname: \"demo\"\r\ndescription: 'hello world'\r\n---\r\nBody text\r\n")
	if meta["name"] != "demo" || meta["description"] != "hello world" || body != "Body text" {
		t.Errorf("basic: meta=%v body=%q", meta, body)
	}
	meta, body = Frontmatter("---\nfolded: >\n  one\n  two\nliteral: |\n  a\n\n  b\n---\nEnd\n")
	if meta["folded"] != "one two" || meta["literal"] != "a\n\nb" || body != "End" {
		t.Errorf("blocks: meta=%v body=%q", meta, body)
	}
}

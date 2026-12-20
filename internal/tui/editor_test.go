package tui

import (
	"reflect"
	"testing"
)

func TestEditorInsertBackspaceBounds(t *testing.T) {
	var e editor
	e.backspace()
	e.deleteForward()
	e.insert("héllo")
	e.left()
	e.left()
	e.backspace()
	if e.value() != "hélo" || e.pos != 2 {
		t.Fatalf("value %q pos %d", e.value(), e.pos)
	}
	e.end()
	e.deleteForward()
	if e.value() != "hélo" {
		t.Fatalf("delete at end changed value: %q", e.value())
	}
}

func TestEditorPasteNormalisesNewlines(t *testing.T) {
	var e editor
	e.insert("a\r\nb\rc\td")
	if e.value() != "a\nb\nc    d" {
		t.Fatalf("value %q", e.value())
	}
}

func TestEditorWordOps(t *testing.T) {
	var e editor
	e.insert("foo bar_baz  qux")
	e.killWord()
	if e.value() != "foo bar_baz  " {
		t.Fatalf("killWord: %q", e.value())
	}
	e.wordLeft()
	if e.pos != 4 {
		t.Fatalf("wordLeft pos %d", e.pos)
	}
	e.killWordForward()
	if e.value() != "foo   " {
		t.Fatalf("killWordForward: %q", e.value())
	}
	e.home()
	e.killToEnd()
	if e.value() != "" {
		t.Fatalf("killToEnd: %q", e.value())
	}
}

func TestEditorKillToStartJoinsLines(t *testing.T) {
	var e editor
	e.insert("ab\ncd")
	e.killToStart()
	if e.value() != "ab\n" {
		t.Fatalf("first kill: %q", e.value())
	}
	e.killToStart()
	if e.value() != "ab" {
		t.Fatalf("second kill should join: %q", e.value())
	}
}

func TestEditorUpDownMultiline(t *testing.T) {
	var e editor
	e.insert("first line\nab\nthird")
	if !e.moveRow(-1, 0, 80) || e.pos != len([]rune("first line\n"))+2 {
		t.Fatalf("up clamps to short line, pos %d", e.pos)
	}
	if !e.moveRow(-1, 0, 80) || e.pos != 2 {
		t.Fatalf("up keeps column, pos %d", e.pos)
	}
	if e.moveRow(-1, 0, 80) {
		t.Fatal("up on first line should report false")
	}
	for i, want := range []bool{true, true, false} {
		if got := e.moveRow(1, 0, 80); got != want {
			t.Fatalf("down move %d returned %v, want %v", i+1, got, want)
		}
	}
}

func TestEditorHistoryKeepsDraft(t *testing.T) {
	var e editor
	e.insert("one")
	e.take()
	e.insert("two")
	e.take()
	e.insert("two") // duplicate of last entry is not stored twice
	e.take()
	if !reflect.DeepEqual(e.history, []string{"one", "two"}) {
		t.Fatalf("history %q", e.history)
	}
	e.insert("draft")
	e.histPrev()
	e.histPrev()
	e.histPrev() // stays at oldest
	if e.value() != "one" {
		t.Fatalf("histPrev: %q", e.value())
	}
	e.histNext()
	e.histNext()
	if e.value() != "draft" {
		t.Fatalf("draft not restored: %q", e.value())
	}
}

func TestEditorRenderWrapsAndPlacesCursor(t *testing.T) {
	var e editor
	e.insert("abcdefgh")
	rows, x, y, _, _ := e.render(2, 6, 24) // 4 cells per row after the prompt
	if !reflect.DeepEqual(rows, []string{"abcd", "efgh", ""}) || x != 2 || y != 2 {
		t.Fatalf("rows %q cursor %d,%d", rows, x, y)
	}
	e.home()
	e.right()
	rows, x, y, _, _ = e.render(2, 6, 24)
	if x != 3 || y != 0 || len(rows) != 2 {
		t.Fatalf("rows %q cursor %d,%d", rows, x, y)
	}
}

func TestEditorRenderWideRunes(t *testing.T) {
	var e editor
	e.insert("日本語")
	rows, x, y, _, _ := e.render(0, 4, 24)
	if !reflect.DeepEqual(rows, []string{"日本", "語"}) || x != 2 || y != 1 {
		t.Fatalf("rows %q cursor %d,%d", rows, x, y)
	}
}

func TestEditorRenderNewlines(t *testing.T) {
	var e editor
	e.insert("ab\nc")
	rows, x, y, _, _ := e.render(2, 80, 24)
	if !reflect.DeepEqual(rows, []string{"ab", "c"}) || x != 3 || y != 1 {
		t.Fatalf("rows %q cursor %d,%d", rows, x, y)
	}
}

func TestCompleteCommands(t *testing.T) {
	cmds := []string{"/model", "/new", "/sessions", "/skills", "/status"}
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"/mo", []string{"/model "}},
		{"/s", []string{"/sessions ", "/skills ", "/status "}},
		{"/se", []string{"/sessions "}},
		{"/thinking ", []string{"default", "none", "low", "medium", "high", "xhigh", "max"}},
		{"/thinking x", []string{"xhigh"}},
		{"/thinking m", []string{"medium", "max"}},
		{"hello /mo", nil},
	} {
		got := complete(tc.prefix, len(tc.prefix), cmds).choices
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("complete(%q) = %q, want %q", tc.prefix, got, tc.want)
		}
	}
}

func TestEditorUndo(t *testing.T) {
	var e editor
	for _, r := range "hello" {
		e.insert(string(r))
	}
	e.insert(" ")
	for _, r := range "world" {
		e.insert(string(r))
	}
	e.killWord()
	if e.value() != "hello " {
		t.Fatalf("after killWord: %q", e.value())
	}
	e.undoEdit()
	if e.value() != "hello world" {
		t.Fatalf("after undo killWord: %q", e.value())
	}
	e.undoEdit()
	if e.value() != "hello " {
		t.Fatalf("after undo world: %q", e.value())
	}
	e.undoEdit()
	if e.value() != "hello" {
		t.Fatalf("after undo space: %q", e.value())
	}
	e.undoEdit()
	if e.value() != "" {
		t.Fatalf("after undo hello: %q", e.value())
	}
	// Undo on empty stack is a safe no-op.
	e.undoEdit()
	if e.value() != "" {
		t.Fatalf("unexpected change: %q", e.value())
	}
}

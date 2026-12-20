package tui

import (
	"slices"
	"strings"
	"unicode"
)

var editorInputReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "    ")

// maxHistory bounds the in-memory input history.
const maxHistory = 500

// maxUndo bounds the editor undo stack.
const maxUndo = 100

type undoEntry struct {
	buf []rune
	pos int
}

// editor is a small multi-line text editor with history and undo.
type editor struct {
	buf        []rune
	pos        int // cursor index into buf
	history    []string
	hIdx       int    // == len(history) when not browsing
	draft      string // input saved while browsing history
	scroll     int
	undo       []undoEntry
	coalescing bool // true when last edit was a single non-space rune insert
}

func (e *editor) pushUndo() {
	e.undo = append(e.undo, undoEntry{buf: slices.Clone(e.buf), pos: e.pos})
	if len(e.undo) > maxUndo {
		e.undo = e.undo[len(e.undo)-maxUndo:]
	}
}

func (e *editor) undoEdit() {
	if len(e.undo) == 0 {
		return
	}
	snap := e.undo[len(e.undo)-1]
	e.undo = e.undo[:len(e.undo)-1]
	e.buf, e.pos = snap.buf, snap.pos
	e.coalescing = false
}

func (e *editor) value() string { return string(e.buf) }
func (e *editor) empty() bool   { return len(e.buf) == 0 }

func (e *editor) set(s string) {
	e.buf = []rune(s)
	e.pos = len(e.buf)
	e.coalescing = false
}

func (e *editor) reset() {
	e.buf, e.pos = nil, 0
	e.hIdx = len(e.history)
	e.draft = ""
	e.scroll = 0
	e.undo = nil
	e.coalescing = false
}

// take returns the current value, records it in history and clears the editor.
func (e *editor) take() string {
	v := e.value()
	if strings.TrimSpace(v) != "" && (len(e.history) == 0 || e.history[len(e.history)-1] != v) {
		e.history = append(e.history, v)
		if len(e.history) > maxHistory {
			e.history = e.history[len(e.history)-maxHistory:]
		}
	}
	e.reset()
	return v
}

func (e *editor) insert(s string) {
	rs := []rune(editorInputReplacer.Replace(s))
	if len(rs) == 0 {
		return
	}
	singleWord := len(rs) == 1 && !unicode.IsSpace(rs[0])
	if !singleWord || !e.coalescing {
		e.pushUndo()
	}
	e.coalescing = singleWord
	e.buf = slices.Insert(e.buf, e.pos, rs...)
	e.pos += len(rs)
}

func (e *editor) backspace() {
	if e.pos > 0 {
		e.pushUndo()
		e.coalescing = false
		e.buf = slices.Delete(e.buf, e.pos-1, e.pos)
		e.pos--
	}
}

func (e *editor) deleteForward() {
	if e.pos < len(e.buf) {
		e.pushUndo()
		e.coalescing = false
		e.buf = slices.Delete(e.buf, e.pos, e.pos+1)
	}
}

func (e *editor) left() {
	if e.pos > 0 {
		e.pos--
		e.coalescing = false
	}
}

func (e *editor) right() {
	if e.pos < len(e.buf) {
		e.pos++
		e.coalescing = false
	}
}

// lineStart and lineEnd return the bounds of the logical line around pos.
func (e *editor) lineStart(pos int) int {
	for pos > 0 && e.buf[pos-1] != '\n' {
		pos--
	}
	return pos
}

func (e *editor) lineEnd(pos int) int {
	for pos < len(e.buf) && e.buf[pos] != '\n' {
		pos++
	}
	return pos
}

func (e *editor) home() { e.pos = e.lineStart(e.pos); e.coalescing = false }
func (e *editor) end()  { e.pos = e.lineEnd(e.pos); e.coalescing = false }

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

func (e *editor) wordLeftPos() int {
	p := e.pos
	for p > 0 && !isWordRune(e.buf[p-1]) {
		p--
	}
	for p > 0 && isWordRune(e.buf[p-1]) {
		p--
	}
	return p
}

func (e *editor) wordRightPos() int {
	p := e.pos
	for p < len(e.buf) && !isWordRune(e.buf[p]) {
		p++
	}
	for p < len(e.buf) && isWordRune(e.buf[p]) {
		p++
	}
	return p
}

func (e *editor) wordLeft()  { e.pos = e.wordLeftPos(); e.coalescing = false }
func (e *editor) wordRight() { e.pos = e.wordRightPos(); e.coalescing = false }

// killWord deletes the word before the cursor (Ctrl+W, Alt+Backspace).
func (e *editor) killWord() {
	p := e.wordLeftPos()
	if p == e.pos {
		return
	}
	e.pushUndo()
	e.coalescing = false
	e.buf = slices.Delete(e.buf, p, e.pos)
	e.pos = p
}

// killWordForward deletes the word after the cursor (Alt+D).
func (e *editor) killWordForward() {
	p := e.wordRightPos()
	if p == e.pos {
		return
	}
	e.pushUndo()
	e.coalescing = false
	e.buf = slices.Delete(e.buf, e.pos, p)
}

// killToStart deletes from the start of the line to the cursor (Ctrl+U).
func (e *editor) killToStart() {
	s := e.lineStart(e.pos)
	if s == e.pos && s > 0 { // at line start: join with the previous line
		s--
	}
	if s == e.pos {
		return
	}
	e.pushUndo()
	e.coalescing = false
	e.buf = slices.Delete(e.buf, s, e.pos)
	e.pos = s
}

// killToEnd deletes from the cursor to the end of the line (Ctrl+K).
func (e *editor) killToEnd() {
	end := e.lineEnd(e.pos)
	if end == e.pos && end < len(e.buf) { // at line end: join with the next line
		end++
	}
	if end == e.pos {
		return
	}
	e.pushUndo()
	e.coalescing = false
	e.buf = slices.Delete(e.buf, e.pos, end)
}

// histPrev and histNext browse history, saving the current draft.
func (e *editor) histPrev() {
	if e.hIdx == 0 || len(e.history) == 0 {
		return
	}
	if e.hIdx == len(e.history) {
		e.draft = e.value()
	}
	e.hIdx--
	e.set(e.history[e.hIdx])
}

func (e *editor) histNext() {
	if e.hIdx >= len(e.history) {
		return
	}
	e.hIdx++
	if e.hIdx == len(e.history) {
		e.set(e.draft)
		return
	}
	e.set(e.history[e.hIdx])
}

type editorRow struct {
	start, end int
	wrapped    bool
}

func (e *editor) layout(avail int) (rows []editorRow, curX, curY int) {
	start, col := 0, 0
	for i, r := range e.buf {
		if r == '\n' {
			rows = append(rows, editorRow{start: start, end: i})
			start, col = i+1, 0
			continue
		}
		w := runeWidth(r)
		if col+w > avail && col > 0 {
			rows = append(rows, editorRow{start: start, end: i, wrapped: true})
			start, col = i, 0
		}
		col += w
	}
	end := len(e.buf)
	if e.pos == end && col >= avail {
		rows = append(rows, editorRow{start: start, end: end, wrapped: true})
		start = end
	}
	rows = append(rows, editorRow{start: start, end: end})
	for i, row := range rows {
		if e.pos < row.end || (e.pos == row.end && !row.wrapped) {
			return rows, min(textWidth(string(e.buf[row.start:e.pos])), avail-1), i
		}
	}
	return rows, 0, len(rows) - 1
}

// moveRow follows the same visual lines that are drawn. The caller can use
// history when movement would leave the first or last row.
func (e *editor) moveRow(delta, promptWidth, width int) bool {
	rows, x, y := e.layout(max(width-promptWidth, 1))
	if y+delta < 0 || y+delta >= len(rows) {
		return false
	}
	row := rows[y+delta]
	end := row.end
	if row.wrapped {
		end--
	}
	e.pos = row.start
	for e.pos < end {
		w := runeWidth(e.buf[e.pos])
		if w > x {
			break
		}
		x -= w
		e.pos++
	}
	return true
}

func (e *editor) render(promptWidth, width, maxRows int) (rows []string, curX, curY, start, total int) {
	avail := max(width-promptWidth, 1)
	layout, x, y := e.layout(avail)
	e.scroll = clampScroll(e.scroll, y, maxRows, len(layout))
	end := min(len(layout), e.scroll+maxRows)
	for _, row := range layout[e.scroll:end] {
		rows = append(rows, truncate(string(e.buf[row.start:row.end]), avail))
	}
	return rows, x + promptWidth, y - e.scroll, e.scroll, len(layout)
}

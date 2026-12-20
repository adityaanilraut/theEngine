// Package ui handles terminal input and output.
package ui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

// UI writes assistant text to stdout and status lines to stderr, and reads
// user input through a single stdin reader shared by prompts and approvals.
type UI struct {
	mu        sync.Mutex
	color     bool
	midLine   bool // stdout ends without a newline
	midReason bool // stderr reasoning stream ends without a newline
	lines     chan string
	inputDone chan struct{}
	startOnce sync.Once

	modeMu      sync.Mutex
	approval    chan string
	busyHandler func(string)
	queueCounts [2]int
}

func New() *UI {
	return &UI{color: IsTerminal(os.Stderr) && os.Getenv("NO_COLOR") == ""}
}

func IsTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func (u *UI) paint(code, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (u *UI) Text(s string) {
	if s == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endReason()
	os.Stdout.WriteString(s)
	u.midLine = !strings.HasSuffix(s, "\n")
}

// Reasoning streams dimmed reasoning_content deltas to stderr so reasoning
// models show live progress without polluting assistant stdout.
func (u *UI) Reasoning(s string) {
	if s == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endLine()
	if !u.midReason {
		os.Stderr.WriteString(u.paint("2", "┄ "))
	}
	os.Stderr.WriteString(u.paint("2", s))
	u.midReason = !strings.HasSuffix(s, "\n")
}

func (u *UI) Log(s string)   { u.print("2", s) }
func (u *UI) Error(s string) { u.print("31", s) }

func (u *UI) print(code, s string) {
	s = textutil.TerminalText(s)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endLine()
	u.endReason()
	if code == "2" && IsDiffLog(s) {
		for line := range strings.SplitSeq(s, "\n") {
			fmt.Fprintln(os.Stderr, u.paint(DiffColor(line, code), line))
		}
		return
	}
	fmt.Fprintln(os.Stderr, u.paint(code, s))
}

// Status is a no-op: the plain UI has no persistent status line.
func (u *UI) Status(Status) {}

func (u *UI) UpdateQueue(steering, followUps []string, settled bool) {
	var added []string
	u.modeMu.Lock()
	if settled {
		u.queueCounts = [2]int{}
	} else {
		for i, queue := range [][]string{steering, followUps} {
			label := [2]string{"steering", "queued follow-up"}[i]
			for _, line := range queue[min(len(queue), u.queueCounts[i]):] {
				added = append(added, "  ["+label+"] "+textutil.OneLine(line, 80))
			}
			u.queueCounts[i] = len(queue)
		}
	}
	u.modeMu.Unlock()
	if settled {
		u.RestoreInput(slices.Concat(steering, followUps))
	}
	for _, line := range added {
		u.Log(line)
	}
}

// The plain frontend cannot prefill the terminal's line editor.
func (u *UI) RestoreInput(lines []string) {
	for _, line := range lines {
		u.Log("Unsent input: " + line)
	}
}

func (u *UI) EndTurn() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endLine()
	u.endReason()
}

func (u *UI) endLine() {
	if u.midLine {
		os.Stdout.WriteString("\n")
		u.midLine = false
	}
}

func (u *UI) endReason() {
	if u.midReason {
		os.Stderr.WriteString("\n")
		u.midReason = false
	}
}

// StartInput begins reading stdin; call it once before Input or Ask.
func (u *UI) StartInput() {
	u.startOnce.Do(func() {
		u.lines = make(chan string, 16)
		u.inputDone = make(chan struct{})
		go func() {
			defer close(u.inputDone)
			defer close(u.lines)
			r := bufio.NewReader(os.Stdin)
			for {
				line, err := r.ReadString('\n')
				if line != "" {
					u.submit(strings.TrimRight(line, "\r\n"))
				}
				if err != nil {
					return
				}
			}
		}()
	})
}

func (u *UI) submit(line string) {
	u.modeMu.Lock()
	approval, handler := u.approval, u.busyHandler
	u.modeMu.Unlock()
	switch {
	case approval != nil:
		select {
		case approval <- line:
		default:
		}
	case handler != nil:
		handler(line)
	default:
		u.lines <- line
	}
}

// SetBusyHandler routes stdin lines to fn while an agent turn is running
// (except while Ask is waiting for a permission prompt answer). Call the
// returned stop function when the turn finishes.
func (u *UI) SetBusyHandler(fn func(string)) func() {
	u.modeMu.Lock()
	u.busyHandler = fn
	u.modeMu.Unlock()
	return func() {
		u.modeMu.Lock()
		u.busyHandler = nil
		u.modeMu.Unlock()
	}
}

// Input reads one message; lines ending in a backslash continue it.
func (u *UI) Input(prompt string) (string, bool) {
	line, ok, _ := u.InputUntil(prompt, time.Time{})
	return line, ok
}

func (u *UI) InputUntil(prompt string, until time.Time) (string, bool, bool) {
	var alarm <-chan time.Time
	if !until.IsZero() {
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		alarm = timer.C
	}
	var parts []string
	for {
		u.mu.Lock()
		u.endReason()
		fmt.Fprint(os.Stderr, u.paint("36;1", prompt))
		u.mu.Unlock()
		var line string
		var ok bool
		select {
		case line, ok = <-u.lines:
			alarm = nil
		case <-alarm:
			return "", true, true
		}
		if !ok {
			return strings.Join(parts, "\n"), len(parts) > 0, false
		}
		if s, more := strings.CutSuffix(line, "\\"); more {
			parts, prompt = append(parts, s), "… "
			continue
		}
		return strings.Join(append(parts, line), "\n"), true, false
	}
}

func (u *UI) Ask(ctx context.Context, request permissions.Request) (string, error) {
	if u.lines == nil {
		return "", errors.New("input not started")
	}
	// Discard any line typed ahead while output was streaming so it cannot
	// accidentally answer or deny the permission prompt.
	for draining := true; draining; {
		select {
		case _, ok := <-u.lines:
			if !ok {
				return "", io.EOF
			}
		default:
			draining = false
		}
	}
	u.mu.Lock()
	u.endLine()
	u.endReason()
	reply := make(chan string, 1)
	u.modeMu.Lock()
	u.approval = reply
	tool := textutil.OneLine(request.Tool, 80)
	if request.Question != "" {
		fmt.Fprintln(os.Stderr, u.paint("33", textutil.TerminalText(request.Question)))
		fmt.Fprint(os.Stderr, "Answer (blank to skip) > ")
	} else {
		fmt.Fprintln(os.Stderr, u.paint("33", "Approve "+tool+"?"))
		if preview := request.CommandPreview(); preview != "" {
			fmt.Fprintln(os.Stderr, textutil.TerminalText(preview))
		}
		fmt.Fprintln(os.Stderr, textutil.TerminalText(request.Details()))
		tool = textutil.OneLine(request.ApprovalScope(), 120)
		fmt.Fprintf(os.Stderr, "[y] allow once · [n] deny · [a] allow %s until exit · or type feedback\n> ", tool)
	}
	u.modeMu.Unlock()
	u.mu.Unlock()
	defer func() {
		u.modeMu.Lock()
		u.approval = nil
		u.modeMu.Unlock()
	}()
	select {
	case line := <-reply:
		return line, ctx.Err()
	case <-u.inputDone:
		select {
		case line := <-reply:
			return line, ctx.Err()
		default:
			return "", io.EOF
		}
	case <-ctx.Done():
		u.mu.Lock()
		fmt.Fprintln(os.Stderr)
		u.mu.Unlock()
		return "", ctx.Err()
	}
}

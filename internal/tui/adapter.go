package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

// sink is the part of *tea.Program the adapter uses; tests fake it.
type sink interface {
	Println(args ...any)
	Send(msg tea.Msg)
}

type eventKind int

const (
	evSubmit eventKind = iota
	evInterrupt
	evTogglePlan
	evCycleThinking
)

// event is sent by the model to the adapter's dispatcher goroutine. The
// model never calls app code directly: Program.Send blocks while Update is
// running, so a callback that logs from inside Update would deadlock.
type event struct {
	kind    eventKind
	text    string
	handler func(string)
}

// Adapter implements ui.Frontend on top of a Bubble Tea program. Finished
// lines go to terminal scrollback with Program.Println (ordered, serialised by
// mu); unfinished state is sent to the model and drawn in the live region.
type Adapter struct {
	p     sink
	st    styler
	width atomic.Int32

	mu     sync.Mutex // serialises output so lines stay in order
	text   string     // unfinished assistant line
	reason string     // unfinished reasoning line
	md     mdState
	answer bool
	reads  readGroup

	inputs chan event // idle submissions and shortcuts, in order
	events chan event // model → dispatcher

	cbMu            sync.Mutex
	onInterrupt     func() bool
	onForceQuit     func()
	onTogglePlan    func()
	onCycleThinking func()

	done      chan struct{} // closed when the program has exited
	closeOnce sync.Once
}

var _ ui.Frontend = (*Adapter)(nil)

func newAdapter(color bool) *Adapter {
	return &Adapter{
		st:     styler{color: color},
		inputs: make(chan event, 16),
		events: make(chan event, 64),
		done:   make(chan struct{}),
	}
}

// Bind connects app callbacks once the app exists: interrupt cancels the
// running turn (reporting false when idle), forceQuit terminates the process
// if a quit requested mid-turn does not finish unwinding, and commands feed
// Tab completion.
func (a *Adapter) Bind(interrupt func() bool, forceQuit func(), commands []ui.Command) {
	a.cbMu.Lock()
	a.onInterrupt, a.onForceQuit = interrupt, forceQuit
	a.cbMu.Unlock()
	a.send(commandsMsg(commands))
}

// SetShortcuts binds idle actions handled by the app input loop.
func (a *Adapter) SetShortcuts(mode, thinking func()) {
	a.cbMu.Lock()
	a.onTogglePlan, a.onCycleThinking = mode, thinking
	a.cbMu.Unlock()
}

func (a *Adapter) exited() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

func (a *Adapter) send(msg tea.Msg) {
	if !a.exited() {
		a.p.Send(msg)
	}
}

// println writes one block to scrollback; callers hold mu. After the program
// exits it falls back to plain stderr so late messages are not lost.
func (a *Adapter) println(s string) {
	if a.exited() {
		fmt.Fprintln(os.Stderr, s)
		return
	}
	if s == "" {
		s = " " // the renderer drops empty prints
	}
	a.p.Println(s)
	// Work around Bubble Tea v2.4.1 insertAbove leaving the cursor at (0, 0)
	// above the inline frame when redraw is false.
	a.send(cursorSyncMsg{})
}

func (a *Adapter) sendPartialLocked() {
	a.send(partialMsg(a.text))
}

func (a *Adapter) flushTextLocked() bool {
	if a.text == "" {
		return false
	}
	a.println(a.st.markdown(a.text, &a.md))
	a.text = ""
	return true
}

func (a *Adapter) flushReasonLocked() bool {
	if a.reason == "" {
		return false
	}
	a.println(a.st.paint(sgrDim, "Thinking · Ctrl+T details"))
	a.send(reasoningMsg(a.reason))
	a.reason = ""
	return true
}

// Text streams assistant text: completed lines go to scrollback with light
// Markdown styling, the unfinished tail is shown live.
func (a *Adapter) Text(s string) {
	if s == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushReadsLocked()
	a.flushReasonLocked()
	if !a.answer {
		a.println("\n" + a.st.paint(sgrBold, "Assistant"))
		a.answer = true
	}
	a.text += terminalText(s)
	var out []string
	for {
		i := strings.IndexByte(a.text, '\n')
		if i < 0 {
			break
		}
		out = append(out, a.st.markdown(a.text[:i], &a.md))
		a.text = a.text[i+1:]
	}
	if len(out) > 0 {
		a.println(strings.Join(out, "\n"))
	}
	a.sendPartialLocked()
}

// Reasoning stays available to inspect without filling the transcript.
func (a *Adapter) Reasoning(s string) {
	if s == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushReadsLocked()
	if a.flushTextLocked() {
		a.sendPartialLocked()
	}
	if len(a.reason) < 30000 {
		a.reason = textutil.Truncate(a.reason+terminalText(s), 30000)
		a.send(reasoningMsg(a.reason))
	}
}

func (a *Adapter) flushPartialsLocked() {
	a.flushReadsLocked()
	t := a.flushTextLocked()
	r := a.flushReasonLocked()
	if t || r {
		a.sendPartialLocked()
	}
}

func (a *Adapter) Log(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushPartialsLocked()
	s = terminalText(s)
	if ui.IsDiffLog(s) {
		a.println(a.paintLinesWith(s, func(line string) string { return ui.DiffColor(line, sgrDim) }))
		return
	}
	a.println(a.paintLines(sgrDim, s))
}

func (a *Adapter) Error(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushPartialsLocked()
	a.println(a.paintLines(sgrRed, terminalText(s)))
}

// paintLines paints each line separately so styles survive line breaks.
func (a *Adapter) paintLines(code, s string) string {
	return a.paintLinesWith(s, func(string) string { return code })
}

func (a *Adapter) paintLinesWith(s string, color func(string) string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = a.st.paint(color(line), line)
	}
	return strings.Join(lines, "\n")
}

func (a *Adapter) EndTurn() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushPartialsLocked()
	a.md = mdState{}
	a.answer = false
}

// echo records a submitted message in scrollback.
func (a *Adapter) echo(prompt, line string) {
	line = terminalText(line)
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "!") {
		a.turnBlock("You", line)
		return
	}
	if text, ok := strings.CutPrefix(trimmed, "/queue "); ok {
		a.turnBlock("You", text)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushPartialsLocked()
	pad := strings.Repeat(" ", textWidth(prompt))
	lines := strings.Split(line, "\n")
	for i, l := range lines {
		if i == 0 {
			lines[i] = a.st.paint(sgrPrompt, prompt) + l
		} else {
			lines[i] = pad + l
		}
	}
	a.println(strings.Join(lines, "\n"))
}

// StartInput is a no-op: the Bubble Tea program owns stdin.
func (a *Adapter) StartInput() {}

// Input blocks until the user submits a message, or reports false once the
// program has exited (Ctrl-D, Ctrl-C when idle).
func (a *Adapter) Input(prompt string) (string, bool) {
	line, open, _ := a.InputUntil(prompt, time.Time{})
	return line, open
}

func (a *Adapter) InputUntil(prompt string, until time.Time) (string, bool, bool) {
	var alarm <-chan time.Time
	if !until.IsZero() {
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		alarm = timer.C
	}
	a.send(promptMsg(prompt))
	select {
	case ev := <-a.inputs:
		// Run shortcuts on the app loop so they cannot race a turn or a
		// session change. Empty input makes the loop recheck schedules.
		a.cbMu.Lock()
		mode, thinking := a.onTogglePlan, a.onCycleThinking
		a.cbMu.Unlock()
		switch {
		case ev.kind == evTogglePlan && mode != nil:
			mode()
		case ev.kind == evCycleThinking && thinking != nil:
			thinking()
		}
		return ev.text, true, false
	case <-alarm:
		return "", true, true
	case <-a.done:
		return "", false, false
	}
}

// Ask shows an approval prompt and returns the answer, which the permission
// layer interprets (y, n, a, or free-form feedback).
func (a *Adapter) Ask(ctx context.Context, request permissions.Request) (string, error) {
	if a.exited() {
		return "", io.EOF
	}
	a.mu.Lock()
	a.flushPartialsLocked()
	a.mu.Unlock()
	reply := make(chan string, 1)
	a.send(askMsg{request: request, reply: reply})
	select {
	case ans := <-reply:
		if request.Question != "" {
			return ans, ctx.Err()
		}
		a.mu.Lock()
		shown := "Denied"
		switch ans {
		case "y":
			shown = "Allowed once"
		case "a":
			shown = "Allowed " + textutil.OneLine(request.ApprovalScope(), 120) + " until exit"
		case "n", "":
		default:
			shown = "Denied with feedback"
		}
		if ans != "a" {
			shown += " · " + textutil.OneLine(request.Tool, 80)
		}
		a.println(a.st.paint(sgrYellow, shown))
		a.mu.Unlock()
		return ans, nil
	case <-ctx.Done():
		a.send(askCancelMsg{reply: reply})
		return "", ctx.Err()
	case <-a.done:
		return "", io.EOF
	}
}

// SetBusyHandler routes submitted input to fn while a turn runs and shows
// the working spinner. The returned function restores idle mode.
func (a *Adapter) SetBusyHandler(fn func(string)) func() {
	a.send(busyMsg(fn))
	return func() { a.send(busyMsg(nil)) }
}

func (a *Adapter) Status(s ui.Status) { a.send(statusMsg(s)) }

func (a *Adapter) UpdateQueue(steering, followUps []string, settled bool) {
	if !settled {
		a.send(queueMsg{steering: steering, followUps: followUps})
		return
	}
	a.send(queueMsg{})
	a.RestoreInput(slices.Concat(steering, followUps))
}

func (a *Adapter) RestoreInput(lines []string) {
	if len(lines) == 0 {
		return
	}
	a.send(restoreInputMsg(lines))
	if len(lines) == 1 {
		a.Log("  Returned one unsent message to the editor")
	} else {
		a.Log(fmt.Sprintf("  Returned %d unsent messages to the editor", len(lines)))
	}
}

// dispatch handles model events outside the Bubble Tea event loop.
func (a *Adapter) dispatch() {
	for {
		select {
		case <-a.done:
			return
		case ev := <-a.events:
			switch ev.kind {
			case evSubmit:
				a.submit(ev.text, ev.handler)
			case evInterrupt:
				a.interrupt()
			case evTogglePlan, evCycleThinking:
				a.enqueue(ev)
			}
		}
	}
}

func (a *Adapter) submit(line string, handler func(string)) {
	if handler != nil {
		handler(line)
		return
	}
	a.echo(defaultPrompt, line)
	a.enqueue(event{kind: evSubmit, text: line})
}

func (a *Adapter) enqueue(ev event) {
	select {
	case a.inputs <- ev:
	case <-a.done:
	}
}

// interrupt cancels the running turn; when nothing is running (or a cancel
// is already unwinding) it quits instead, like a second Ctrl-C.
func (a *Adapter) interrupt() {
	a.cbMu.Lock()
	fn, force := a.onInterrupt, a.onForceQuit
	a.cbMu.Unlock()
	if fn != nil && fn() {
		return
	}
	a.quit()
	if force != nil {
		go func() {
			<-a.done
			time.Sleep(3 * time.Second) // give the app time to exit cleanly
			force()
		}()
	}
}

// quit clears the live region and stops the program.
func (a *Adapter) quit() {
	a.send(quittingMsg{})
	a.send(tea.QuitMsg{})
}

// Close flushes pending output, stops the program and waits until the
// terminal is restored. It is safe to call more than once.
func (a *Adapter) Close() {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.flushPartialsLocked()
		a.mu.Unlock()
		a.quit()
		select {
		case <-a.done:
		case <-time.After(2 * time.Second):
		}
	})
}

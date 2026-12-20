// Package tui is the interactive Bubble Tea terminal UI. It renders inline:
// finished output goes to normal terminal scrollback and only a small live
// region (streaming line, status, input editor) is redrawn.
package tui

import (
	"context"
	"os"

	tea "charm.land/bubbletea/v2"
)

// New starts the Bubble Tea program on stderr and returns its adapter. Call
// Bind once the app exists and Close before the process exits.
func New() *Adapter {
	color := os.Getenv("NO_COLOR") == ""
	a := newAdapter(color)
	ctx, cancel := context.WithCancel(context.Background())
	p := tea.NewProgram(newModel(a, color), tea.WithOutput(os.Stderr), tea.WithContext(ctx))
	a.p = p
	go func() {
		_, _ = p.Run()
		close(a.done)
		cancel() // makes any late Send a no-op even if Run failed early
	}()
	go a.dispatch()
	return a
}

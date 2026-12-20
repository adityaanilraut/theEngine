// Package tui is the interactive Bubble Tea terminal UI. It renders inline:
// finished output goes to normal terminal scrollback and only a small live
// region (streaming line, status, input editor) is redrawn.
package tui

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/config"
)

// New starts the Bubble Tea program on stderr and returns its adapter. Call
// Bind once the app exists and Close before the process exits.
func New() *Adapter {
	color := os.Getenv("NO_COLOR") == ""
	a := newAdapter(color)
	m := newModel(a, color)
	if dir, err := os.Getwd(); err == nil && os.Getenv("THEENGINE_NO_HISTORY") != "1" {
		m.loadHistory(filepath.Join(config.HomeDir(), "histories", fmt.Sprintf("%x.jsonl", sha256.Sum256([]byte(dir)))))
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := tea.NewProgram(m, tea.WithOutput(os.Stderr), tea.WithContext(ctx))
	a.p = p
	go func() {
		_, _ = p.Run()
		close(a.done)
		cancel() // makes any late Send a no-op even if Run failed early
	}()
	go a.dispatch()
	return a
}

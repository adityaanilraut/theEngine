package app

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"unicode/utf8"
)

var clipboardWriter = writeClipboard

func writeClipboard(text string) error {
	var candidates [][]string
	switch runtime.GOOS {
	case "darwin":
		candidates = [][]string{{"pbcopy"}}
	case "windows":
		candidates = [][]string{{"clip.exe"}}
	default:
		candidates = [][]string{
			{"wl-copy"},
			{"xclip", "-selection", "clipboard"},
			{"xsel", "--clipboard", "--input"},
		}
	}
	var lastErr error
	for _, cmd := range candidates {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Stdin = strings.NewReader(text)
		if lastErr = c.Run(); lastErr == nil {
			return nil
		}
	}
	return fmt.Errorf("clipboard unavailable: %w", lastErr)
}

func (app *App) lastAssistantText() string {
	for i := len(app.agent.Messages) - 1; i >= 0; i-- {
		m := app.agent.Messages[i]
		if m.Role == "assistant" && strings.TrimSpace(m.Content) != "" {
			return m.Content
		}
	}
	if app.sess != nil {
		for i := len(app.sess.History) - 1; i >= 0; i-- {
			m := app.sess.History[i]
			if m.Role == "assistant" && strings.TrimSpace(m.Content) != "" {
				return m.Content
			}
		}
	}
	return ""
}

func (app *App) copyCommand(arg string) {
	var (
		label string
		text  string
	)
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "", "last":
		label = "last response"
		text = app.lastAssistantText()
		if text == "" {
			app.ui.Error("No assistant response to copy")
			return
		}
	case "diff":
		label = "latest diff"
		diff, err := app.files.FullDiff()
		if err != nil {
			app.ui.Error(err.Error())
			return
		}
		text = diff
	case "plan":
		label = "saved plan"
		if strings.TrimSpace(app.sess.Plan) == "" {
			app.ui.Error("No saved plan to copy")
			return
		}
		text = app.sess.Plan
	default:
		app.ui.Error("usage: /copy [last|diff|plan]")
		return
	}
	if err := clipboardWriter(text); err != nil {
		app.ui.Error(err.Error())
		return
	}
	app.ui.Log(fmt.Sprintf("Copied %s (%d chars)", label, utf8.RuneCountInString(text)))
}

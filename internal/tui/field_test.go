package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestSecretFieldNeverSubmitsOrEchoes(t *testing.T) {
	for _, end := range []string{"enter", "esc", "ctrl+c"} {
		m, a := newTestModel()
		m.historyPath = filepath.Join(t.TempDir(), "history")
		m.ed.set("draft")
		reply := make(chan string, 1)
		m.Update(fieldMsg{title: "API key", secret: true, reply: reply})
		typeText(m, "key-")
		m.Update(tea.PasteMsg{Content: "private-value\n"})
		press(m, "tab")
		if got := m.View().Content; strings.Contains(got, "key-") || strings.Contains(got, "private") || !strings.Contains(got, "•••") {
			t.Fatal("key exposed or missing mask")
		}
		press(m, end)
		value, ok := <-reply
		if ok != (end == "enter") || ok && value != "key-private-value" {
			t.Fatal("incorrect field result")
		}
		if m.field != nil || len(m.ed.history) != 0 || m.ed.value() != "draft" || len(a.events) != 0 {
			t.Fatal("leaked to normal input")
		}
		if _, err := os.Stat(m.historyPath); !os.IsNotExist(err) {
			t.Fatal("wrote history")
		}
	}
}

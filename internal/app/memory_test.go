package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/session"
)

func TestProjectMemory(t *testing.T) {
	const note = "Use the fixture adapter for payments"
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		if strings.Contains(req.Messages[0].Content, note) != (n <= 3) {
			t.Errorf("unexpected notes in request %d", n)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	a.command("/memory add " + note)
	a.command("/memory add " + note)
	if len(a.memory.notes) != 1 {
		t.Fatal("duplicate note")
	}
	if err := a.Turn("first"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(config.HomeDir(), "sessions", a.sess.ID+".json"))
	if err != nil || strings.Contains(string(data), note) {
		t.Fatal("note copied to chat file", err)
	}
	a.command("/new")
	if err := a.Turn("second"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.delegate(t.Context(), delegation{Prompt: "child", ReadOnly: true}, nil); err != nil {
		t.Fatal(err)
	}
	a.command("/memory remove 1")
	if err := a.Turn("third"); err != nil {
		t.Fatal(err)
	}
	a.command("/memory add " + note)
	if err := a.Load(session.New(t.TempDir(), "fixture")); err != nil {
		t.Fatal(err)
	}
	if err := a.Turn("different project"); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryRejectsSecretsAndStaleRemoval(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	one := projectMemory{path: memoryPath(t.TempDir())}
	if err := one.command("add api_key=example"); err == nil {
		t.Fatal("saved credential")
	}
	if err := one.command("add first"); err != nil {
		t.Fatal(err)
	}
	two := projectMemory{path: one.path}
	if err := two.command("add second"); err != nil {
		t.Fatal(err)
	}
	if err := one.command("remove 1"); err == nil {
		t.Fatal("removed from stale list")
	}
	if err := one.load(); err != nil || len(one.notes) != 2 {
		t.Fatal("lost notes", err)
	}
}

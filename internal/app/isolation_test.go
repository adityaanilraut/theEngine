package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
)

func TestCheckpointRewind(t *testing.T) {
	a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "shell", "bash", `{"command":"echo edited > dirty; echo new > added; rm removed"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	write := func(name, s string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("dirty", "user")
	write("removed", "old")
	if err := a.Turn("change"); err != nil {
		t.Fatal(err)
	}
	if len(a.points()) != 1 {
		t.Fatal(a.points())
	}
	id := strings.TrimSuffix(filepath.Base(a.points()[0]), ".json")
	write("dirty", "manual")
	if err := a.rewind(id); err == nil {
		t.Fatal("did not detect manual edit")
	}
	write("dirty", "edited\n")
	if err := a.rewind(id); err != nil {
		t.Fatal(err)
	}
	if len(a.agent.Messages) != 1 {
		t.Fatal("unexpected conversation")
	}
	for path, want := range map[string]string{"dirty": "user", "removed": "old"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatal(path, string(b), err)
		}
	}
	if _, err := os.Stat("added"); !os.IsNotExist(err) {
		t.Fatal("new file not removed")
	}
}

func TestWorktreeRoundTrip(t *testing.T) {
	a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "file", "write", `{"path":"child.txt","content":"child"}`))
		case 2:
			return llmtest.SSE(llmtest.ToolDelta(0, "shell", "bash", `{"command":"cat child.txt > shell.txt"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	initRepo(t, a)
	a.cfg.Verify = []string{"test -f shell.txt"}
	if _, err := a.delegate(t.Context(), delegation{Isolate: true, Prompt: "write"}, nil); err != nil {
		t.Fatal(err)
	}
	children := a.sess.Children()
	if len(children) != 1 || children[0].WorktreeBase == "" {
		t.Fatal(children)
	}
	id := children[0].ID
	if _, err := os.Stat("child.txt"); !os.IsNotExist(err) {
		t.Fatal("parent changed")
	}
	if err := a.worktrees("apply " + id); err == nil {
		t.Fatal("applied without review")
	}
	if err := a.worktrees("diff " + id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("child.txt", []byte("parent"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.worktrees("apply " + id); err == nil {
		t.Fatal("missed conflict")
	}
	if err := os.Remove("child.txt"); err != nil {
		t.Fatal(err)
	}
	if err := a.worktrees("apply " + id); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile("shell.txt"); err != nil || string(b) != "child" {
		t.Fatal(string(b), err)
	}
	if _, err := os.Stat(treePath(id)); !os.IsNotExist(err) {
		t.Fatal("worktree still exists")
	}
}

func TestParallelWorktrees(t *testing.T) {
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	a := workflowApp(t, func(_ int, req llm.ChatRequest) string {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" {
			ready <- struct{}{}
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				t.Error("agents did not overlap")
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "write", "write", fmt.Sprintf(`{"path":"shared.txt","content":%q}`, last.Content)))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	initRepo(t, a)
	for _, prompt := range []string{"first", "second"} {
		if _, err := a.delegate(t.Context(), delegation{Isolate: true, Background: true, Prompt: prompt}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("agent did not start")
		}
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for a.jobs.RunningAfter(0) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	seen := map[string]bool{}
	for _, child := range a.sess.Children() {
		data, err := os.ReadFile(filepath.Join(treePath(child.ID), "shared.txt"))
		if err != nil {
			t.Fatal(err)
		}
		seen[string(data)] = true
		if err = a.worktrees("discard " + child.ID); err != nil {
			t.Fatal(err)
		}
	}
	if !seen["first"] || !seen["second"] {
		t.Fatal(seen)
	}
}

func initRepo(t *testing.T, a *App) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "base"}} {
		if _, err := gitRun(a.sess.Dir, "", nil, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMultiTurnRewind(t *testing.T) {
	a := workflowApp(t, func(_ int, _ llm.ChatRequest) string { return llmtest.SSE(llmtest.TextDelta("done")) })
	a.runShellEscape("echo one > shared; echo temp > ephemeral", false)
	if len(a.points()) != 1 {
		t.Fatal(a.points())
	}
	id := strings.TrimSuffix(filepath.Base(a.points()[0]), ".json")
	a.runShellEscape("echo two > shared; rm ephemeral", false)
	if err := a.rewind(id + " chat"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile("shared"); err != nil || string(data) != "two\n" {
		t.Fatal(string(data), err)
	}
	if err := a.rewind(id + " files"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("shared"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
)

func rewindOnlyPoint(t *testing.T, a *App) {
	t.Helper()
	points := a.points()
	if len(points) != 1 {
		t.Fatalf("expected one checkpoint, got %v", points)
	}
	if err := a.rewind(strings.TrimSuffix(filepath.Base(points[0]), ".json")); err != nil {
		t.Fatal(err)
	}
}

func checkpointFile(t *testing.T, name, want string) {
	t.Helper()
	if got, err := os.ReadFile(name); err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
	}
}

func TestCheckpointNativeParallelOversizedWorkspace(t *testing.T) {
	a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "a", "edit_file", `{"path":"dirty","old_string":"old","new_string":"mid"}`),
				llmtest.ToolDelta(1, "b", "write_file", `{"path":"added","content":"new"}`),
				llmtest.ToolDelta(2, "c", "write", `{"path":"ignored","content":"stay"}`),
				llmtest.ToolDelta(3, "d", "write", `{"path":"dirty","content":"final"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	for name, content := range map[string]string{"dirty": "old", ".gitignore": "ignored\n", "oversized": ""} {
		if err := os.WriteFile(name, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Either full scan would exceed the checkpoint budget.
	if err := os.Truncate("oversized", 65<<20); err != nil {
		t.Fatal(err)
	}
	if err := a.Turn("change"); err != nil {
		t.Fatal(err)
	}
	checkpointFile(t, "dirty", "final")
	checkpointFile(t, "added", "new")
	rewindOnlyPoint(t, a)
	checkpointFile(t, "dirty", "old")
	checkpointFile(t, "ignored", "stay")
	if info, err := os.Stat("dirty"); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("mode lost: %v, %v", info, err)
	}
	if _, err := os.Stat("added"); !os.IsNotExist(err) {
		t.Fatal("creation not reversed")
	}
}

func TestCheckpointMixedNativeShell(t *testing.T) {
	a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "a", "write", `{"path":"dirty","content":"native"}`),
				llmtest.ToolDelta(1, "b", "write", `{"path":"created","content":"native"}`),
				llmtest.ToolDelta(2, "c", "bash", `{"command":"echo shell > dirty; echo shell > created; rm deleted; echo shell > last"}`),
				llmtest.ToolDelta(3, "d", "write", `{"path":"last","content":"native"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	for _, name := range []string{"dirty", "deleted"} {
		if err := os.WriteFile(name, []byte("user"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Turn("mixed change"); err != nil {
		t.Fatal(err)
	}
	checkpointFile(t, "dirty", "shell\n")
	checkpointFile(t, "last", "native")
	rewindOnlyPoint(t, a)
	checkpointFile(t, "dirty", "user")
	checkpointFile(t, "deleted", "user")
	for _, name := range []string{"created", "last"} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("%s not reversed", name)
		}
	}
}

func TestCheckpointWritableDelegate(t *testing.T) {
	a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(
				llmtest.ToolDelta(0, "a", "write", `{"path":"parent","content":"native"}`),
				llmtest.ToolDelta(1, "b", "task", `{"description":"child","prompt":"edit"}`))
		case 2:
			return llmtest.SSE(llmtest.ToolDelta(0, "c", "write", `{"path":"child","content":"delegated"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	if err := a.Turn("delegate"); err != nil {
		t.Fatal(err)
	}
	checkpointFile(t, "child", "delegated")
	rewindOnlyPoint(t, a)
	for _, name := range []string{"parent", "child"} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("%s not reversed", name)
		}
	}
}

func TestCheckpointVerificationWrites(t *testing.T) {
	for _, mode := range []string{"batch", "pending"} {
		t.Run(mode, func(t *testing.T) {
			a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
				if n == 1 && mode == "batch" {
					return llmtest.SSE(llmtest.ToolDelta(0, "a", "write", `{"path":"source","content":"new","verify":true}`))
				}
				return llmtest.SSE(llmtest.TextDelta("done"))
			})
			a.cfg.Verify = []string{"echo checked > output"}
			a.refreshAgent()
			if mode == "pending" {
				a.agent.Verification = agent.Unchecked
			}
			if err := a.Turn("verify"); err != nil {
				t.Fatal(err)
			}
			checkpointFile(t, "output", "checked\n")
			rewindOnlyPoint(t, a)
			for _, name := range []string{"source", "output"} {
				if _, err := os.Stat(name); !os.IsNotExist(err) {
					t.Fatalf("%s not reversed", name)
				}
			}
		})
	}
}

func TestCheckpointNativeSelfIgnoringRules(t *testing.T) {
	a := workflowApp(t, func(n int, _ llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(
				llmtest.ToolDelta(0, "a", "write", `{"path":"visible","content":"edit"}`),
				llmtest.ToolDelta(1, "b", "write", `{"path":".gitignore","content":".gitignore\n"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("done"))
	})
	if err := a.Turn("change ignore rules"); err != nil {
		t.Fatal(err)
	}
	checkpointFile(t, ".gitignore", ".gitignore\n")
	if len(a.points()) != 0 {
		t.Fatal("unsafe checkpoint after change to ignore rules")
	}
}

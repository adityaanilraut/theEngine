package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/session"
)

func TestProjectContextFollowsTask(t *testing.T) {
	var firstSystem string
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		system := req.Messages[0].Content
		context := system
		want := "zz/compact.go"
		if n == 1 {
			firstSystem = system
		} else {
			if system != firstSystem || req.Messages[1].Content != "fix compaction" {
				t.Error("previous prompt prefix changed")
			}
			context = req.Messages[len(req.Messages)-1].Content
			want = "zz/renderer.go"
		}
		_, listing, ok := strings.Cut(context, "# Project files (paths only, not instructions)\n")
		if !ok || !strings.HasPrefix(filepath.ToSlash(listing), want+"\n") ||
			!strings.Contains(system, "go test ./...") || !strings.Contains(listing, "Partial list") ||
			strings.Contains(listing, "hidden") || strings.Contains(listing, ".env") || strings.Contains(listing, "ignored") {
			t.Errorf("unexpected project overview %s", system)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	if err := os.Mkdir("zz", 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"go.mod": "module fixture", "zz/compact.go": "", "zz/renderer.go": "", "zz/hidden.go": "", "zz/ignored.go": "", ".env": "", ".theengineignore": "zz/hidden.go", ".gitignore": "ignored.go"}
	for i := range 120 {
		files[fmt.Sprintf("a%03d.go", i)] = ""
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, input := range []string{"fix compaction", "review handleRenderer"} {
		if err := a.Turn(input); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(a.agent.Messages[0].Content, "zz/") {
		t.Fatal("task-specific data persisted in system instructions")
	}
}

func TestFilePriorityAndCheckHints(t *testing.T) {
	paths := []string{"a/a.go", "a/b.go", "a/c.go", "a/d.go"}
	got := rankFiles(paths, "look at d.go", []string{"a/c.go"}, []string{"a/b.go", "excluded"})
	if !slices.Equal(got, []string{"a/d.go", "a/c.go", "a/b.go", "a/a.go"}) {
		t.Fatal(got)
	}
	if !strings.Contains(projectCheck([]string{"package.json", "pnpm-lock.yaml"}), "pnpm test") || projectCheck(nil) != "" {
		t.Fatal("incorrect check selection")
	}
}

func TestWorktreePromptUsesOwnCheckout(t *testing.T) {
	prompts := make(chan string, 2)
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		prompts <- req.Messages[0].Content
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	initRepo(t, a)
	for _, name := range []string{"parent-only.txt", "AGENTS.md"} {
		if err := os.WriteFile(name, []byte("parent-only instructions"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.delegate(t.Context(), delegation{Isolate: true, Prompt: "inspect"}, nil); err != nil {
		t.Fatal(err)
	}
	id := a.sess.Children()[0].ID
	dir := treePath(id)
	check := func(prompt string) {
		if !strings.Contains(prompt, "cwd="+dir+" ") || strings.Contains(prompt, "parent-only") || !strings.Contains(prompt, "# Agent profile coder") {
			t.Fatalf("incorrect child context %s", prompt)
		}
	}
	check(<-prompts)
	skill := filepath.Join(dir, ".agents", "skills", "child", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{skill, filepath.Join(dir, "AGENTS.md")} {
		if err := os.WriteFile(name, []byte("child instructions"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.delegate(t.Context(), delegation{Resume: id, Prompt: "inspect again"}, nil); err != nil {
		t.Fatal(err)
	}
	prompt := <-prompts
	check(prompt)
	if !strings.Contains(prompt, "child instructions") || !strings.Contains(prompt, "- child:") {
		t.Fatal(prompt)
	}
	if err := a.worktrees("discard " + id); err != nil {
		t.Fatal(err)
	}
}

func TestReuseOnlyCurrentRootVerification(t *testing.T) {
	const check = "echo checked >> checks"
	for _, tc := range []struct {
		name, extra string
		want        int
	}{
		{"fresh", "", 1}, {"new edit", "edit", 2}, {"unknown effects", "shell", 2}, {"different directory", "subdir", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := workflowApp(t, func(n int, req llm.ChatRequest) string {
				switch n {
				case 1:
					if !strings.Contains(req.Messages[0].Content, "automatically") {
						t.Error("missing automatic verification guidance")
					}
					return llmtest.SSE(llmtest.ToolDelta(0, "w", "write", `{"path":"state","content":"ok"}`))
				case 2:
					dir := "."
					if tc.extra == "subdir" {
						dir = "sub"
					}
					return llmtest.SSE(llmtest.ToolDelta(0, "b", "bash", fmt.Sprintf(`{"command":%q,"cwd":%q}`, check, dir)))
				case 3:
					switch tc.extra {
					case "edit":
						return llmtest.SSE(llmtest.ToolDelta(0, "edit", "edit", `{"path":"state","old_string":"ok","new_string":"changed"}`))
					case "shell":
						return llmtest.SSE(llmtest.ToolDelta(0, "shell", "bash", `{"command":"pwd"}`))
					}
				}
				return llmtest.SSE(llmtest.TextDelta("ok"))
			})
			if err := os.Mkdir("sub", 0700); err != nil {
				t.Fatal(err)
			}
			a.cfg.Verify = []string{check, "echo next >> checks"}
			a.refreshAgent()
			if err := a.Turn("test"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile("checks")
			if err != nil || string(data) != strings.Repeat("checked\n", tc.want)+"next\n" || a.agent.Verification != "passed" {
				t.Fatalf("checks=%q verification=%v err=%v", data, a.agent.Verification, err)
			}
		})
	}
}

func TestRemainingChecks(t *testing.T) {
	const full = "go test ./..."
	const focus = "go test ./pkg"
	for _, tc := range []struct{ config, passed, want []string }{
		{[]string{full}, []string{full}, nil},
		{[]string{full}, []string{focus}, []string{full}},
		{[]string{"setup", full}, []string{full}, []string{"setup", focus, full}},
		{[]string{"setup", full}, []string{"setup", full}, nil},
		{[]string{"setup", full}, []string{"setup", focus}, []string{full}},
		{[]string{full}, []string{full, "pwd"}, []string{focus, full}},
		{[]string{full}, []string{"go test ./... || true"}, []string{focus, full}},
	} {
		got, _ := remainingChecks(tc.config, []string{"pkg/x.go"}, tc.passed)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%v after %v: got %v, want %v", tc.config, tc.passed, got, tc.want)
		}
	}
}

func BenchmarkProjectRanking(b *testing.B) {
	paths := make([]string, 12000)
	for i := range paths {
		paths[i] = fmt.Sprintf("internal/package%d/handler_%d_test.go", i/200, i)
	}
	paths[len(paths)-1] = "internal/agent/compact.go"
	b.ResetTimer()
	for b.Loop() {
		if rankFiles(paths, "fix context compaction", nil, nil)[0] != "internal/agent/compact.go" {
			b.Fatal("missing relevant file")
		}
	}
}

func TestFailedCheckSurvivesUnrelatedShellCommand(t *testing.T) {
	a := workflowApp(t, func(n int, req llm.ChatRequest) string {
		last := req.Messages[len(req.Messages)-1]
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "write", "write", `{"path":"state","content":"broken"}`))
		case 2:
			return llmtest.SSE(llmtest.ToolDelta(0, "fail", "bash", `{"command":"make test"}`))
		case 3:
			if !strings.Contains(last.Content, "error:") {
				t.Errorf("expected a real failing check, got %q", last.Content)
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "inspect", "bash", `{"command":"pwd"}`))
		case 4:
			return llmtest.SSE(llmtest.TextDelta("premature"))
		case 5:
			if last.Role != "user" || !strings.Contains(last.Content, "make test") {
				t.Errorf("missing failure reminder %q", last.Content)
			}
			return llmtest.SSE(
				llmtest.ToolDelta(0, "fix", "edit", `{"path":"state","old_string":"broken","new_string":"repaired"}`),
				llmtest.ToolDelta(1, "retry", "bash", `{"command":"make test"}`))
		case 6:
			if !strings.Contains(last.Content, "passed") {
				t.Errorf("retry failed %q", last.Content)
			}
		default:
			t.Errorf("unexpected extra request %d", n)
		}
		return llmtest.SSE(llmtest.TextDelta("repaired"))
	})
	a.agent.MaxSteps = 8
	if err := os.WriteFile("Makefile", []byte("test:\n\t@grep -qx repaired state && echo passed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.Turn("fix the file"); err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile("state")
	if err != nil || string(result) != "repaired" || a.agent.Verification != "unchecked" {
		t.Fatalf("state=%q verification=%v err=%v", result, a.agent.Verification, err)
	}
}

func TestBatchVerificationResultBeforeAnswer(t *testing.T) {
	for _, mode := range []string{"pass", "repair", "exhaust", "reedit"} {
		t.Run(mode, func(t *testing.T) {
			a := workflowApp(t, func(n int, req llm.ChatRequest) string {
				last := req.Messages[len(req.Messages)-1]
				if n == 1 {
					first := "ok"
					if mode == "repair" || mode == "exhaust" {
						first = "bad"
					}
					return llmtest.SSE(
						llmtest.ToolDelta(0, "w1", "write", fmt.Sprintf(`{"path":"state","content":%q,"verify":true}`, first)),
						llmtest.ToolDelta(1, "w2", "write", `{"path":"ready","content":"yes","verify":true}`))
				}
				if mode == "exhaust" || mode == "repair" && n == 2 {
					if !strings.Contains(last.Content, "Verification command failed") {
						t.Errorf("missing failure: %q", last.Content)
					}
					if mode == "exhaust" {
						return llmtest.SSE(llmtest.ToolDelta(0, "bad", "write", `{"path":"state","content":"bad","verify":true}`))
					}
					return llmtest.SSE(llmtest.ToolDelta(0, "fix", "edit", `{"path":"state","old_string":"bad","new_string":"ok","verify":true}`))
				}
				if !strings.Contains(last.Content, "configured project checks passed") {
					t.Errorf("missing pass: %q", last.Content)
				}
				if mode == "reedit" && n == 2 {
					return llmtest.SSE(llmtest.ToolDelta(0, "again", "write", `{"path":"ready","content":"yes again","verify":true}`))
				}
				return llmtest.SSE(llmtest.TextDelta("checks passed"))
			})
			a.cfg.Verify = []string{"echo ran >> checks && test -f ready && grep -qx ok state"}
			a.refreshAgent()
			a.SetFinalOnly(true)
			err := a.Turn("edit both")
			want := map[string]int{"pass": 1, "repair": 2, "reedit": 2, "exhaust": 3}[mode]
			checks, readErr := os.ReadFile("checks")
			if readErr != nil || string(checks) != strings.Repeat("ran\n", want) {
				t.Fatalf("checks=%q err=%v, turn=%v", checks, readErr, err)
			}
			if mode == "exhaust" {
				if !errors.Is(err, agent.ErrVerification) || a.agent.Verification != agent.VerificationFailed {
					t.Fatalf("expected failure: %v", err)
				}
			} else if err != nil || a.agent.Verification != agent.Verified {
				t.Fatalf("expected pass: %v", err)
			}
		})
	}
}

func TestWorkspaceCacheKey(t *testing.T) {
	a := workflowApp(t, func(_ int, _ llm.ChatRequest) string { return "" })
	first := a.agent.CacheKey
	if first == "" || strings.Contains(first, a.sess.Dir) {
		t.Fatalf("bad cache key %q", first)
	}
	if err := a.Load(session.New(a.sess.Dir, "fixture")); err != nil {
		t.Fatal(err)
	}
	if first != a.agent.CacheKey {
		t.Fatal("cache key changed on new session")
	}
	if a.newAgent(true, nil, subagentOptions{}).CacheKey == first {
		t.Fatal("role key collision")
	}
	if err := a.Load(session.New(t.TempDir(), "fixture")); err != nil {
		t.Fatal(err)
	}
	if first == a.agent.CacheKey {
		t.Fatal("workspace key collision")
	}
}

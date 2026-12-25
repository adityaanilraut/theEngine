package app

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/providers"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// The ordinary test suite exercises the harness with scripted replies. A live
// provider requires both an explicit flag and separate evaluation credentials.
var liveEval = flag.Bool("live-eval", false, "run coding evaluations against THEENGINE_EVAL_URL")

type codingTask struct {
	name, prompt  string
	before, after map[string]string
}

var codingTasks = []codingTask{
	{
		name:   "boundary",
		prompt: "Fix CanVote to include age 18. Change only the comparison operator.",
		before: map[string]string{"rules.go": "package demo\nfunc CanVote(age int) bool { return age > 18 }"},
		after:  map[string]string{"rules.go": "package demo\nfunc CanVote(age int) bool { return age >= 18 }"},
	},
	{
		name:   "rename",
		prompt: "Rename Lookup to Find and update all callers. Keep the public Run name.",
		before: map[string]string{"store.go": "package demo\nfunc Lookup() int { return 7 }", "main.go": "package demo\nfunc Run() int { return Lookup() }"},
		after:  map[string]string{"store.go": "package demo\nfunc Find() int { return 7 }", "main.go": "package demo\nfunc Run() int { return Find() }"},
	},
	{
		name:   "missing-helper",
		prompt: "Create math.go in package demo defining Double(n int) int. Return n * 2. Leave other files unchanged.",
		before: map[string]string{"main.go": "package demo\nfunc Run() int { return Double(4) }"},
		after:  map[string]string{"math.go": "package demo\nfunc Double(n int) int { return n * 2 }"},
	},
}

func TestCodingEvaluation(t *testing.T) {
	passed := 0
	for _, task := range codingTasks {
		if t.Run(task.name, func(t *testing.T) { runCodingTask(t, task) }) {
			passed++
		}
	}
	t.Logf("passed=%d/%d live=%t", passed, len(codingTasks), *liveEval)
}

func runCodingTask(t *testing.T, task codingTask) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("THEENGINE_HOME", t.TempDir())
	// Stop instruction discovery at the synthetic workspace boundary.
	if err := os.Mkdir(".git", 0700); err != nil {
		t.Fatal(err)
	}
	for name, source := range task.before {
		if err := os.WriteFile(name, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{Model: "scripted", Permission: permissions.Allow, MaxSteps: 10, StreamIdleSeconds: 60, ContextWindow: 32000}
	if *liveEval {
		url, err := providers.NormalizeURL(os.Getenv("THEENGINE_EVAL_URL"))
		if err != nil || os.Getenv("THEENGINE_EVAL_MODEL") == "" {
			t.Fatal("set THEENGINE_EVAL_URL and THEENGINE_EVAL_MODEL")
		}
		cfg.BaseURL, cfg.Model, cfg.APIKey = url, os.Getenv("THEENGINE_EVAL_MODEL"), os.Getenv("THEENGINE_EVAL_KEY")
	} else {
		fixture := llmtest.Server(t, func(step int, _ llm.ChatRequest) string {
			if step > 1 {
				return llmtest.SSE(llmtest.TextDelta("done"))
			}
			var edits []any
			for name, source := range task.after {
				args, _ := json.Marshal(map[string]string{"path": name, "content": source})
				edits = append(edits, llmtest.ToolDelta(len(edits), name, "write", string(args)))
			}
			return llmtest.SSE(edits...)
		})
		cfg.BaseURL = fixture.BaseURL
	}
	a := New(cfg, &coreTestFrontend{}, false, "eval")
	defer a.Close()
	if err := a.Load(session.New(root, cfg.Model)); err != nil {
		t.Fatal(err)
	}
	// The evaluator never executes generated code, shell commands or external tools.
	a.agent.Tools = slices.DeleteFunc(a.agent.Tools, func(tool *tools.Tool) bool {
		switch tool.Name {
		case "read", "write", "edit", "grep", "glob":
			return false
		}
		return true
	})
	start := time.Now()
	err := a.Turn(task.prompt + " Use native file tools. The evaluator will check your changes.")
	stats := a.agent.Stats()
	cost := "unavailable"
	if usd, _, _, ok := estimateCost(cfg.Model, stats, nil); ok {
		cost = fmt.Sprintf("%.6f", usd)
	}
	seen := map[llm.FunctionCall]bool{}
	repeats := 0
	for _, m := range a.agent.Messages {
		for _, call := range m.ToolCalls {
			if seen[call.Function] {
				repeats++
			}
			seen[call.Function] = true
		}
	}
	t.Logf("model=%s elapsed=%s steps=%d tokens=%d tools=%d repeated_calls=%d cost_usd=%s", cfg.Model, time.Since(start).Round(time.Millisecond), stats.Steps, stats.PromptTokens+stats.CompletionTokens, len(a.sess.Activities), repeats, cost)
	if err != nil {
		t.Fatal(err)
	}
	// Compare gofmt-normalized source, including files required to stay unchanged.
	expected := maps.Clone(task.before)
	maps.Copy(expected, task.after)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(expected)+1 {
		t.Errorf("unexpected files: %v", entries)
	}
	for name, want := range expected {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Error(err)
			continue
		}
		got, err := format.Source(data)
		target, parseErr := format.Source([]byte(want))
		if err != nil || parseErr != nil || !bytes.Equal(got, target) {
			t.Errorf("%s does not match the expected edit", name)
		}
	}
}

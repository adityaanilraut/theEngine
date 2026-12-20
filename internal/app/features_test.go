package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type choiceWorkspaceFrontend struct {
	coreTestFrontend
	pickFn func(title string, items []ui.Choice) (string, bool)
}

func (f *choiceWorkspaceFrontend) Progress(string, time.Time)                 {}
func (f *choiceWorkspaceFrontend) ToolActivity(agent.ToolActivity)            {}
func (f *choiceWorkspaceFrontend) QueuedMessage(string, string)               {}
func (f *choiceWorkspaceFrontend) Replay([]llm.Message, []agent.ToolActivity) {}
func (f *choiceWorkspaceFrontend) InspectTools()                              {}
func (f *choiceWorkspaceFrontend) PickSession([]*session.Session, string) (string, bool) {
	return "", false
}
func (f *choiceWorkspaceFrontend) PickChoice(title string, items []ui.Choice) (string, bool) {
	return f.pickFn(title, items)
}

func TestSessionUsagePersistence(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	cwd := t.TempDir()
	t.Chdir(cwd)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1200,"completion_tokens":300,"prompt_tokens_details":{"cached_tokens":600},"cost":0.015}}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	fe := &coreTestFrontend{}
	a := New(config.Config{BaseURL: srv.URL, Model: "gpt-4o", ContextWindow: 128000, Permission: permissions.Ask}, fe, true, "test")
	s := session.New(cwd, "gpt-4o")
	if err := a.Load(s); err != nil {
		t.Fatal(err)
	}
	if err := a.Turn("hi"); err != nil {
		t.Fatal(err)
	}
	id := s.ID
	a.Close()

	// Resume in a fresh App and verify usage + cost persisted.
	a2 := New(config.Config{BaseURL: srv.URL, Model: "gpt-4o", ContextWindow: 128000, Permission: permissions.Ask}, fe, true, "test")
	defer a2.Close()
	loaded, err := session.LoadInDir(id, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := a2.Load(loaded); err != nil {
		t.Fatal(err)
	}
	st := a2.agent.Stats()
	if st.Steps != 1 || st.PromptTokens != 1200 || st.CachedTokens != 600 || st.CompletionTokens != 300 || !st.HasCost || st.Cost != 0.015 {
		t.Fatalf("restored stats mismatch: %+v", st)
	}
}

func TestModelAndThinkingPickers(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"id": "gpt-4o"}, {"id": "o3-mini"}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var pickedTitles []string
	var modelIDs []string
	fe := &choiceWorkspaceFrontend{}
	fe.pickFn = func(title string, items []ui.Choice) (string, bool) {
		pickedTitles = append(pickedTitles, title)
		if title == "Select model" {
			for _, it := range items {
				modelIDs = append(modelIDs, it.ID)
			}
			return "o3-mini", true
		}
		return "high", true
	}
	a := New(config.Config{BaseURL: srv.URL, Model: "gpt-4o", Permission: permissions.Ask}, fe, true, "test")
	defer a.Close()
	if err := a.Load(session.New(t.TempDir(), "gpt-4o")); err != nil {
		t.Fatal(err)
	}
	a.command("/model")
	if a.agent.Model != "o3-mini" || !slices.Equal(modelIDs, []string{"gpt-4o", "o3-mini"}) {
		t.Fatalf("model picker failed: model=%q ids=%v titles=%v", a.agent.Model, modelIDs, pickedTitles)
	}
	a.command("/thinking")
	if a.agent.ReasoningEffort != "high" {
		t.Fatalf("thinking picker failed: effort=%q", a.agent.ReasoningEffort)
	}
	a.command("/thinking xhigh")
	if a.agent.ReasoningEffort != "xhigh" || a.cfg.ReasoningEffort != "xhigh" {
		t.Fatalf("expected xhigh, got agent=%q cfg=%q", a.agent.ReasoningEffort, a.cfg.ReasoningEffort)
	}
	a.command("/thinking max")
	if a.agent.ReasoningEffort != "max" || a.cfg.ReasoningEffort != "max" {
		t.Fatalf("expected max, got agent=%q cfg=%q", a.agent.ReasoningEffort, a.cfg.ReasoningEffort)
	}
	// Reset before cycling test assertions.
	a.command("/thinking default")
	if a.agent.ReasoningEffort != "" {
		t.Fatalf("expected default, got %q", a.agent.ReasoningEffort)
	}
}

func TestCycleModeAndCycleThinking(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	var logs []string
	fe := &coreTestFrontend{onLog: func(line string) { logs = append(logs, line) }}
	a := New(config.Config{BaseURL: "http://127.0.0.1:1", Model: "gpt-4o", Permission: permissions.Ask}, fe, true, "test")
	defer a.Close()
	if err := a.Load(session.New(t.TempDir(), "gpt-4o")); err != nil {
		t.Fatal(err)
	}

	// Default cycle: Ask -> Plan -> Auto-approve -> Ask.
	a.CycleMode()
	if !a.sess.PlanMode || a.perm.Mode != permissions.Ask {
		t.Fatalf("step 1 want Plan, got plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}
	a.CycleMode()
	if a.sess.PlanMode || a.perm.Mode != permissions.Allow {
		t.Fatalf("step 2 want Allow, got plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}
	a.CycleMode()
	if a.sess.PlanMode || a.perm.Mode != permissions.Ask {
		t.Fatalf("step 3 want Ask, got plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}

	// shift_tab_mode = "plan" never switches to Auto-approve.
	a.cfg.ShiftTabMode = "plan"
	a.CycleMode()
	if !a.sess.PlanMode || a.perm.Mode != permissions.Ask {
		t.Fatalf("plan-only on failed: plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}
	a.CycleMode()
	if a.sess.PlanMode || a.perm.Mode != permissions.Ask {
		t.Fatalf("plan-only off failed: plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}

	// ReadOnly never unlocks writes even in cycle mode.
	a.cfg.ShiftTabMode = "cycle"
	a.perm.Mode = permissions.ReadOnly
	a.CycleMode()
	if !a.sess.PlanMode || a.perm.Mode != permissions.ReadOnly {
		t.Fatalf("readonly enter plan failed: plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}
	a.CycleMode()
	if a.sess.PlanMode || a.perm.Mode != permissions.ReadOnly {
		t.Fatalf("readonly exit plan failed: plan=%v perm=%s", a.sess.PlanMode, a.perm.Mode)
	}

	// Alt+T thinking cycle: default -> low -> medium -> high -> xhigh -> max -> none -> default.
	want := []string{"low", "medium", "high", "xhigh", "max", "none", ""}
	for _, w := range want {
		a.CycleThinking()
		if a.agent.ReasoningEffort != w {
			t.Fatalf("CycleThinking got %q, want %q", a.agent.ReasoningEffort, w)
		}
	}
}

func TestCopyRenameAndGitStatus(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	cwd := t.TempDir()
	t.Chdir(cwd)

	// Git status in temp repo (clean then dirty).
	if _, err := exec.LookPath("git"); err == nil {
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = cwd
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		run("init", "-b", "main")
		run("config", "user.email", "test@example.com")
		run("config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("hi"), 0o600); err != nil {
			t.Fatal(err)
		}
		if branch, dirty, paths := repositoryStatus(cwd); branch != "main" || !dirty || !slices.Equal(paths, []string{"a.txt"}) {
			t.Fatalf("untracked git status = %q, %v; want main, true", branch, dirty)
		}
		run("add", "a.txt")
		run("commit", "-m", "init")
		if branch, dirty, _ := repositoryStatus(cwd); branch != "main" || dirty {
			t.Fatalf("clean git status = %q, %v; want main, false", branch, dirty)
		}
		run("checkout", "--detach")
		rev, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		if branch, dirty, _ := repositoryStatus(cwd); branch != strings.TrimSpace(string(rev)) || dirty {
			t.Fatalf("detached git status = %q, %v", branch, dirty)
		}
	}

	var copied string
	origClip := clipboardWriter
	clipboardWriter = func(s string) error { copied = s; return nil }
	defer func() { clipboardWriter = origClip }()

	var logs []string
	fe := &coreTestFrontend{onLog: func(line string) { logs = append(logs, line) }}
	a := New(config.Config{BaseURL: "http://127.0.0.1:1", Model: "gpt-4o", Permission: permissions.Ask}, fe, true, "test")
	defer a.Close()
	if err := a.Load(session.New(cwd, "gpt-4o")); err != nil {
		t.Fatal(err)
	}

	a.agent.Messages = append(a.agent.Messages, llm.Message{Role: "assistant", Content: "final answer"})
	a.command("/copy")
	if copied != "final answer" {
		t.Fatalf("copied = %q, want %q", copied, "final answer")
	}
	a.sess.Plan = "step 1\nstep 2"
	a.command("/copy plan")
	if copied != "step 1\nstep 2" {
		t.Fatalf("copied plan = %q", copied)
	}

	a.command("/rename Auth Refactor")
	if a.sess.Title() != "Auth Refactor" {
		t.Fatalf("Title = %q, want Auth Refactor", a.sess.Title())
	}
	if !strings.Contains(logs[len(logs)-1], "session renamed: Auth Refactor") {
		t.Fatalf("unexpected rename log: %q", logs[len(logs)-1])
	}
	_ = agent.UsageStats{}
}

func TestFocusedVerification(t *testing.T) {
	commands := []string{"setup", "go test ./...", "cleanup"}
	changed := []string{"b/x.go", "a/y.go", "b/z.go", "docs.md", "../outside/f.go", "a;echo unsafe/f.go"}
	got := verificationCommands(commands, changed)
	if !slices.Equal(got, []string{"setup", "go test ./a ./b", "go test ./...", "cleanup"}) {
		t.Fatal(got)
	}
	if !slices.Equal(commands, verificationCommands(commands, []string{"docs.md"})) {
		t.Fatal("unrelated suite changed")
	}
}

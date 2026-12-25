package app

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/mcp"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/tools"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type coreTestFrontend struct {
	ui.UI
	input    string
	text     strings.Builder
	errors   []string
	turns    int
	restored []string
	busy     func(string)
	onText   func(string)
	onLog    func(string)
	approve  func(string) string
}

func (u *coreTestFrontend) StartInput() {}
func (u *coreTestFrontend) Log(line string) {
	if u.onLog != nil {
		u.onLog(line)
	}
}
func (u *coreTestFrontend) Input(string) (string, bool) {
	input := u.input
	u.input = ""
	return input, input != ""
}
func (u *coreTestFrontend) Text(text string) {
	u.text.WriteString(text)
	if u.onText != nil {
		u.onText(text)
	}
}
func (u *coreTestFrontend) EndTurn() { u.turns++ }
func (u *coreTestFrontend) Error(line string) {
	u.errors = append(u.errors, line)
}
func (u *coreTestFrontend) SetBusyHandler(fn func(string)) func() {
	u.busy = fn
	return func() { u.busy = nil }
}
func (u *coreTestFrontend) Ask(_ context.Context, request permissions.Request) (string, error) {
	return u.approve(request.Details()), nil
}

func (u *coreTestFrontend) RestoreInput(lines []string) {
	u.restored = append(u.restored, lines...)
}

func (u *coreTestFrontend) UpdateQueue(steering, followUps []string, settled bool) {
	if settled {
		u.RestoreInput(slices.Concat(steering, followUps))
	}
}

func TestAttachmentsReachInitialSteeringAndFollowUpRequests(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	if err := os.WriteFile("design notes.md", []byte("design fixture content"), 0o600); err != nil {
		t.Fatal(err)
	}
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("screenshot one.png", imageData.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	responses := []string{"initial reply", "steering reply", "follow-up reply"}
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n > len(responses) {
			t.Errorf("unexpected request %d", n)
			return llmtest.SSE()
		}
		msg := req.Messages[len(req.Messages)-1]
		switch n {
		case 1, 2:
			if !strings.Contains(msg.Content, "<file path=\"design notes.md\">\ndesign fixture content") {
				t.Errorf("request %d did not include the text attachment: %q", n, msg.Content)
			}
			if n == 2 && !strings.HasPrefix(msg.Content, "steer ") {
				t.Errorf("steering did not precede the follow-up: %q", msg.Content)
			}
		case 3:
			if !strings.HasPrefix(msg.Content, "follow up ") || len(msg.Images) != 1 || msg.Images[0].MIMEType != "image/png" {
				t.Errorf("follow-up image was not attached: %+v", msg)
			}
		}
		return llmtest.SSE(llmtest.TextDelta(responses[n-1]))
	})
	u := &coreTestFrontend{}
	u.onText = func(text string) {
		if text == responses[0] {
			u.busy(`/queue follow up @"screenshot one.png"`)
			u.busy(`steer @"design notes.md"`)
		}
	}
	a := New(config.Config{BaseURL: client.BaseURL, Model: "fixture", MaxSteps: 4, Permission: permissions.Allow}, u, true, "test")
	defer a.Close()
	a.Load(session.New(".", "fixture"))
	if err := a.Turn(`start @"design notes.md"`); err != nil {
		t.Fatal(err)
	}
	if got := u.text.String(); got != strings.Join(responses, "") {
		t.Fatalf("responses = %q", got)
	}
	if len(u.restored) != 0 {
		t.Fatalf("delivered inputs were restored: %q", u.restored)
	}
}

func TestDefaultCodingTurn(t *testing.T) {
	t.Setenv("BRAVE_SEARCH_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	for _, mode := range []string{"headless", "interactive"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("THEENGINE_HOME", t.TempDir())
			cwd := t.TempDir()
			t.Chdir(cwd)
			if err := os.WriteFile("Makefile", []byte("test:\n\t@grep -qx after state.txt && echo checked\n"), 0600); err != nil {
				t.Fatal(err)
			}
			client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
				var names []string
				for _, def := range req.Tools {
					names = append(names, def.Function.Name)
				}
				var want []string
				if mode == "interactive" {
					want = []string{
						"read", "bash", "edit", "write", "list_dir", "glob", "grep", "web_fetch",
						"job_output", "job_kill", "todo_write", "task",
						"create_goal", "get_goal", "set_goal_budget", "update_goal",
						"cron_create", "cron_list", "cron_delete",
						"notify_user", "ask_user",
					}
				} else {
					want = []string{
						"read", "bash", "edit", "write", "glob", "grep", "web_fetch", "task",
					}
				}
				want = append(want, "list_agents", "message_history", "agent_status", "wait_agent", "send_message", "broadcast_message", "handoff", "task_board", "run_board")
				if !slices.Equal(names, want) {
					t.Errorf("offered tools = %v", names)
				}
				if n == 1 {
					return llmtest.SSE(
						llmtest.ToolDelta(0, "w", "write", `{"path":"state.txt","content":"before"}`),
						llmtest.ToolDelta(1, "e", "edit", `{"path":"state.txt","old_string":"before","new_string":"after"}`),
						llmtest.ToolDelta(2, "b", "bash", `{"command":"make test"}`),
						llmtest.ToolDelta(3, "r", "read", `{"path":"state.txt"}`),
					)
				}
				if n != 2 || len(req.Messages) != 7 {
					t.Errorf("unexpected follow-up request %d with %d messages", n, len(req.Messages))
					return llmtest.SSE(llmtest.TextDelta("done"))
				}
				results := req.Messages[3:]
				for i, id := range []string{"w", "e", "b", "r"} {
					if results[i].Role != "tool" || results[i].ToolCallID != id || strings.Contains(results[i].Content, "error:") {
						t.Errorf("unexpected result for %s: %+v", id, results[i])
					}
				}
				if !strings.Contains(results[2].Content, "checked") || !strings.Contains(results[3].Content, "after") {
					t.Errorf("unexpected shell or read result: %+v", results[2:])
				}
				return llmtest.SSE(llmtest.TextDelta("done"))
			})
			u := &coreTestFrontend{input: "update the file"}
			interactive := mode == "interactive"
			a := New(config.Config{BaseURL: client.BaseURL, Model: "fixture", MaxSteps: 4, Permission: permissions.Allow}, u, interactive, "test")
			defer a.Close()
			s := session.New(cwd, "fixture")
			a.Load(s)
			if interactive {
				a.Interactive()
			} else if err := a.Turn(u.input); err != nil {
				t.Fatal(err)
			}
			if u.text.String() != "done" || u.turns != 2 {
				t.Fatalf("frontend got %q and %d completed turns", u.text.String(), u.turns)
			}
			saved, err := session.Load(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			a.Load(saved)
			messages := a.agent.Messages
			if len(messages) != 8 || messages[len(messages)-1].Content != "done" {
				t.Fatalf("resume lost the completed run: %+v", messages)
			}
		})
	}
}

func TestSubagents(t *testing.T) {
	var mu sync.Mutex
	subRequests := 0
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		ts, _ := json.Marshal(req.Tools)
		last := req.Messages[len(req.Messages)-1]
		if strings.Contains(req.Messages[0].Content, "You are a subagent") {
			if strings.Contains(string(ts), `"name":"task"`) {
				t.Error("subagent must not get the task tool")
			}
			mu.Lock()
			subRequests++
			mu.Unlock()
			return llmtest.SSE(llmtest.TextDelta("report for " + last.Content))
		}
		if last.Role == "tool" {
			prev := req.Messages[len(req.Messages)-2]
			if !strings.Contains(prev.Content, "report for A") || !strings.Contains(last.Content, "report for B") {
				t.Errorf("missing subagent reports: %q %q", prev.Content, last.Content)
			}
			return llmtest.SSE(llmtest.TextDelta("final"))
		}
		return llmtest.SSE(
			llmtest.ToolDelta(0, "t1", "task", `{"description":"a","prompt":"A"}`),
			llmtest.ToolDelta(1, "t2", "task", `{"description":"b","prompt":"B"}`),
		)
	})
	app := newTestApp(client)
	a := app.newAgent(false, func(s string) { t.Log(s) }, subagentOptions{})
	out, err := a.Run(context.Background(), "delegate")
	if err != nil || out != "final" || subRequests != 2 {
		t.Fatalf("out=%q err=%v subRequests=%d", out, err, subRequests)
	}
}

func TestSkillDirsHonorTheEngineHome(t *testing.T) {
	t.Setenv("THEENGINE_HOME", "/custom/home")
	dirs := strings.Join(skillDirs(), "\n")
	if !strings.Contains(dirs, "/custom/home/skills") {
		t.Errorf("THEENGINE_HOME not used for skills: %s", dirs)
	}
}

func TestGlobalMCPToolDedup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"protocolVersion": "2025-06-18"}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{
				"tools": []any{map[string]any{"name": "ping", "description": "Ping"}},
			}})
		}
	}))
	defer srv.Close()

	a := &App{
		cfg: config.Config{MCPServers: map[string]mcp.Server{
			"my.srv": {URL: srv.URL},
			"my_srv": {URL: srv.URL},
		}},
		ui: &ui.UI{},
	}
	defer a.Close()
	ts := a.connectMCP()
	if len(ts) != 2 || ts[0].Name == ts[1].Name {
		t.Fatalf("expected two distinct tool names across colliding servers, got %+v", ts)
	}
}

func TestResumeRestoresModelAndEmptyTurnNotSaved(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return "data: {\"error\":{\"message\":\"boom\"}}\n\n"
	})
	client.MaxRetries = 0
	a := newTestApp(client, func(a *App) {
		a.cfg.Model = "default-model"
		a.cfg.MaxSteps = 5
	})
	empty := session.New("/proj", "default-model")
	a.Load(empty)
	if err := a.Turn("hello"); err == nil {
		t.Fatal("expected turn error")
	}
	if _, err := session.Load(empty.ID); err == nil {
		t.Error("empty failed session should not be written to disk")
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	saved := session.New(cwd, "custom-model")
	saved.Messages = []llm.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}, {Role: "assistant", Content: "yo"}}
	if err := saved.Save(); err != nil {
		t.Fatal(err)
	}
	a.command("/resume " + saved.ID)
	if a.agent.Model != "custom-model" || a.cfg.Model != "custom-model" {
		t.Errorf("resume did not restore session model: agent=%q cfg=%q", a.agent.Model, a.cfg.Model)
	}
}

func TestInteractiveResumeRejectsOtherDirectory(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	project := t.TempDir()
	t.Chdir(project)
	current := session.New(project, "current")
	other := session.New(t.TempDir(), "other")
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(nil, func(a *App) { a.cfg.Model = current.Model })
	a.Load(current)
	a.command("/resume " + other.ID)
	if a.sess != current || a.agent.Model != current.Model {
		t.Fatalf("resume changed the active session to %q or its model to %q", a.sess.ID, a.agent.Model)
	}
}

func newTestApp(client *llm.Client, opts ...func(*App)) *App {
	a := &App{
		cfg:   config.Config{Model: "m", MaxSteps: 10},
		llm:   client,
		ui:    &ui.UI{},
		perm:  &permissions.Permissions{Mode: permissions.Allow},
		tools: tools.Native(),
	}
	for _, fn := range opts {
		fn(a)
	}
	return a
}

func TestSubagentReadOnlyModelAndMaxSteps(t *testing.T) {
	var mu sync.Mutex
	var subModels []string
	var sawReadOnlyTools bool
	var sawMutatingInReadOnly bool
	var maxStepsHit bool

	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		ts, _ := json.Marshal(req.Tools)
		last := req.Messages[len(req.Messages)-1]
		if strings.Contains(req.Messages[0].Content, "You are a subagent") {
			mu.Lock()
			subModels = append(subModels, req.Model)
			if strings.Contains(req.Messages[0].Content, "read-only mode") {
				sawReadOnlyTools = strings.Contains(string(ts), `"name":"read"`) && strings.Contains(string(ts), `"name":"web_fetch"`)
				for _, forbidden := range []string{`"name":"write"`, `"name":"edit"`, `"name":"write_file"`, `"name":"edit_file"`, `"name":"bash"`, `"name":"job_kill"`, `"name":"task"`} {
					if strings.Contains(string(ts), forbidden) {
						sawMutatingInReadOnly = true
					}
				}
			}
			mu.Unlock()
			if strings.Contains(last.Content, "LOOP") || last.Role == "tool" && strings.Contains(req.Messages[1].Content, "LOOP") {
				return llmtest.SSE(llmtest.ToolDelta(0, "c", "list_dir", `{}`))
			}
			return llmtest.SSE(llmtest.TextDelta("sub-ok:" + req.Model))
		}
		if last.Role == "tool" {
			for _, m := range req.Messages {
				if m.Role == "tool" && strings.Contains(m.Content, "stopped after 1 steps") {
					mu.Lock()
					maxStepsHit = true
					mu.Unlock()
				}
			}
			return llmtest.SSE(llmtest.TextDelta("done"))
		}
		return llmtest.SSE(
			llmtest.ToolDelta(0, "t1", "task", `{"description":"ro","prompt":"inspect","readonly":true,"model":"fast-model"}`),
			llmtest.ToolDelta(1, "t2", "task", `{"description":"default-sub","prompt":"LOOP","max_steps":1}`),
		)
	})

	a := newTestApp(client, func(a *App) {
		a.cfg.Model = "main-model"
		a.cfg.SubagentModel = "sub-default"
	})
	ag := a.newAgent(false, nil, subagentOptions{})
	out, err := ag.Run(context.Background(), "go")
	if err != nil || out != "done" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if !sawReadOnlyTools || sawMutatingInReadOnly {
		t.Errorf("readonly subagent tool filtering failed: sawReadOnly=%v sawMutating=%v", sawReadOnlyTools, sawMutatingInReadOnly)
	}
	if !maxStepsHit {
		t.Errorf("expected max_steps=1 subagent to stop after 1 step")
	}
	joined := strings.Join(subModels, ",")
	if !strings.Contains(joined, "fast-model") || !strings.Contains(joined, "sub-default") {
		t.Errorf("expected subagent models fast-model and sub-default, got %v", subModels)
	}
}

func TestSessionPersistsAndRestoresTodos(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "c1", "todo_write", `{"todos":[{"content":"task A","status":"completed"},{"content":"task B","status":"in_progress"}]}`))
		}
		return llmtest.SSE(llmtest.TextDelta("all set"))
	})
	a := newTestApp(client, func(a *App) { a.cfg.MaxSteps = 5; a.enableTodos = true })
	s := session.New("/proj", "m")
	a.Load(s)
	if err := a.Turn("plan it"); err != nil {
		t.Fatal(err)
	}

	// Reload into a fresh App and verify todos are restored into the agent's TodoStore.
	a2 := newTestApp(client, func(a *App) { a.cfg.MaxSteps = 5; a.enableTodos = true })
	loaded, err := session.Load(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	defer a2.Close()
	if err := a2.Load(loaded); err != nil {
		t.Fatal(err)
	}
	items := a2.agent.Todos.Items()
	if len(items) != 2 || items[0].Content != "task A" || items[1].Status != "in_progress" {
		t.Fatalf("restored todos = %+v", items)
	}
}

func TestMainAgentReadOnlyFiltersToolsAndPrompt(t *testing.T) {
	a := newTestApp(nil, func(a *App) {
		a.cfg.Permission = permissions.ReadOnly
		a.perm.Mode = permissions.ReadOnly
	})
	ag := a.newAgent(false, nil, subagentOptions{})
	if !strings.Contains(ag.Messages[0].Content, "read-only mode") {
		t.Errorf("main agent readonly system prompt missing read-only guidance")
	}
	for _, tool := range ag.Tools {
		if !tool.ReadOnly || tool.Name == "job_kill" {
			t.Errorf("readonly main agent should not expose tool %q", tool.Name)
		}
	}
}

func TestSubagentMultilineLogPrefix(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if strings.Contains(req.Messages[0].Content, "You are a subagent") {
			if len(req.Messages) == 2 {
				return llmtest.SSE(llmtest.ToolDelta(0, "c1", "todo_write", `{"todos":[{"content":"step 1","status":"in_progress"}]}`))
			}
			return llmtest.SSE(llmtest.TextDelta("done"))
		}
		if req.Messages[len(req.Messages)-1].Role == "tool" {
			return llmtest.SSE(llmtest.TextDelta("all done"))
		}
		return llmtest.SSE(llmtest.ToolDelta(0, "t1", "task", `{"description":"sub","prompt":"plan"}`))
	})
	var logs []string
	a := newTestApp(client, func(a *App) { a.cfg.MaxSteps = 5 })
	ag := a.newAgent(false, func(s string) { logs = append(logs, s) }, subagentOptions{})
	if _, err := ag.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	for _, entry := range logs {
		if strings.Contains(entry, "plan:") {
			for line := range strings.SplitSeq(entry, "\n") {
				if !strings.HasPrefix(line, "  [sub] ") {
					t.Errorf("subagent multiline log line missing prefix: %q", line)
				}
			}
		}
	}
}

func TestVerifyCommandsRunAfterEditsAndBlockOnFailure(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	target := "state.txt"
	var sawVerifyFailure bool
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		switch n {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "w1", "write_file", `{"path":"`+target+`","content":"broken"}`))
		case 2:
			return llmtest.SSE(llmtest.TextDelta("first attempt done"))
		case 3:
			if strings.Contains(req.Messages[len(req.Messages)-1].Content, "Verification command failed") {
				sawVerifyFailure = true
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "w2", "write_file", `{"path":"`+target+`","content":"ok"}`))
		default:
			return llmtest.SSE(llmtest.TextDelta("fixed and verified"))
		}
	})
	a := newTestApp(client, func(a *App) { a.cfg.Verify = []string{`grep -q "^ok$" ` + target} })
	ag := a.newAgent(false, nil, subagentOptions{})
	out, err := ag.Run(context.Background(), "fix state")
	if err != nil || out != "fixed and verified" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if !sawVerifyFailure {
		t.Errorf("expected verify failure feedback before second edit")
	}

	// A read-only turn with no edits should not trigger verify commands.
	readClient := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.TextDelta("just answering"))
	})
	a.llm = readClient
	a.cfg.Verify = []string{"false"}
	ag2 := a.newAgent(false, nil, subagentOptions{})
	if out, err := ag2.Run(context.Background(), "question"); err != nil || out != "just answering" {
		t.Fatalf("read-only turn should skip verify: out=%q err=%v", out, err)
	}
}

func TestThinkingCommand(t *testing.T) {
	a := newTestApp(nil, func(a *App) { a.sess = session.New(t.TempDir(), "m") })
	a.agent = a.newAgent(false, nil, subagentOptions{})
	if !a.command("/thinking high") {
		t.Fatal("command returned false")
	}
	if a.agent.ReasoningEffort != "high" || a.cfg.ReasoningEffort != "high" {
		t.Errorf("expected high, got agent=%q cfg=%q", a.agent.ReasoningEffort, a.cfg.ReasoningEffort)
	}
	a.command("/thinking off")
	if a.agent.ReasoningEffort != "none" {
		t.Errorf("expected none, got %q", a.agent.ReasoningEffort)
	}
	a.command("/thinking default")
	if a.agent.ReasoningEffort != "" {
		t.Errorf("expected empty default, got %q", a.agent.ReasoningEffort)
	}
}

func TestExpandAtFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("note.txt", []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	var imgBuf bytes.Buffer
	if err := png.Encode(&imgBuf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("shot.png", imgBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bin.dat", []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("sub", 0o755); err != nil {
		t.Fatal(err)
	}
	var logs []string
	out, imgs := expandAtFiles("check @note.txt, @note.txt and @shot.png @missing @bin.dat @sub", func(s string) { logs = append(logs, s) })
	if strings.Count(out, `<file path="note.txt">`) != 1 {
		t.Errorf("expected note.txt attached exactly once, got:\n%s", out)
	}
	if !strings.Contains(out, "hello world") {
		t.Errorf("missing file contents:\n%s", out)
	}
	if strings.Contains(out, "bin.dat\">") || strings.Contains(out, "missing\">") || strings.Contains(out, "sub\">") {
		t.Errorf("should not attach binary/missing/dir:\n%s", out)
	}
	if len(imgs) != 1 || imgs[0].MIMEType != "image/png" || imgs[0].Data == "" {
		t.Errorf("expected shot.png attached as image, got: %+v", imgs)
	}
	if len(logs) != 3 || logs[2] != "Skipped @bin.dat: unsupported binary format" || logs[0] != "▸ attached @note.txt" || logs[1] != "▸ attached image @shot.png" {
		t.Errorf("unexpected logs: %v", logs)
	}
}

func TestPromptTemplates(t *testing.T) {
	proj := t.TempDir()
	user := t.TempDir()
	if err := os.WriteFile(proj+"/review.md", []byte("---\ndescription: Project review\n---\nReview $1 carefully: $2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user+"/review.md", []byte("User override should lose"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user+"/fix.md", []byte("Fix the issue."), 0o644); err != nil {
		t.Fatal(err)
	}
	tpls := loadPromptTemplates(proj, user)
	if len(tpls) != 2 || tpls[0].Name != "fix" || tpls[1].Name != "review" {
		t.Fatalf("unexpected templates: %+v", tpls)
	}
	if tpls[1].Description != "Project review" {
		t.Errorf("project template should override user: %+v", tpls[1])
	}
	if got := expandTemplate(tpls[1].Body, `main.go "edge case"`); got != "Review main.go carefully: edge case" {
		t.Errorf("positional expand = %q", got)
	}
	if got := expandTemplate(tpls[0].Body, "typo in README"); got != "Fix the issue.\n\ntypo in README" {
		t.Errorf("fallback append = %q", got)
	}
	if got := expandTemplate("All: $ARGUMENTS / $@", "a b"); got != "All: a b / a b" {
		t.Errorf("$ARGUMENTS/$@ expand = %q", got)
	}
}

func TestLoadProjectInstructionsHierarchy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("THEENGINE_HOME", home)
	if err := os.WriteFile(home+"/AGENTS.md", []byte("GLOBAL_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	sub := repo + "/pkg/sub"
	if err := os.Mkdir(repo+"/.git", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repo+"/AGENTS.md", []byte("REPO_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sub+"/AGENTS.md", []byte("SUB_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := loadProjectInstructions(sub)
	gi := strings.Index(got, "GLOBAL_RULE")
	ri := strings.Index(got, "REPO_RULE")
	si := strings.Index(got, "SUB_RULE")
	if gi < 0 || ri < 0 || si < 0 || !(gi < ri && ri < si) {
		t.Errorf("expected GLOBAL < REPO < SUB order, got:\n%s", got)
	}
	// Deduplication when cwd == home
	dup := loadProjectInstructions(home)
	if strings.Count(dup, "GLOBAL_RULE") != 1 {
		t.Errorf("expected home AGENTS.md once, got:\n%s", dup)
	}
}

func TestShellEscapeAttachAndExclude(t *testing.T) {
	var seenInput string
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		seenInput = req.Messages[len(req.Messages)-1].Content
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	a := newTestApp(client, func(a *App) {
		a.cfg.MaxSteps = 5
		a.sess = session.New(t.TempDir(), "m")
	})
	a.agent = a.newAgent(false, nil, subagentOptions{})
	a.runShellEscape("echo EXCLUDED_OUT", false)
	if len(a.pendingContext) != 0 {
		t.Fatalf("!!cmd should not attach context: %v", a.pendingContext)
	}
	a.runShellEscape("echo ATTACHED_OUT", true)
	if len(a.pendingContext) != 1 {
		t.Fatalf("!cmd should attach context: %v", a.pendingContext)
	}
	if err := a.Turn("explain"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seenInput, "ATTACHED_OUT") || strings.Contains(seenInput, "EXCLUDED_OUT") {
		t.Errorf("unexpected Turn input: %q", seenInput)
	}
	if len(a.pendingContext) != 0 {
		t.Errorf("pendingContext should clear after Turn")
	}
}

func TestInterruptStates(t *testing.T) {
	a := &App{}
	if a.Interrupt() {
		t.Fatal("Interrupt when idle should report false")
	}
	ctx, done, err := a.begin()
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if !a.Interrupt() {
		t.Fatal("first Interrupt while running should report true")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", ctx.Err())
	}
	if a.Interrupt() {
		t.Fatal("second Interrupt while unwinding should report false")
	}
}

func TestInteractiveChangeSummary(t *testing.T) {
	for _, check := range []string{"", "  ", "echo passed"} {
		t.Run("verify_"+check, func(t *testing.T) {
			t.Setenv("THEENGINE_HOME", t.TempDir())
			dir := t.TempDir()
			t.Chdir(dir)
			client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
				if n == 1 {
					return llmtest.SSE(llmtest.ToolDelta(0, "w", "write", `{"path":"file.txt","content":"added"}`))
				}
				return llmtest.SSE(llmtest.TextDelta("done"))
			})
			var summary string
			u := &choiceWorkspaceFrontend{}
			u.onLog = func(line string) {
				if strings.Contains(line, "file changed") {
					summary = line
				}
			}
			cfg := config.Config{BaseURL: client.BaseURL, Model: "fixture", MaxSteps: 5, Permission: permissions.Allow}
			if check != "" {
				cfg.Verify = []string{check}
			}
			a := New(cfg, u, true, "test")
			defer a.Close()
			if err := a.Load(session.New(dir, "fixture")); err != nil {
				t.Fatal(err)
			}
			if banner := a.banner(); strings.Contains(banner, "fixture") || strings.Contains(banner, "session ") || !strings.Contains(banner, "/help") {
				t.Fatal(banner)
			}
			if err := a.Turn("write a file"); err != nil {
				t.Fatal(err)
			}
			want := "1 file changed · +1 −0"
			if strings.TrimSpace(check) != "" {
				want += " · ✓ Verified"
			}
			if summary != want {
				t.Fatalf("summary = %q, want %q", summary, want)
			}
		})
	}
}

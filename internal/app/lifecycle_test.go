package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
)

func submitTestPrompt(a *App, u *coreTestFrontend, prompt string) error {
	if a.interactive {
		u.input = prompt
		a.Interactive()
		return nil
	}
	return a.Turn(prompt)
}

func TestInterruptedSessionResume(t *testing.T) {
	for _, phase := range []string{"stream", "tool", "follow-up"} {
		for _, interactive := range []bool{false, true} {
			if phase == "follow-up" && !interactive {
				continue
			}
			mode := "headless"
			if interactive {
				mode = "interactive"
			}
			t.Run(phase+"/"+mode, func(t *testing.T) {
				t.Setenv("THEENGINE_HOME", t.TempDir())
				cwd := t.TempDir()
				t.Chdir(cwd)

				client := llmtest.StreamServer(t, func(n int, req llm.ChatRequest, w http.ResponseWriter, r *http.Request) {
					switch n {
					case 1:
						io.WriteString(w, llmtest.SSE(llmtest.TextDelta("saved baseline")))
					case 2:
						switch phase {
						case "stream":
							stream := llmtest.SSE(
								llmtest.ToolDelta(0, "partial-call", "write", `{"path":"unexpected.txt","content":"partial"}`),
								llmtest.TextDelta("partial response"),
							)
							io.WriteString(w, strings.TrimSuffix(stream, "data: [DONE]\n\n"))
							w.(http.Flusher).Flush()
							select {
							case <-r.Context().Done():
							case <-time.After(5 * time.Second):
								t.Error("client did not cancel the pending model stream")
							}
						case "tool":
							io.WriteString(w, llmtest.SSE(
								llmtest.ToolDelta(0, "done", "write", `{"path":"completed.txt","content":"complete"}`),
								llmtest.ToolDelta(1, "running", "bash", `{"command":"echo waiting-to-cancel; sleep 10"}`),
								llmtest.ToolDelta(2, "pending", "write", `{"path":"unexpected.txt","content":"pending"}`),
							))
						case "follow-up":
							io.WriteString(w, llmtest.SSE(llmtest.TextDelta("settled response")))
						}
					case 3:
						if req.Messages[len(req.Messages)-1].Content != "resume prompt" {
							t.Errorf("unexpected request before resume: %+v", req.Messages[len(req.Messages)-1])
						}
						for _, m := range req.Messages {
							if strings.Contains(m.Content, "discard") || strings.Contains(m.Content, "partial response") {
								t.Errorf("unsettled message reached resumed model: %+v", m)
							}
						}
						io.WriteString(w, llmtest.SSE(llmtest.TextDelta("resumed")))
					default:
						t.Errorf("unexpected model request %d", n)
					}
				})
				cfg := config.Config{BaseURL: client.BaseURL, Model: "fixture", MaxSteps: 4, Permission: permissions.Allow}
				u := &coreTestFrontend{}
				a := New(cfg, u, interactive, "test")
				defer a.Close()
				s := session.New(cwd, cfg.Model)
				a.Load(s)
				if err := submitTestPrompt(a, u, "baseline prompt"); err != nil || u.text.String() != "saved baseline" {
					t.Fatalf("seed turn = %q, %v", u.text.String(), err)
				}

				interrupt := func() {
					if !a.Interrupt() {
						t.Error("no active operation to interrupt")
					}
					if u.busy != nil {
						u.busy("discard rejected submission")
					}
				}
				u.onText = func(text string) {
					if u.busy != nil {
						u.busy("/queue discard queued follow-up")
						if phase == "stream" {
							u.busy("discard queued steering")
						}
					}
					if phase == "stream" {
						interrupt()
					}
				}
				u.onLog = func(line string) {
					if phase == "tool" && line == "  │ waiting-to-cancel" {
						if u.busy != nil {
							u.busy("/queue discard queued follow-up")
						}
						interrupt()
					}
					if phase == "follow-up" && strings.HasPrefix(line, "▸ follow-up:") {
						interrupt()
					}
				}
				prompt := "active prompt"
				if phase == "stream" {
					prompt = "discard interrupted prompt"
				}
				err := submitTestPrompt(a, u, prompt)
				if interactive {
					if !slices.Equal(u.errors, []string{"interrupted"}) {
						t.Fatalf("interactive errors = %q", u.errors)
					}
					want := []string{"discard rejected submission", "discard queued follow-up"}
					if phase == "stream" {
						want = append(want, "discard queued steering")
					}
					slices.Sort(want)
					slices.Sort(u.restored)
					if !slices.Equal(u.restored, want) {
						t.Errorf("restored inputs = %q, want %q", u.restored, want)
					}
				} else if !errors.Is(err, context.Canceled) {
					t.Fatalf("headless error = %v, want canceled", err)
				}
				if _, err := os.Stat("unexpected.txt"); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("incomplete or pending tool wrote a file: %v", err)
				}

				saved, err := session.LoadInDir(s.ID, cwd)
				if err != nil {
					t.Fatal(err)
				}
				for _, msg := range saved.Messages {
					if strings.Contains(msg.Content, "discard") || strings.Contains(msg.Content, "partial response") {
						t.Errorf("unsettled message was saved: %+v", msg)
					}
				}
				switch phase {
				case "stream":
					if len(saved.Messages) != 3 {
						t.Fatalf("stream cancellation changed the settled baseline: %+v", saved.Messages)
					}
				case "tool":
					if len(saved.Messages) != 8 {
						t.Fatalf("expected settled tool batch: %+v", saved.Messages)
					}
					for i, id := range []string{"done", "running", "pending"} {
						call, result := saved.Messages[4].ToolCalls[i], saved.Messages[5+i]
						if call.ID != id || result.Role != "tool" || result.ToolCallID != id {
							t.Errorf("unpaired call and result: %+v %+v", call, result)
						}
						if i == 0 && !strings.Contains(result.Content, "wrote 8 bytes") ||
							i > 0 && !strings.Contains(result.Content, "context canceled") {
							t.Errorf("unexpected result for %s: %q", id, result.Content)
						}
					}
				case "follow-up":
					if len(saved.Messages) != 5 || saved.Messages[4].Content != "settled response" {
						t.Fatalf("follow-up cancellation lost the previous answer: %+v", saved.Messages)
					}
				}
				resumedUI := &coreTestFrontend{}
				resumed := New(cfg, resumedUI, interactive, "test")
				defer resumed.Close()
				a.Close()
				if err := resumed.Load(saved); err != nil {
					t.Fatal(err)
				}
				if err := submitTestPrompt(resumed, resumedUI, "resume prompt"); err != nil || resumedUI.text.String() != "resumed" {
					t.Fatalf("resume = %q, %v", resumedUI.text.String(), err)
				}
			})
		}
	}
}

func TestDeniedToolAndStepLimit(t *testing.T) {
	for _, mode := range []string{"interactive", "headless"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("THEENGINE_HOME", t.TempDir())
			cwd := t.TempDir()
			t.Chdir(cwd)
			interactive := mode == "interactive"
			client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
				switch n {
				case 1:
					return llmtest.SSE(llmtest.ToolDelta(0, "deny", "write", `{"path":"blocked.txt","content":"no"}`), llmtest.TextDelta("working"))
				case 2:
					result := req.Messages[3]
					if result.ToolCallID != "deny" || !strings.Contains(result.Content, "permission denied") {
						t.Errorf("missing paired denial: %+v", result)
					}
					if interactive && req.Messages[len(req.Messages)-1].Content != "steer first" {
						t.Errorf("steering did not precede follow-ups: %+v", req.Messages)
					}
					return llmtest.SSE(llmtest.ToolDelta(0, "last", "read", `{"path":"missing.txt"}`))
				case 3:
					for _, m := range req.Messages {
						if strings.Contains(m.Content, "discard") {
							t.Errorf("step limit leaked queued input: %+v", m)
						}
					}
					return llmtest.SSE(llmtest.TextDelta("next run"))
				default:
					t.Errorf("unexpected request %d", n)
					return ""
				}
			})
			asked := 0
			u := &coreTestFrontend{approve: func(string) string { asked++; return "n" }}
			u.onText = func(text string) {
				if u.busy != nil && text == "working" {
					u.busy("/queue discard follow-up")
					u.busy("steer first")
					u.busy("discard next steer")
				}
			}
			a := New(config.Config{BaseURL: client.BaseURL, Model: "fixture", MaxSteps: 2, Permission: permissions.Ask}, u, interactive, "test")
			defer a.Close()
			s := session.New(cwd, "fixture")
			a.Load(s)
			err := submitTestPrompt(a, u, "first prompt")
			if interactive {
				if asked != 1 || len(u.errors) != 1 || !strings.Contains(u.errors[0], "stopped after 2 steps") {
					t.Fatalf("asked = %d, errors = %q", asked, u.errors)
				}
			} else if asked != 0 || err == nil || !strings.Contains(err.Error(), "stopped after 2 steps") {
				t.Fatalf("asked = %d, headless error = %v", asked, err)
			}
			if _, err := os.Stat("blocked.txt"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("denied write changed the filesystem: %v", err)
			}
			saved, err := session.Load(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			if last := saved.Messages[len(saved.Messages)-1]; last.ToolCallID != "last" {
				t.Errorf("step limit lost the last settled tool: %+v", last)
			}
			if err := submitTestPrompt(a, u, "next prompt"); err != nil || !strings.HasSuffix(u.text.String(), "next run") {
				t.Fatalf("next run = %q, %v", u.text.String(), err)
			}
		})
	}
}

func TestCompactionPreservesPromptAndToolExchangeAfterReload(t *testing.T) {
	// Local skills change the initial prompt size and can trigger compaction
	// before the scripted tool call.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("BRAVE_SEARCH_API_KEY", "")
	for _, mode := range []string{"automatic", "manual"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("THEENGINE_HOME", t.TempDir())
			cwd := t.TempDir()
			t.Chdir(cwd)
			largeResult := strings.Repeat("recent tool output for the active request\n", 280)
			if err := os.WriteFile("large.txt", []byte(largeResult), 0o600); err != nil {
				t.Fatal(err)
			}
			history := []llm.Message{
				{Role: "user", Content: "old workspace detail " + strings.Repeat("old ", 1200)},
				{Role: "assistant", Content: "previous answer"},
			}
			readCall := llm.ToolCall{ID: "read-id", Type: "function", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"large.txt"}`}}
			if mode == "manual" {
				history = append(history,
					llm.Message{Role: "user", Content: "active request"},
					llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{readCall}},
					llm.Message{Role: "tool", ToolCallID: readCall.ID, Content: largeResult},
					llm.Message{Role: "assistant", Content: "checked the output"},
				)
			}
			// Older snapshots can omit the working directory and system message.
			legacy := &session.Session{ID: "legacy", Model: "fixture", Created: time.Now(), Messages: history}
			if err := legacy.Save(); err != nil {
				t.Fatal(err)
			}
			s, err := session.LoadInDir(legacy.ID, cwd)
			if err != nil {
				t.Fatal(err)
			}
			var summarized atomic.Bool
			client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
				if len(req.Tools) == 0 {
					summarized.Store(true)
					prefix := req.Messages[1].Content
					if !strings.Contains(prefix, "old workspace detail") || strings.Contains(prefix, "active request") {
						t.Errorf("compaction received the wrong prefix: %q", prefix)
					}
					return llmtest.SSE(llmtest.TextDelta("remember the old workspace"))
				}
				if mode == "automatic" && n == 1 {
					if req.Messages[1].Content != history[0].Content {
						t.Error("legacy snapshot lost its first user message")
					}
					return llmtest.SSE(
						llmtest.ToolDelta(0, readCall.ID, readCall.Function.Name, readCall.Function.Arguments),
						map[string]any{"usage": map[string]int{"prompt_tokens": 7600}},
					)
				}
				if !summarized.Load() {
					t.Error("chat continued without compaction")
				}
				assertCompactedExchange(t, req.Messages, readCall.ID)
				return llmtest.SSE(llmtest.TextDelta("ready to continue"))
			})
			cfg := config.Config{BaseURL: client.BaseURL, Model: "fixture", MaxSteps: 4, ContextWindow: 10000, Permission: permissions.Allow}
			u := &coreTestFrontend{}
			a := New(cfg, u, mode == "manual", "test")
			defer a.Close()
			// Endpoint confirmation has already happened for this fixture.
			s.Endpoint = modelTarget{client: client}.fingerprint()
			if err := a.Load(s); err != nil {
				t.Fatal(err)
			}
			prompt := "active request"
			if mode == "manual" {
				prompt = "/compact"
			}
			if err := submitTestPrompt(a, u, prompt); err != nil || len(u.errors) > 0 {
				t.Fatalf("compaction run = %v, frontend errors = %q", err, u.errors)
			}
			saved, err := session.LoadInDir(legacy.ID, cwd)
			if err != nil {
				t.Fatal(err)
			}
			assertCompactedExchange(t, saved.Messages, readCall.ID)
			if !slices.ContainsFunc(saved.History, func(m llm.Message) bool { return m.Content == history[0].Content }) {
				t.Error("working context compaction discarded the original transcript")
			}
			cfg.ContextWindow = 0
			resumedUI := &coreTestFrontend{}
			resumed := New(cfg, resumedUI, mode != "manual", "test")
			defer resumed.Close()
			a.Close()
			if err := resumed.Load(saved); err != nil {
				t.Fatal(err)
			}
			if err := submitTestPrompt(resumed, resumedUI, "continue from here"); err != nil || resumedUI.text.String() != "ready to continue" {
				t.Fatalf("resume = %q, %v", resumedUI.text.String(), err)
			}
		})
	}
}

func assertCompactedExchange(t *testing.T, messages []llm.Message, callID string) {
	t.Helper()
	var prompt, summary, exchange bool
	for i, m := range messages {
		prompt = prompt || m.Role == "user" && strings.Contains(m.Content, "active request")
		summary = summary || strings.Contains(m.Content, "remember the old workspace")
		if len(m.ToolCalls) == 1 && m.ToolCalls[0].ID == callID && i+1 < len(messages) {
			result := messages[i+1]
			exchange = result.ToolCallID == callID && strings.Contains(result.Content, "recent tool output")
			if !exchange {
				t.Errorf("matched %s result %s: %.150s", m.ToolCalls[0].ID, result.ToolCallID, result.Content)
			}
		}
	}
	if !prompt || !summary || !exchange {
		t.Errorf("compacted context preserved prompt=%t, summary=%t, tool exchange=%t", prompt, summary, exchange)
	}
}

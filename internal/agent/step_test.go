package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func TestSteerBeforeToolBoundary(t *testing.T) {
	for _, buffered := range []bool{true, false} {
		name := "stream"
		if buffered {
			name = "buffered"
		}
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cancelled := make(chan struct{})
			client := llmtest.StreamServer(t, func(n int, req llm.ChatRequest, w http.ResponseWriter, r *http.Request) {
				if n == 1 {
					chunk := llmtest.TextDelta("working")
					if buffered {
						io.WriteString(w, llmtest.SSE(chunk, llmtest.ToolDelta(0, "late", "write", `{"path":"late","content":"wrong"}`)))
					} else {
						io.WriteString(w, strings.TrimSuffix(llmtest.SSE(chunk), "data: [DONE]\n\n"))
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
							close(cancelled)
						case <-time.After(3 * time.Second):
							t.Error("provider connection was not cancelled")
						}
					}
					return
				}
				if n != 2 || last(req.Messages).Content != "do not write" {
					t.Errorf("unexpected next request %d: %+v", n, req.Messages)
				}
				io.WriteString(w, llmtest.SSE(llmtest.TextDelta("stopped")))
			})
			a := &Agent{LLM: client, Tools: tools.Native(), MaxSteps: 3, Messages: []llm.Message{{Role: "system"}}}
			var events []Event
			a.OnEvent = func(e Event) {
				events = append(events, e)
				if e.Kind == TextDelta && e.Text == "working" && !a.QueueInput(context.Background(), "do not write", false) {
					t.Error("steer rejected")
				}
			}
			answer, err := a.Run(t.Context(), "start")
			if err != nil || answer != "stopped" {
				t.Fatalf("result=%q err=%v", answer, err)
			}
			if !buffered {
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("request still active")
				}
			}
			if _, err := os.Stat("late"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("late write reached disk: %v", err)
			}
			var steered bool
			for i, e := range events {
				if e.Sequence != uint64(i+1) || e.RunID == "" || e.RunID != events[0].RunID || e.PromptID == "" || e.Kind == ToolEvent {
					t.Fatalf("invalid event %+v", e)
				}
				if e.Kind == TurnEnd && e.Outcome == Superseded {
					steered = true
				}
			}
			end := events[len(events)-1]
			if !steered || end.Outcome != Complete || end.PromptID == events[0].PromptID {
				t.Fatalf("final event: %+v", end)
			}
		})
	}
}

func TestOverflowRetryShrinksAndPreservesPrompt(t *testing.T) {
	for _, mode := range []string{"success", "still excessive", "nothing to shrink"} {
		t.Run(mode, func(t *testing.T) {
			client := llmtest.StreamServer(t, func(n int, req llm.ChatRequest, w http.ResponseWriter, r *http.Request) {
				if n > 3 || (mode == "nothing to shrink" && n > 1) {
					t.Errorf("unexpected retry %d", n)
				}
				if n == 2 {
					if len(req.Tools) != 0 {
						t.Error("expected summary request")
					}
					io.WriteString(w, llmtest.SSE(llmtest.TextDelta("old facts")))
					return
				}
				if n == 3 {
					if !strings.Contains(last(req.Messages).Content, "current prompt") || estimate(req.Messages) > 500 {
						t.Errorf("lost prompt or failed to shrink: %+v", req.Messages)
					}
					if mode == "success" {
						io.WriteString(w, llmtest.SSE(llmtest.TextDelta("done")))
						return
					}
				}
				http.Error(w, `{"error":{"code":"context_length_exceeded"}}`, 400)
			})
			history := []llm.Message{{Role: "system"}}
			if mode != "nothing to shrink" {
				history = append(history, llm.Message{Role: "user", Content: strings.Repeat("old text ", 2400)}, llm.Message{Role: "assistant", Content: "prior"})
			}
			a := &Agent{LLM: client, Tools: tools.Native(), MaxSteps: 1, Messages: history}
			answer, err := a.Run(t.Context(), "current prompt")
			if mode == "success" {
				if err != nil || answer != "done" || a.Stats().Steps != 1 {
					t.Fatalf("answer=%q error=%v", answer, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "reduce") || len(a.Messages) != len(history) {
				t.Fatalf("error=%v history length=%d", err, len(a.Messages))
			}
		})
	}
}

func TestJournalFailureStopsBatch(t *testing.T) {
	t.Chdir(t.TempDir())
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.ToolDelta(0, "one", "write", `{"path":"first","content":"x"}`), llmtest.ToolDelta(1, "two", "write", `{"path":"second","content":"x"}`))
	})
	diskErr := errors.New("disk full")
	a := &Agent{LLM: client, Tools: tools.Native(), MaxSteps: 1, Journal: func(e ToolActivity) error {
		if e.State == ToolRunning {
			return diskErr
		}
		return nil
	}}
	if _, err := a.Run(context.Background(), "go"); !errors.Is(err, diskErr) {
		t.Fatalf("err=%v", err)
	}
	for _, path := range []string{"first", "second"} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("executed %q despite journal failure", path)
		}
	}
}

func TestRepeatedCompactionKeepsLatestSteeringAndCallPair(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(llmtest.TextDelta("retained state"))
	})
	prompt := llm.Message{Role: "user", Content: "original request"}
	steer := llm.Message{Role: "user", Content: "keep it read-only"}
	a := &Agent{LLM: client, Messages: []llm.Message{{Role: "system"}, prompt, {Role: "assistant", Content: "draft"}, steer}}
	pins := contextPins{at: 1, prompt: prompt, steerAt: 3, steer: steer}
	for _, id := range []string{"first", "second"} {
		a.Messages = append(a.Messages,
			llm.Message{Role: "assistant", Content: strings.Repeat("older information", 1000)},
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id}}},
			llm.Message{Role: "tool", ToolCallID: id, Content: "latest result"})
		if err := a.compact(t.Context(), &pins, true); err != nil {
			t.Fatal(err)
		}
		if len(a.Messages) != 4 || !strings.Contains(a.Messages[1].Content, prompt.Content) || !strings.Contains(a.Messages[1].Content, steer.Content) || a.Messages[2].ToolCalls[0].ID != id || a.Messages[3].ToolCallID != id {
			t.Fatalf("invalid retained messages: %+v", a.Messages)
		}
	}
}

func TestSteerDuringPreparation(t *testing.T) {
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n != 1 || last(req.Messages).Content != "updated" {
			t.Errorf("unexpected model request %d: %+v", n, req.Messages)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	a := &Agent{LLM: client, MaxSteps: 2}
	a.OnEvent = func(e Event) {
		if e.Kind == TurnStart && e.Step == 1 {
			a.QueueInput(context.Background(), "updated", false)
		}
	}
	if answer, err := a.Run(t.Context(), "original"); err != nil || answer != "ok" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
}

func TestBoundedReadersAndWritableBarrier(t *testing.T) {
	var active, finished atomic.Int32
	ready := make(chan struct{})
	task := &tools.Tool{Name: "task", ReadOnly: true, Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
		if string(raw) == "{}" {
			if active.Load() != 0 || finished.Load() != 10 {
				t.Error("writable task overlapped reads")
			}
			return "writer", nil
		}
		count := active.Add(1)
		defer active.Add(-1)
		if count > 4 {
			t.Errorf("too many readers: %d", count)
		}
		if count == 4 && finished.Load() == 0 {
			close(ready)
		}
		select {
		case <-ready:
			finished.Add(1)
			return "reader", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	a := &Agent{Tools: []*tools.Tool{task}}
	calls := make([]llm.ToolCall, 11)
	for i := range calls {
		calls[i].Function = llm.FunctionCall{Name: "task", Arguments: "{\"readonly\":true}"}
	}
	calls[10].Function.Arguments = "{}"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	msgs, _, err := a.runTools(ctx, calls, false, newTurnTracker(1))
	if err != nil || finished.Load() != 10 || last(msgs).Content != "writer" {
		t.Fatalf("unexpected dispatch finished=%d err=%v", finished.Load(), err)
	}
}

func TestDuplicateReadsRespectWriteBarrier(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("state", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Tools: tools.Native()}
	read := llm.FunctionCall{Name: "read", Arguments: `{"path":"state"}`}
	write := llm.FunctionCall{Name: "write", Arguments: `{"path":"state","content":"new"}`}
	calls := []llm.ToolCall{{ID: "a", Function: read}, {ID: "b", Function: read}, {ID: "c", Function: write}, {ID: "d", Function: read}}
	msgs, _, err := a.runTools(t.Context(), calls, false, newTurnTracker(1))
	if err != nil || len(msgs) != 4 || !strings.Contains(msgs[0].Content, "old") || msgs[1].ToolCallID != "b" || !strings.Contains(msgs[1].Content, "Duplicate") || !strings.Contains(msgs[3].Content, "new") {
		t.Fatalf("%+v: %v", msgs, err)
	}
}

func TestModelUsageSnapshots(t *testing.T) {
	a := &Agent{Model: "first"}
	a.recordUsage(llm.Usage{PromptTokens: 40})
	before := a.Stats()
	a.Model = "second"
	a.recordUsage(llm.Usage{PromptTokens: 80})
	a.recordUsage(llm.Usage{PromptTokens: 100, Cost: new(2.0)})
	after := a.Stats()
	if len(before.Unpriced) != 1 || after.Unpriced["first"].Input != 40 || after.Unpriced["second"].Input != 80 || after.Cost != 2 {
		t.Fatalf("before=%+v after=%+v", before, after)
	}
}

func TestAutoCompactThreshold(t *testing.T) {
	for _, tokens := range []int{284999, 285000} {
		var compacted atomic.Bool
		client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
			if req.Messages[0].Content == compactPrompt {
				compacted.Store(true)
				return llmtest.SSE(llmtest.TextDelta("summary"))
			}
			return llmtest.SSE(llmtest.TextDelta("done"))
		})
		prompt := llm.Message{Role: "user", Content: "go"}
		history := []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "old question"},
			{Role: "assistant", Content: "old answer"},
		}
		a := &Agent{LLM: client, ContextWindow: 300000, Messages: history,
			usage: tokens - estimate([]llm.Message{prompt}), usageAt: len(history)}
		if _, err := a.Run(context.Background(), prompt.Content); err != nil {
			t.Fatal(err)
		}
		if compacted.Load() != (tokens >= 285000) {
			t.Errorf("at %d tokens, compacted = %v", tokens, compacted.Load())
		}
	}
}

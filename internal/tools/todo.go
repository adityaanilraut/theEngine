package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// TodoItem is a single item in an agent's plan.
type TodoItem struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// TodoStore holds the current plan for an agent session so it can be persisted
// across turns, sessions, and context compaction.
type TodoStore struct {
	mu    sync.Mutex
	items []TodoItem
}

func NewTodoStore(items ...TodoItem) *TodoStore {
	return &TodoStore{items: slices.Clone(items)}
}

func (s *TodoStore) Items() []TodoItem {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.items)
}

func (s *TodoStore) Set(items []TodoItem) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = slices.Clone(items)
}

// Format renders the current plan as indented checklist lines, or "" if empty.
func (s *TodoStore) Format() string {
	items := s.Items()
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	for _, t := range items {
		mark := "[ ]"
		switch t.Status {
		case "completed":
			mark = "[x]"
		case "in_progress":
			mark = "[~]"
		}
		fmt.Fprintf(&b, "\n  %s %s", mark, t.Content)
	}
	return b.String()
}

// Tool returns the todo_write tool backed by this store.
func (s *TodoStore) Tool(log func(string)) *Tool {
	return &Tool{
		Name:        "todo_write",
		Description: "Create or update the plan for multi-step work. Always send the complete list. Keep exactly one item in_progress while working and mark items completed as soon as they are done.",
		Params: Object([]string{"todos"}, map[string]any{"todos": map[string]any{
			"type": "array",
			"items": Object([]string{"content", "status"}, map[string]any{
				"content": Param("string", "Task description"),
				"status":  map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
			}),
		}}),
		MainArgKey: "-",
		ReadOnly:   true,
		Run: Typed(func(ctx context.Context, in struct{ Todos []TodoItem }) (string, error) {
			for i, t := range in.Todos {
				if strings.TrimSpace(t.Content) == "" {
					return "", fmt.Errorf("todo %d: content is required", i+1)
				}
				switch t.Status {
				case "pending", "in_progress", "completed":
				default:
					return "", fmt.Errorf("todo %d: invalid status %q (must be pending, in_progress or completed)", i+1, t.Status)
				}
			}
			s.Set(in.Todos)
			if log != nil {
				log("plan:" + s.Format())
			}
			return "Plan updated.", nil
		}),
	}
}

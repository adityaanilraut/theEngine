package tools

import (
	"context"
	"encoding/json"
	"os"
	"testing"
)

func TestInvalidMutationsLeaveFileUntouched(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("state", []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tool := range Native() {
		var invalid []string
		switch tool.Name {
		case "write", "write_file":
			invalid = []string{
				`{"path":"state"}`,
				`{"path":"state","content":null}`,
				`{"path":"state","content":42}`,
				`{"path":"state","Content":"oops"}`,
				`{"path":"state","content":"ok","content":"oops"}`,
				`{"path":"state","content":"ok","content_extra":true}`,
			}
		case "edit", "edit_file":
			invalid = []string{
				`{"path":"state","old_string":"keep"}`,
				`{"path":"state","old_string":"keep","new_string":null}`,
				`{"path":"state","edits":[{"old_string":"keep"}]}`,
				`{"path":"state","edits":[{"old_string":"keep","new_string":"ok","new_string":"oops"}]}`,
				`{"path":"state","edits":[{"old_string":"keep","new_string":""}],"replace_all":false}`,
			}
		default:
			continue
		}
		for _, raw := range invalid {
			if _, err := tool.Prepare(json.RawMessage(raw)); err == nil {
				t.Errorf("%s prepared %s", tool.Name, raw)
			}
			if _, err := tool.Run(t.Context(), json.RawMessage(raw)); err == nil {
				t.Errorf("%s executed %s", tool.Name, raw)
			}
			if content, err := os.ReadFile("state"); err != nil || string(content) != "keep" {
				t.Fatalf("%s changed file for %s: %q, %v", tool.Name, raw, content, err)
			}
		}
	}
}

func TestPreparedExplicitDeletion(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		tool *Tool
		raw  string
		want string
	}{
		{writeFile(), `{"path":"state","content":"keep drop"}`, "keep drop"},
		{editFile(), `{"path":"state","old_string":" drop","new_string":""}`, "keep"},
		{editFile(), `{"path":"state","edits":[{"old_string":"p","new_string":""}]}`, "kee"},
		{writeFile(), `{"path":"state","content":""}`, ""},
	} {
		raw := json.RawMessage(tc.raw)
		call, err := tc.tool.Prepare(raw)
		if err != nil {
			t.Fatal(err)
		}
		clear(raw) // callers may reuse their input buffer
		if call.Concurrent || !call.MayWrite || call.Target != "state" {
			t.Fatalf("invalid file effects: %+v", call)
		}
		if _, err := call.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile("state"); err != nil || string(data) != tc.want {
			t.Fatalf("after %s got %q, %v", tc.raw, data, err)
		}
	}
}

func TestPreparedScheduling(t *testing.T) {
	task := &Tool{Name: "task", ReadOnly: true}
	for _, tc := range []struct {
		tool                 *Tool
		raw                  string
		concurrent, mayWrite bool
	}{
		{task, `{"readonly":true}`, true, false},
		{task, `{"readonly":false}`, false, true},
		{task, `{}`, false, true},
		{&Tool{Name: "external"}, `{}`, false, true},
		{readFile(""), `{"path":"a"}`, true, false},
		{NewTodoStore().Tool(nil), `{"todos":[]}`, false, false},
		{bash(nil), `{"command":"pwd"}`, false, true},
	} {
		call, err := tc.tool.Prepare(json.RawMessage(tc.raw))
		if err != nil || call.Concurrent != tc.concurrent || call.MayWrite != tc.mayWrite {
			t.Errorf("%s(%s) = %+v, %v", tc.tool.Name, tc.raw, call, err)
		}
	}
}

func TestPrepareRejectsInvalidObjectAndRespectsCancellation(t *testing.T) {
	tool := &Tool{Name: "noop", Run: func(context.Context, json.RawMessage) (string, error) {
		t.Fatal("dispatched after cancellation")
		return "", nil
	}}
	for _, raw := range []string{`null`, `[]`, `{"x":1}{}`, `{"missing":`, `{"nested":[{"A":1,"a":2}]}`} {
		if _, err := tool.Prepare(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	call, err := tool.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := call.Run(ctx); err != context.Canceled {
		t.Fatalf("cancelled call: %v", err)
	}
}

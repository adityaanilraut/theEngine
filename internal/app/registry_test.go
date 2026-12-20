package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func TestMCPDiscoveryIsLocalAndPermissionChecked(t *testing.T) {
	a := workflowApp(t, func(step int, req llm.ChatRequest) string {
		data, _ := json.Marshal(req.Tools)
		defs := string(data)
		for _, name := range []string{"read", "task", "tool_search"} {
			if !strings.Contains(defs, `"name":"`+name+`"`) {
				t.Errorf("missing %s", name)
			}
		}
		if strings.Contains(defs, "mcp__private") || strings.Contains(defs, "mcp__repo__other") {
			t.Error("unselected MCP schema leaked")
		}
		loaded := strings.Contains(defs, `"name":"mcp__repo__issues"`)
		if loaded != (step > 1) {
			t.Errorf("step %d, loaded %t", step, loaded)
		}
		last := req.Messages[len(req.Messages)-1].Content
		switch step {
		case 1:
			return llmtest.SSE(llmtest.ToolDelta(0, "find", "tool_search", `{"query":"LIST issues"}`))
		case 2:
			if strings.Contains(last, "private") || !strings.Contains(last, "mcp__repo__issues") {
				t.Errorf("unexpected matches %q", last)
			}
			return llmtest.SSE(llmtest.ToolDelta(0, "run", "mcp__repo__issues", `{}`))
		default:
			if !strings.Contains(last, "permission denied by user") {
				t.Errorf("missing denial %q", last)
			}
			return llmtest.SSE(llmtest.TextDelta("done"))
		}
	})
	a.perm.Mode = permissions.Ask
	a.perm.Deny = []string{"mcp__private__*"}
	asked := 0
	a.perm.Ask = func(ctx context.Context, r permissions.Request) (string, error) {
		asked++
		if r.Tool != "mcp__repo__issues" {
			t.Errorf("unexpected approval for %q", r.Tool)
		}
		return "n", nil
	}
	for i := range 12 {
		tool := &tools.Tool{
			Name:        fmt.Sprintf("mcp__repo__other%d", i),
			Description: "Other operation",
			Params:      tools.Object(nil, map[string]any{}),
			Run: func(context.Context, json.RawMessage) (string, error) {
				t.Error("unexpected execution")
				return "", nil
			},
		}
		switch i {
		case 0:
			tool.Name, tool.Description = "mcp__repo__issues", "List issues"
		case 1:
			tool.Name, tool.Description = "mcp__private__issues", "List private issues"
		}
		a.tools = append(a.tools, tool)
	}
	a.refreshAgent()
	if err := a.Turn("check connected issues"); err != nil {
		t.Fatal(err)
	}
	if asked != 1 {
		t.Fatalf("approval count = %d", asked)
	}

	// Rebuilding the registry, changing mode and delegating each get a
	// new filtered view. No selection state belongs to the shared tools.
	fresh := a.newAgent(false, nil, subagentOptions{})
	if !slices.ContainsFunc(fresh.Tools, func(t *tools.Tool) bool { return t.Name == "mcp__repo__issues" && t.Deferred() }) {
		t.Fatal("selection leaked across agents")
	}
	sub := a.newAgent(true, nil, subagentOptions{Tools: []string{"read_file", "mcp__repo__issues"}})
	if len(sub.Tools) != 2 || sub.Tools[0].Name != "read" || sub.Tools[1].Name != "mcp__repo__issues" || sub.Tools[1].Deferred() {
		t.Fatal("unexpected profile tools")
	}
	a.setPlanning(true)
	for _, tool := range a.agent.Tools {
		if !tool.ReadOnly || strings.HasPrefix(tool.Name, "mcp__") || tool.Name == "tool_search" {
			t.Errorf("unexpected plan tool %s", tool.Name)
		}
	}
}

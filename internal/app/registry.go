package app

import (
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

type toolScope struct {
	child, planning, readonly bool
	allow                     []string
}

func (s toolScope) includes(t *tools.Tool) bool {
	return s.allow == nil || slices.ContainsFunc(s.allow, t.Matches)
}

// agentTools builds a fresh tool list for each role. A profile may narrow
// that list, but cannot grant tools excluded by the session or its mode.
func (app *App) agentTools(scope toolScope, log func(string)) ([]*tools.Tool, *tools.TodoStore) {
	var selected []*tools.Tool
	add := func(group ...*tools.Tool) {
		for _, t := range group {
			if scope.includes(t) {
				selected = append(selected, t)
			}
		}
	}
	for _, t := range app.tools {
		if scope.readonly && !t.ReadOnly {
			continue
		}
		// Exclude blocked connectors from search results and server hints.
		if strings.HasPrefix(t.Name, "mcp__") && (scope.planning || app.perm.BlocksTool(t)) {
			continue
		}
		switch t.Name {
		case "job_kill", "job_output":
			if scope.child || scope.planning {
				continue
			}
		case "bash":
			if scope.child {
				t = tools.ForegroundShell()
			}
		}
		add(t)
	}

	var todos *tools.TodoStore
	if !scope.readonly {
		if scope.child {
			todos = tools.NewTodoStore()
		} else {
			if app.todos == nil {
				app.todos = tools.NewTodoStore()
			}
			todos = app.todos
		}
		if tool := todos.Tool(log); scope.includes(tool) && !app.perm.BlocksTool(tool) {
			selected = append(selected, tool)
		} else {
			todos = nil
		}
		if !scope.child {
			add(app.taskTool(log))
			if app.goal != nil {
				add(app.goalTools()...)
			}
			if app.sess != nil {
				add(app.cronTools()...)
			}
		}
	}
	if scope.planning && !scope.child {
		add(app.submitPlanTool())
	}
	if app.interactive {
		add(app.notifyTool())
		if !scope.child {
			add(app.askTool())
		}
	}
	// Explicit profiles can use their selected tools even when they omit
	// the discovery tool. Denying search also keeps schemas directly visible.
	search := &tools.Tool{Name: "tool_search"}
	if scope.includes(search) && !app.perm.BlocksTool(search) {
		selected = tools.WithDiscovery(selected)
	}
	return selected, todos
}

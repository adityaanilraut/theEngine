package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/orchestration"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// Keep pending messages, reports and work queues scoped to the connection
// on which they originated, just like resumable child histories.
func (app *App) openTeam(id string, target modelTarget) (*orchestration.Registry, error) {
	key := sha256.Sum256([]byte(target.ref + "\x00" + target.fingerprint()))
	path := filepath.Join(config.HomeDir(), "teams", fmt.Sprintf("%s-%x.json", id, key[:12]))
	return orchestration.Open(path, app.cfg.MaxAgents, app.cfg.PeerMessaging)
}

func bindInbox(a *agent.Agent, team *orchestration.Registry, id string) {
	a.Inbox = func() (string, func() error) { return team.Inbox(id) }
	a.HasMail = func() bool { return team.Pending(id) }
	if id == orchestration.Main {
		team.Listen(id, a.Wake)
	}
}

func tightest(limits ...int) int {
	n := 0
	for _, limit := range limits {
		if limit > 0 && (n == 0 || limit < n) {
			n = limit
		}
	}
	return n
}

// Only presentation snapshots include estimates. Persist provider usage as-is.
func (app *App) displayUsage(sub *agent.Agent) agent.UsageStats {
	stats := sub.Stats()
	stats.Cost, _, _, stats.HasCost = estimateCost(sub.Model, stats, app.cfg.Pricing)
	return stats
}

func (app *App) trackAgent(id string, sub *agent.Agent, e agent.Event) {
	var status string
	switch e.Kind {
	case agent.TurnStart:
		status = "thinking"
	case agent.ChecksStart:
		status = "verifying"
	case agent.ToolEvent:
		if e.Tool.State != agent.ToolRunning || e.Tool.Update != "" {
			return
		}
		status = e.Tool.Name
		if status == "wait_agent" || status == "task" {
			status = "waiting"
		}
	case agent.TurnEnd, agent.RunEnd:
		status = "running"
	default:
		return
	}
	stats := app.displayUsage(sub)
	var dollars *float64
	if stats.HasCost {
		dollars = &stats.Cost
	}
	app.team.Update(id, status, stats.Steps, stats.PromptTokens+stats.CompletionTokens, dollars)
}

func jsonResult(value any, err error) (string, error) {
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(value)
	return string(b), err
}

func stringArray(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

func (app *App) coordinationTools(m member) []*tools.Tool {
	team := app.team
	id := cmp.Or(m.id, orchestration.Main)
	target := tools.Param("string", "Agent ID from list_agents, or main for the root")
	group := []*tools.Tool{{
		Name: "list_agents", Description: "List visible agents, their IDs, parents, tasks, usage and states.", ReadOnly: true, Params: tools.Object(nil, map[string]any{}),
		Run: tools.Typed(func(context.Context, struct{}) (string, error) { return jsonResult(team.List(id), nil) }),
	}}
	group = append(group, &tools.Tool{
		Name: "message_history", ReadOnly: true, MainArgKey: "id",
		Description: "Check sent and received messages and acknowledgements, optionally by message ID.",
		Params:      tools.Object(nil, map[string]any{"id": tools.Param("string", "Message ID returned by a send tool")}),
		Run: tools.Typed(func(_ context.Context, in struct{ ID string }) (string, error) {
			history := team.History(id)
			recent := make([]orchestration.Message, 0, 20)
			for i := len(history) - 1; i >= 0 && len(recent) < 20; i-- {
				msg := history[i]
				if in.ID != "" && msg.ID != in.ID {
					continue
				}
				if in.ID == "" {
					msg.Body = textutil.Truncate(msg.Body, 512)
				}
				recent = append(recent, msg)
			}
			return jsonResult(recent, nil)
		}),
	})
	for _, name := range []string{"agent_status", "wait_agent"} {
		props := map[string]any{"id": target}
		desc := "Read an agent's state and latest report."
		if name == "wait_agent" {
			desc = "Wait for a child to finish, returning its status and report."
			props["seconds"] = tools.Param("integer", "Timeout in seconds, default 30, maximum 300")
		}
		group = append(group, &tools.Tool{Name: name, Description: desc, ReadOnly: true, MainArgKey: "id", Params: tools.Object([]string{"id"}, props),
			Run: tools.Typed(func(ctx context.Context, in struct {
				ID      string
				Seconds int
			}) (string, error) {
				if in.Seconds < 0 || in.Seconds > 300 {
					return "", errors.New("invalid wait duration")
				}
				if name == "wait_agent" {
					in.Seconds = cmp.Or(in.Seconds, 30)
				}
				return jsonResult(team.Status(ctx, id, in.ID, time.Duration(in.Seconds)*time.Second))
			})})
	}
	for _, spec := range []struct{ name, kind, desc string }{
		{"send_message", "message", "Queue information for an agent's next model step. Delivery is acknowledged after checkpoint."},
		{"broadcast_message", "broadcast", "Send an update to all active agents in scope."},
		{"request_help", "help", "Ask the parent for help. Do not wait on a foreground parent."},
		{"handoff", "handoff", "Pass work context and artifact references to another agent. Resume it with task if inactive."},
	} {
		if spec.kind == "help" && m.parent == "" {
			continue
		}
		required := []string{"message"}
		props := map[string]any{"message": tools.Param("string", "Text, up to 8000 bytes"), "artifacts": stringArray("Optional paths or IDs, no automatic file access")}
		if spec.kind == "message" || spec.kind == "handoff" {
			props["to"] = target
			required = append(required, "to")
		}
		if spec.kind == "handoff" && id == orchestration.Main {
			props["task_id"] = tools.Param("string", "Also assign this pending board task to an idle direct child for the next run_board call")
		}
		group = append(group, &tools.Tool{Name: spec.name, Description: spec.desc, ReadOnly: true, MainArgKey: "to", Params: tools.Object(required, props),
			Run: tools.Typed(func(ctx context.Context, in struct {
				To, Message string
				TaskID      string `json:"task_id"`
				Artifacts   []string
			}) (string, error) {
				if spec.kind == "help" {
					in.To = m.parent
				}
				if in.TaskID != "" && id == orchestration.Main && spec.kind == "handoff" {
					call := &tools.PreparedCall{Tool: &tools.Tool{Name: "task_board", ReadOnly: true}, Target: "reassign"}
					if err := app.perm.Authorize(ctx, call, ""); err != nil {
						return "", err
					}
					return jsonResult(team.Handoff(in.TaskID, in.To, in.Message, in.Artifacts))
				}
				return jsonResult(team.Send(id, in.To, spec.kind, in.Message, in.Artifacts))
			})})
	}
	return group
}

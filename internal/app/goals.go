package app

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func (app *App) goalTools() []*tools.Tool {
	status := func(err error) (string, error) {
		if err != nil {
			return "", err
		}
		return app.goal.Snapshot().String(), nil
	}
	return []*tools.Tool{
		{
			Name:        "create_goal",
			Description: "Start a persistent objective only on explicit user request. Include its completion criterion.",
			MainArgKey:  "objective",
			Params: tools.Object([]string{"objective"}, map[string]any{
				"objective":            tools.Param("string", "User's objective"),
				"completion_criterion": tools.Param("string", "How to verify success"),
				"replace":              tools.Param("boolean", "Explicitly replace an existing goal"),
			}),
			Run: tools.Typed(func(_ context.Context, in struct {
				Objective string
				Criterion string `json:"completion_criterion"`
				Replace   bool
			}) (string, error) {
				if app.goal.Snapshot().Status == "active" {
					return "", errors.New("pause or cancel the active goal first")
				}
				return status(app.goal.Create(in.Objective, in.Criterion, in.Replace))
			}),
		},
		{
			Name:        "get_goal",
			Description: "Inspect the current goal, status, usage and limits.",
			ReadOnly:    true,
			Params:      tools.Object(nil, map[string]any{}),
			Run:         func(context.Context, json.RawMessage) (string, error) { return status(nil) }},
		{
			Name:        "set_goal_budget",
			Description: "Set an explicit goal budget requested by the user. Steps and tokens are cumulative. Time starts now.",
			MainArgKey:  "unit",
			Params: tools.Object([]string{"unit", "value"}, map[string]any{
				"unit":  tools.Param("string", "tokens, steps, seconds, minutes or hours"),
				"value": tools.Param("integer", "Positive limit"),
			}),
			Run: tools.Typed(func(_ context.Context, in struct {
				Unit  string
				Value int
			}) (string, error) {
				g := app.goal.Snapshot()
				switch in.Unit {
				case "steps", "turns":
					if g.StepLimit > 0 && in.Value > g.StepLimit {
						return "", errors.New("only /goal budget can raise the step limit")
					}
				case "tokens":
					if g.TokenLimit > 0 && in.Value > g.TokenLimit {
						return "", errors.New("only /goal budget can raise the token limit")
					}
				default:
					if !g.Deadline.IsZero() {
						return "", errors.New("only /goal budget can reset the deadline")
					}
				}
				return status(app.goal.Budget(in.Unit, in.Value))
			}),
		},
		{
			Name:        "update_goal",
			Description: "Mark the active goal complete after verification, or blocked when progress requires help.",
			ReadOnly:    true,
			MainArgKey:  "status",
			Params: tools.Object([]string{"status"}, map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"complete", "blocked"}},
			}),
			Run: tools.Typed(func(_ context.Context, in struct{ Status string }) (string, error) {
				if app.jobs != nil && app.jobs.RunningAfter(app.priorJobID) {
					return "", errors.New("wait for or stop background tasks first")
				}
				if err := app.goal.RequestFinish(in.Status); err != nil {
					return "", err
				}
				return "Requested " + in.Status + ". Give the final response now. The goal closes after checks pass.", nil
			}),
		},
	}
}

func (app *App) goalCommand(arg string) {
	verb, rest, _ := strings.Cut(arg, " ")
	run := false
	var err error
	switch verb {
	case "", "status":
		app.ui.Log(app.goal.Snapshot().String())
		return
	case "pause":
		err = app.goal.Update("paused")
	case "cancel":
		err = app.goal.Update("cancel")
	case "budget":
		unit, number, _ := strings.Cut(rest, " ")
		n, _ := strconv.Atoi(number)
		err = app.goal.Budget(unit, n)
	default:
		if app.sess.PlanMode || app.perm.Mode == permissions.ReadOnly {
			app.ui.Error("Exit plan or read-only mode to start a goal")
			return
		}
		switch verb {
		case "resume":
			err = app.goal.Update("active")
		case "replace", "new":
			err = app.goal.Create(rest, "", verb == "replace")
		default:
			err = app.goal.Create(arg, "", false)
		}
		run = verb != "new"
		if verb == "new" && err == nil {
			err = app.goal.Update("paused")
		}
	}
	if err != nil {
		app.ui.Error(err.Error())
		return
	}
	app.refreshAgent()
	if err = app.save(); err != nil {
		app.ui.Error(err.Error())
		return
	}
	g := app.goal.Snapshot()
	app.ui.Log(g.String())
	if run {
		if err := app.turn("Pursue this goal: "+g.Objective, "", false); err != nil {
			app.showError(err)
		}
	}
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

func (app *App) cronTools() []*tools.Tool {
	return []*tools.Tool{
		{
			Name:        "cron_create",
			MainArgKey:  "cron",
			Description: "Schedule a prompt in this interactive session. Requires an explicit user request.",
			Params: tools.Object([]string{"cron", "prompt"}, map[string]any{
				"cron":      tools.Param("string", "Five cron fields in local time"),
				"prompt":    tools.Param("string", "Prompt to run"),
				"recurring": tools.Param("boolean", "Repeat (default true, expires after 7 days)"),
			}),
			Run: tools.Typed(func(_ context.Context, in struct {
				Cron, Prompt string
				Recurring    *bool
			}) (string, error) {
				item, err := app.sess.Schedules.Add(in.Cron, in.Prompt, in.Recurring == nil || *in.Recurring, time.Now())
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Scheduled %s for %s. Runs while session is open.", item.ID, item.Next), nil
			}),
		},
		{
			Name:        "cron_list",
			ReadOnly:    true,
			Description: "List scheduled prompts for this session.",
			Params:      tools.Object(nil, map[string]any{}),
			Run:         func(context.Context, json.RawMessage) (string, error) { return app.scheduleList(), nil }},
		{
			Name:        "cron_delete",
			MainArgKey:  "id",
			Description: "Cancel a scheduled prompt by ID.",
			Params: tools.Object([]string{"id"}, map[string]any{
				"id": tools.Param("string", "Schedule ID"),
			}),
			Run: tools.Typed(func(_ context.Context, in struct{ ID string }) (string, error) {
				if err := app.sess.Schedules.Delete(in.ID); err != nil {
					return "", err
				}
				return "Schedule deleted", nil
			}),
		},
	}
}

func (app *App) scheduleList() string {
	if len(app.sess.Schedules) == 0 {
		return "No scheduled prompts"
	}
	data, _ := json.MarshalIndent(app.sess.Schedules, "", "  ")
	return string(data)
}

func (app *App) cronCommand(arg string) {
	if arg == "" || arg == "list" {
		app.ui.Log(app.scheduleList())
		return
	}
	if app.sess.PlanMode || app.perm.Mode == permissions.ReadOnly {
		app.ui.Error("Scheduling is disabled in plan and read-only modes")
		return
	}
	verb, rest, _ := strings.Cut(arg, " ")
	var err error
	switch verb {
	case "delete":
		err = app.sess.Schedules.Delete(strings.TrimSpace(rest))
	case "once", "add":
		fields := strings.Fields(rest)
		if len(fields) < 6 {
			err = errors.New("expected five cron fields followed by a prompt")
			break
		}
		prompt := strings.TrimSpace(rest)
		for _, field := range fields[:5] {
			prompt = strings.TrimSpace(strings.TrimPrefix(prompt, field))
		}
		_, err = app.sess.Schedules.Add(strings.Join(fields[:5], " "), prompt, verb == "add", time.Now())
	default:
		err = errors.New("usage /cron [list|once EXPR PROMPT|add EXPR PROMPT|delete ID]")
	}
	if err == nil {
		err = app.save()
	}
	if err != nil {
		app.ui.Error(err.Error())
		return
	}
	app.ui.Log(app.scheduleList())
}

// One owner runs both scheduled and typed turns. The idle timer is discarded
// on user input, so there is no scheduler goroutine to outlive the session.
func (app *App) nextPrompt() (string, bool) {
	const prompt = "› "
	for {
		u, ok := app.ui.(ui.TimedInput)
		item, found := app.sess.Schedules.Earliest()
		if !found || !ok || app.sess.PlanMode || app.perm.Mode == permissions.ReadOnly || app.goal.Snapshot().Status == "active" {
			return app.ui.Input(prompt)
		}
		line, open, due := u.InputUntil(prompt, item.Next)
		if !due {
			return line, open
		}
		if err := app.fireDue(time.Now()); err != nil {
			app.ui.Error(err.Error())
			return app.ui.Input(prompt)
		}
	}
}

func (app *App) fireDue(now time.Time) error {
	before := slices.Clone(app.sess.Schedules)
	item, ok, err := app.sess.Schedules.Pop(now)
	if err != nil || !ok {
		return err
	}
	// Record consumption before dispatch. Never retry uncertain mutations
	// after a crash, even if that means missing one occurrence.
	if err = app.save(); err != nil {
		app.sess.Schedules = before
		return err
	}
	if item.ID == "" {
		return nil
	} // expired recurrence
	app.ui.Log("Running schedule " + item.ID)
	return app.turn("[Scheduled prompt "+item.ID+"]\n"+item.Prompt, "", false)
}

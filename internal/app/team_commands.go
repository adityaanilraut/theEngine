package app

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/orchestration"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

// Queries and addressed messages are also available while the parent is busy.
// They never pass through prompt expansion or the parent's steering queue.
func (app *App) teamCommand(line string) bool {
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/agents":
		app.ui.Log("Profiles · " + strings.Join(app.profileNames(), ", "))
		seen := map[string]bool{}
		for _, a := range app.team.List(orchestration.Main) {
			seen[a.ID] = true
			cost := ""
			if a.Cost != nil {
				cost = fmt.Sprintf(" · $%.4f", *a.Cost)
			}
			app.ui.Log(fmt.Sprintf("%s · %s → %s · %s · %s · %d tok%s · %s", a.Started.Local().Format("15:04:05"), a.Parent, a.ID, a.Profile, a.State, a.Tokens, cost, a.Task))
		}
		for _, child := range app.sess.Children() {
			if !seen[child.ID] {
				app.ui.Log(fmt.Sprintf("%s · %s · %s", child.ID, child.Profile, textutil.OneLine(child.Summary, 80)))
			}
		}
	case "/messages":
		history := app.team.History(arg)
		if len(history) == 0 {
			app.ui.Log("No messages")
		}
		for _, m := range history {
			status := "queued"
			if !m.Acknowledged.IsZero() {
				status = "acknowledged"
			}
			body := m.Body
			if len(m.Artifacts) > 0 {
				body += "\nArtifacts · " + strings.Join(m.Artifacts, ", ")
			}
			app.ui.Log(fmt.Sprintf("%s · %s → %s · %s · %s · %s\n%s", m.Sent.Local().Format("15:04:05"), m.From, m.To, m.Kind, status, m.ID, body))
		}
	case "/send":
		id, body, _ := strings.Cut(arg, " ")
		if app.teamReadOnly() {
			app.ui.Error("Messaging requires writable mode")
			return true
		}
		sent, err := app.team.Send(orchestration.Main, id, "message", body, nil)
		if err != nil {
			app.ui.Error(err.Error())
		} else {
			app.ui.Log("Queued " + sent[0].ID + " for " + id)
		}
	case "/board":
		if err := app.boardCommand(arg); err != nil {
			app.ui.Error(err.Error())
		}
	default:
		return false
	}
	return true
}

func (app *App) teamReadOnly() bool {
	app.mu.Lock()
	defer app.mu.Unlock()
	return app.sess.PlanMode || app.perm.Mode == permissions.ReadOnly
}

func (app *App) boardCommand(arg string) error {
	if arg != "" {
		fields := strings.Fields(arg)
		if app.busy() || app.teamReadOnly() {
			return errors.New("retry tasks when idle in writable mode")
		}
		if len(fields) < 2 || len(fields) > 3 || fields[0] != "retry" {
			return errors.New("usage /board retry ID [profile]")
		}
		profile := ""
		if len(fields) == 3 {
			profile = fields[2]
			if !slices.Contains(app.profileNames(), profile) {
				return errors.New("unknown profile")
			}
		}
		if err := app.team.Retry(fields[1], profile); err != nil {
			return err
		}
		app.ui.Log("Queued for the next run_board call")
	}
	items := app.team.Board()
	if len(items) == 0 {
		app.ui.Log("No shared tasks")
	}
	for _, item := range items {
		detail := cmp.Or(item.Error, item.Report, item.Prompt)
		if len(item.DependsOn) > 0 {
			detail = "After " + strings.Join(item.DependsOn, ", ") + " · " + detail
		}
		app.ui.Log(fmt.Sprintf("%s · %s · %s · %s · %d attempts\n%s", item.ID, item.State, item.Profile, cmp.Or(item.Owner, "unassigned"), item.Attempts, textutil.OneLine(detail, 300)))
	}
	return nil
}

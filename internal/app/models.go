package app

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/orchestration"
	"github.com/adityaanilraut/theEngine/internal/providers"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type modelTarget struct {
	ref, name, model string
	client           *llm.Client
}

func (app *App) modelLabel() string {
	if app.connectionName == "" {
		return app.agent.Model
	}
	return app.connectionName + " · " + app.agent.Model
}

func newModelClient(cfg config.Config, base, key string) *llm.Client {
	return &llm.Client{
		BaseURL:           base,
		APIKey:            key,
		HTTP:              llm.DefaultHTTPClient(),
		MaxRetries:        cfg.MaxRetries,
		StreamIdleTimeout: time.Duration(cfg.StreamIdleSeconds) * time.Second,
	}
}

// Never mutate a client shared with a running child or reuse its learned
// compatibility flags on a different endpoint.
func (app *App) providerClient(c providers.Connection, key string) *llm.Client {
	client := newModelClient(app.cfg, c.BaseURL, key)
	client.ContextWindows = c.ContextWindows
	client.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// An exact user override wins. A discovered limit may lower the global budget.
func (app *App) modelWindow(client *llm.Client, model string) int {
	if n := app.cfg.ModelContextWindows[model]; n > 0 {
		return n
	}
	window := app.cfg.ContextWindow
	if client != nil {
		windows := client.ContextWindows
		if client == app.configured {
			windows = app.configuredWindows
		}
		if n := windows[model]; n > 0 && window > 0 {
			window = min(n, window)
		}
	}
	return window
}

func (app *App) savedTarget(cat providers.Catalog, sel providers.Selection) (modelTarget, error) {
	c, err := cat.Find(sel.Connection)
	if err != nil {
		return modelTarget{}, err
	}
	key, err := c.Key()
	if err != nil {
		return modelTarget{}, err
	}
	return modelTarget{sel.Connection, c.Name, sel.Model, app.providerClient(c, key)}, nil
}

// Configured endpoints can change between invocations. Keep a digest only:
// a base URL can contain credentials. Picker connections already bind the URL.
func (t modelTarget) fingerprint() string {
	if t.ref != "" || t.client == nil || t.client.BaseURL == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimRight(t.client.BaseURL, "/"))))
}

func (app *App) sessionTarget(s *session.Session) (modelTarget, error) {
	model := cmp.Or(s.Model, app.cfg.Model)
	original := modelTarget{model: model, client: app.configured}
	if app.configured == nil {
		original.client = app.llm
		return original, nil
	}
	existing := s.Endpoint != "" || len(s.Messages) > 0 || len(s.History) > 0 || s.Revision != 0
	if s.Connection == "" && (existing || app.cfg.ProviderOverride) {
		if existing && s.Endpoint != original.fingerprint() {
			p, ok := app.workspace.(ui.ChoicePicker)
			if !ok || !confirmModel(p, "Confirm endpoint for saved chat", "Send existing chat to this endpoint", endpointLabel(app.cfg.BaseURL)) {
				return modelTarget{}, errors.New("saved endpoint changed or unknown. Resume interactively to confirm before sharing this chat")
			}
		}
		return original, nil
	}
	cat, err := providers.Read()
	if err != nil {
		return modelTarget{}, err
	}
	sel := cat.Default
	if s.Connection != "" {
		sel = providers.Selection{Connection: s.Connection, Model: model}
	} else if sel.Connection == "" {
		return original, nil
	} else if app.cfg.ModelOverride {
		sel.Model = model
	}
	target, err := app.savedTarget(cat, sel)
	if err == nil {
		return target, nil
	}
	// Keep recovery available even if the keyring is locked. Never silently
	// fall back for a saved conversation or an unattended invocation.
	if p, ok := app.workspace.(modelPicker); ok {
		app.ui.Error(err.Error())
		if s.Connection == "" {
			if confirmModel(p, "Default connection unavailable", "Start with configured endpoint", endpointLabel(app.cfg.BaseURL)) {
				return original, nil
			}
		} else if c, ok := pickConnection(p, cat, "Choose a replacement for this chat"); ok && confirmModel(p, "Change connection", "Send this chat to "+c.Name, c.BaseURL) {
			return app.savedTarget(cat, providers.Selection{Connection: c.Ref(), Model: model})
		}
	}
	return modelTarget{}, err
}

func confirmModel(p ui.ChoicePicker, title, action, detail string) bool {
	id, ok := p.PickChoice(title, []ui.Choice{{ID: "cancel", Title: "Cancel"}, {ID: "confirm", Title: action, Detail: detail}})
	return ok && id == "confirm"
}

func (app *App) switchModel(t modelTarget) error {
	if !providers.ValidID(t.model) {
		return errors.New("enter a valid model ID")
	}
	s, a := app.sess, app.agent
	changed := s.Connection != t.ref || s.Endpoint != t.fingerprint()
	team := app.team
	if changed {
		if app.jobs.RunningWithPrefix("agent ") > 0 {
			return errors.New("wait for running agents before switching connections")
		}
		var err error
		team, err = app.openTeam(s.ID, t)
		if err != nil {
			return err
		}
	}
	if changed && (len(a.Messages) > 1 || len(s.History) > 1 || len(app.pendingContext) > 0) {
		p, ok := app.workspace.(ui.ChoicePicker)
		if !ok || !confirmModel(p, "Switch connection", "Send existing chat to "+cmp.Or(t.name, "configured endpoint"), endpointLabel(t.client.BaseURL)) {
			return nil
		}
	}
	oldRef, oldModel, oldSaved, oldEndpoint := s.Connection, a.Model, s.Model, s.Endpoint
	s.Endpoint = t.fingerprint()
	s.Connection, a.Model, s.Model = t.ref, t.model, t.model
	if err := app.save(); err != nil {
		s.Connection, a.Model, s.Model, s.Endpoint = oldRef, oldModel, oldSaved, oldEndpoint
		return err
	}
	if changed {
		app.team = team
		bindInbox(a, team, orchestration.Main)
		app.refreshAgent()
		llm.ClearResponseItems(a.Messages)
		llm.ClearResponseItems(s.History)
	}
	app.llm, app.connectionName, app.cfg.Model = t.client, t.name, t.model
	a.SetModel(t.client, t.model, app.modelWindow(t.client, t.model))
	app.pushStatus()
	app.ui.Log("model: " + app.modelLabel())
	return nil
}

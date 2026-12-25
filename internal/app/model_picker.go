package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/providers"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type modelPicker interface {
	ui.ChoicePicker
	ReadField(title string, secret bool) (string, bool)
}

// Existing config files can contain URL credentials. Never display them.
func endpointLabel(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "From configuration"
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

func pickConnection(p modelPicker, cat providers.Catalog, title string) (providers.Connection, bool) {
	var choices []ui.Choice
	for _, c := range cat.Connections {
		choices = append(choices, ui.Choice{ID: c.Name, Title: c.Name, Detail: c.BaseURL})
	}
	if len(choices) == 0 {
		return providers.Connection{}, false
	}
	id, ok := p.PickChoice(title, choices)
	if ok {
		for _, c := range cat.Connections {
			if c.Name == id {
				return c, true
			}
		}
	}
	return providers.Connection{}, false
}

func (app *App) pickModel(p modelPicker) error {
	cat, err := providers.Read()
	if err != nil {
		return err
	}
	current := providers.Selection{Connection: app.sess.Connection, Model: app.agent.Model}
	var choices []ui.Choice
	for _, c := range cat.Connections {
		detail := fmt.Sprintf("%d models", len(connectionModels(c, current, cat.Default)))
		if c.Ref() == current.Connection {
			detail += " · current"
		}
		if c.Ref() == cat.Default.Connection {
			detail += " · default"
		}
		choices = append(choices, ui.Choice{ID: "provider/" + c.Name, Title: c.Name, Detail: detail})
	}
	choices = append(choices, ui.Choice{ID: "add", Title: "Add connection", Detail: "Provider preset or custom URL"})
	if len(cat.Connections) > 0 {
		choices = append(choices, ui.Choice{ID: "manage", Title: "Manage connections", Detail: "Refresh, add model, replace key or remove"})
	}
	if current.Connection != "" && current != cat.Default {
		choices = append(choices, ui.Choice{ID: "default", Title: "Set current model as default", Detail: app.modelLabel()})
	}
	if cat.Default.Connection != "" {
		choices = append(choices, ui.Choice{ID: "clear", Title: "Clear saved default", Detail: "Use configured endpoint for new chats"})
	}
	choices = append(choices, ui.Choice{ID: "configured", Title: "Configured endpoint", Detail: endpointLabel(app.cfg.BaseURL)})
	id, ok := p.PickChoice("Providers · "+app.modelLabel(), choices)
	if !ok {
		return nil
	}
	switch id {
	case "add":
		return app.addConnection(p, &cat)
	case "manage":
		return app.manageConnection(p, &cat)
	case "configured":
		return app.pickConfiguredModel(p)
	case "default", "clear":
		if id == "clear" {
			current = providers.Selection{}
		}
		if err := cat.SetDefault(current); err != nil {
			return err
		}
		app.ui.Log("Updated default for new chats")
		return nil
	default:
		for _, c := range cat.Connections {
			if id == "provider/"+c.Name {
				return app.pickConnectionModel(p, &cat, c)
			}
		}
		return errors.New("unknown connection")
	}
}

func connectionModels(c providers.Connection, current, def providers.Selection) []string {
	models := slices.Concat(c.Manual, c.Models)
	ref := c.Ref()
	for _, sel := range []providers.Selection{current, def} {
		if sel.Connection == ref {
			models = append(models, sel.Model)
		}
	}
	slices.Sort(models)
	return slices.Compact(models)
}

func (app *App) pickConnectionModel(p modelPicker, cat *providers.Catalog, c providers.Connection) error {
	current := providers.Selection{Connection: app.sess.Connection, Model: app.agent.Model}
	ref := c.Ref()
	models := connectionModels(c, current, cat.Default)
	groups := map[string][]ui.Choice{}
	var all, free []ui.Choice
	for _, model := range models {
		sel := providers.Selection{Connection: ref, Model: model}
		var labels []string
		if sel == current {
			labels = append(labels, "current")
		}
		if sel == cat.Default {
			labels = append(labels, "default")
		}
		if model == "openrouter/free" {
			labels = append(labels, "Auto-select a free model")
		}
		row := ui.Choice{ID: "model/" + model, Title: model, Detail: strings.Join(labels, " · ")}
		all = append(all, row)
		if model == "openrouter/free" {
			free = slices.Insert(free, 0, row)
		} else if strings.HasSuffix(model, ":free") {
			free = append(free, row)
		}
		if publisher, _, ok := strings.Cut(model, "/"); ok && publisher != "" {
			groups[publisher] = append(groups[publisher], row)
		}
	}
	choices := []ui.Choice{}
	if len(free) > 0 {
		choices = append(choices, ui.Choice{ID: "free", Title: "Free models", Detail: fmt.Sprintf("%d models", len(free))})
	}
	if len(groups) > 1 {
		choices = append(choices, ui.Choice{ID: "publishers", Title: "Browse by publisher", Detail: fmt.Sprintf("%d publishers", len(groups))})
	}
	choices = append(choices, ui.Choice{ID: "manual", Title: "Enter model ID"})
	choices = append(choices, all...)
	for {
		id, ok := p.PickChoice(fmt.Sprintf("%s · %d models", c.Name, len(all)), choices)
		if !ok {
			return nil
		}
		switch id {
		case "manual":
			return app.manualModel(p, cat, c)
		case "free":
			id, ok = p.PickChoice(c.Name+" · Free models", free)
		case "publishers":
			var pubs []ui.Choice
			for _, name := range slices.Sorted(maps.Keys(groups)) {
				pubs = append(pubs, ui.Choice{ID: name, Title: name, Detail: fmt.Sprintf("%d models", len(groups[name]))})
			}
			for {
				name, selected := p.PickChoice(c.Name+" · Publishers", pubs)
				if !selected {
					ok = false
					break
				}
				id, ok = p.PickChoice(c.Name+" · "+name, groups[name])
				if ok {
					break
				}
			}
		}
		if !ok {
			continue
		}
		target, err := app.savedTarget(*cat, providers.Selection{Connection: ref, Model: strings.TrimPrefix(id, "model/")})
		if err != nil {
			return err
		}
		return app.switchModel(target)
	}
}

func (app *App) addConnection(p modelPicker, cat *providers.Catalog) error {
	var choices []ui.Choice
	for _, preset := range providers.Presets {
		choices = append(choices, ui.Choice{ID: preset.Name, Title: preset.Name, Detail: preset.URL})
	}
	choices = append(choices, ui.Choice{ID: "custom", Title: "Custom", Detail: "OpenAI-compatible base URL"})
	id, ok := p.PickChoice("Add connection", choices)
	if !ok {
		return nil
	}
	c := providers.Connection{}
	if id == "custom" {
		raw, ok := p.ReadField("Base URL (include the API path)", false)
		if !ok {
			return nil
		}
		base, err := providers.NormalizeURL(raw)
		if err != nil {
			return err
		}
		u, _ := url.Parse(base)
		c.Name, c.BaseURL = u.Host, base
	} else {
		for _, preset := range providers.Presets {
			if preset.Name == id {
				c.Name, c.BaseURL = preset.Name, preset.URL
				break
			}
		}
	}
	if c.BaseURL == "" {
		return errors.New("unknown provider")
	}
	for _, other := range cat.Connections {
		if other.BaseURL != c.BaseURL && !strings.EqualFold(c.Name, other.Name) {
			continue
		}
		action, ok := p.PickChoice("Connection already saved", []ui.Choice{
			{ID: "another", Title: "Add another account", Detail: c.BaseURL},
			{ID: "manage", Title: "Manage existing connections", Detail: "Replace a key or refresh models"},
		})
		if !ok {
			return nil
		}
		if action == "manage" {
			return app.manageConnection(p, cat)
		}
		c.Name, ok = p.ReadField("Unique connection name", false)
		if !ok {
			return nil
		}
		if c.Name == "" || slices.ContainsFunc(cat.Connections, func(existing providers.Connection) bool { return strings.EqualFold(existing.Name, c.Name) }) {
			return errors.New("choose a unique connection name")
		}
		break
	}
	return app.updateConnection(p, cat, c, true)
}

func (app *App) manageConnection(p modelPicker, cat *providers.Catalog) error {
	c, ok := pickConnection(p, *cat, "Manage connections")
	if !ok {
		return nil
	}
	keyStatus := "Key saved"
	if c.Credential == "" {
		keyStatus = "No saved key"
	}
	action, ok := p.PickChoice(c.Name+" · "+keyStatus, []ui.Choice{
		{ID: "refresh", Title: "Refresh models", Detail: c.BaseURL},
		{ID: "manual", Title: "Enter model ID"},
		{ID: "key", Title: "Replace API key"},
		{ID: "remove", Title: "Remove connection"},
	})
	if !ok {
		return nil
	}
	switch action {
	case "manual":
		return app.manualModel(p, cat, c)
	case "remove":
		if app.sess.Connection == c.Ref() {
			return errors.New("switch to another connection before removing the active one")
		}
		if !confirmModel(p, "Remove "+c.Name+"?", "Remove connection and key", "Clears its default. Saved chats will need a replacement.") {
			return nil
		}
		if err := cat.Remove(c.Ref()); err != nil {
			return err
		}
		app.ui.Log("Removed " + c.Name)
		return nil
	default:
		return app.updateConnection(p, cat, c, action == "key")
	}
}

func (app *App) discover(client *llm.Client) ([]string, error) {
	app.progress("Loading models")
	defer app.progress("")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ids, windows, err := client.DiscoverModels(ctx)
	if err != nil {
		return nil, err
	}
	ids = slices.DeleteFunc(ids, func(id string) bool {
		invalid := !providers.ValidID(id) || (client.APIKey != "" && strings.Contains(id, client.APIKey))
		if invalid {
			delete(windows, id)
		}
		return invalid
	})
	// Only mutate new clients. A configured client may have active children.
	if client == app.configured {
		app.configuredWindows = windows
	} else {
		client.ContextWindows = windows
	}
	return ids, nil
}

func (app *App) updateConnection(p modelPicker, cat *providers.Catalog, c providers.Connection, editKey bool) error {
	var key string
	var change *string
	if editKey {
		var ok bool
		key, ok = p.ReadField("API key · "+c.BaseURL+" · blank for keyless", true)
		if !ok {
			return nil
		}
		if strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
			return errors.New("invalid API key format")
		}
		if key == "" && c.Credential != "" && !confirmModel(p, "Clear saved API key?", "Use without a key", c.BaseURL) {
			return nil
		}
		change = &key
	} else {
		var err error
		key, err = c.Key()
		if err != nil {
			return err
		}
	}
	client := app.providerClient(c, key)
	ids, err := app.discover(client)
	if llm.IsAuthError(err) {
		return errors.New("model listing denied (401/403). Check the URL, key and model-list permission")
	}
	if err != nil || len(ids) == 0 {
		if !editKey {
			return errors.New("no models returned. Cached models kept. Use Enter model ID for manual setup")
		}
		if !confirmModel(p, "Could not list models", "Save without verification", c.BaseURL) {
			return nil
		}
	} else {
		c.Models, c.ContextWindows = ids, client.ContextWindows
	}
	saved, err := cat.Put(c, change)
	if err != nil {
		return err
	}
	if app.sess.Connection == saved.Ref() {
		if editKey {
			llm.ClearResponseItems(app.agent.Messages)
			llm.ClearResponseItems(app.sess.History)
		}
		app.llm = client
		app.agent.SetModel(client, app.agent.Model, app.modelWindow(client, app.agent.Model))
		app.pushStatus()
	}
	app.ui.Log(fmt.Sprintf("Saved %s · %d models · /model to set a default", saved.Name, len(saved.Models)))
	return app.pickConnectionModel(p, cat, saved)
}

func (app *App) manualModel(p modelPicker, cat *providers.Catalog, c providers.Connection) error {
	model, ok := p.ReadField("Model ID · "+c.Name, false)
	if !ok {
		return nil
	}
	if !providers.ValidID(model) {
		return errors.New("enter a valid model ID")
	}
	target, err := app.savedTarget(*cat, providers.Selection{Connection: c.Ref(), Model: model})
	if err != nil {
		return err
	}
	if !slices.Contains(c.Manual, model) {
		c.Manual = append(c.Manual, model)
		if _, err = cat.Put(c, nil); err != nil {
			return err
		}
	}
	return app.switchModel(target)
}

func (app *App) pickConfiguredModel(p ui.ChoicePicker) error {
	client := app.configured
	models := []string{app.initialModel, app.cfg.SubagentModel}
	if app.sess.Connection == "" {
		models = append([]string{app.agent.Model}, models...)
	}
	models = append(models, slices.Sorted(maps.Keys(app.cfg.Pricing))...)
	fetched, _ := app.discover(client)
	models = append(models, fetched...)
	var choices []ui.Choice
	seen := map[string]bool{}
	for _, id := range models {
		if !providers.ValidID(id) || seen[id] {
			continue
		}
		seen[id] = true
		var details []string
		if app.sess.Connection == "" && id == app.agent.Model {
			details = append(details, "current")
		}
		if _, priced := lookupModelPrice(id, app.cfg.Pricing); priced {
			details = append(details, "priced")
		}
		choices = append(choices, ui.Choice{ID: id, Title: id, Detail: strings.Join(details, " · ")})
	}
	const enterID = "enter model ID" // spaces cannot occur in a model ID
	field, canType := p.(modelPicker)
	if canType {
		choices = append([]ui.Choice{{ID: enterID, Title: "Enter model ID"}}, choices...)
	}
	name, ok := p.PickChoice("Select model", choices)
	if !ok {
		return nil
	}
	if canType && name == enterID {
		name, ok = field.ReadField("Model ID", false)
		if !ok {
			return nil
		}
	}
	return app.switchModel(modelTarget{model: name, client: client})
}

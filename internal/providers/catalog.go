// Package providers stores OpenAI-compatible connections for the current user.
// Only opaque credential references belong in the catalog or session snapshots.
package providers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/zalando/go-keyring"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/filelock"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

var Presets = []struct{ Name, URL string }{
	{"OpenAI", "https://api.openai.com/v1"},
	{"OpenRouter", "https://openrouter.ai/api/v1"},
	{"Google Gemini", "https://generativelanguage.googleapis.com/v1beta/openai"},
	{"DeepSeek", "https://api.deepseek.com"},
	{"Groq", "https://api.groq.com/openai/v1"},
	{"Mistral", "https://api.mistral.ai/v1"},
	{"Qwen", "https://dashscope-intl.aliyuncs.com/compatible-mode/v1"},
	{"Kimi", "https://api.moonshot.ai/v1"},
	{"NVIDIA", "https://integrate.api.nvidia.com/v1"},
	{"Meta", "https://api.meta.ai/v1"},
	{"LM Studio", "http://localhost:1234/v1"},
}

const service = "theEngine.providers"

type Connection struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	BaseURL        string         `json:"base_url"`
	Credential     string         `json:"credential,omitempty"`
	Models         []string       `json:"models,omitempty"`
	ContextWindows map[string]int `json:"context_windows,omitempty"`
	Manual         []string       `json:"manual,omitempty"`
}

type Selection struct {
	Connection string `json:"connection"`
	Model      string `json:"model"`
}

type Catalog struct {
	Revision    uint64       `json:"revision"`
	Connections []Connection `json:"connections"`
	Default     Selection    `json:"default,omitzero"`
}

func NormalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") || strings.ContainsAny(u.Path, "\r\n\t") {
		return "", errors.New("enter a base URL without credentials, query or fragment")
	}
	local := strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", errors.New("use HTTPS or a loopback HTTP server")
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/"), nil
}

func ValidID(s string) bool {
	return s != "" && len(s) <= 512 && strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) < 0
}

// Bind both session references and keyring lookups to the exact endpoint.
// Editing a URL on disk cannot redirect a saved key or a resumed conversation.
func (c Connection) Ref() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(c.ID+"\x00"+c.BaseURL)))
}

func (c Connection) account() string { return c.Ref() + "." + c.Credential }

func (c Connection) Key() (string, error) {
	if c.Credential == "" {
		return "", nil
	}
	key, err := keyring.Get(service, c.account())
	if err != nil || key == "" {
		return "", fmt.Errorf("cannot read the key for %s. Unlock your keyring or replace the key in /model", c.Name)
	}
	return key, nil
}

func (cat Catalog) Find(ref string) (Connection, error) {
	for _, c := range cat.Connections {
		if c.Ref() == ref {
			return c, nil
		}
	}
	return Connection{}, errors.New("saved connection missing or changed. Check models.json before resuming")
}

func path() string { return filepath.Join(config.HomeDir(), "models.json") }

func Read() (Catalog, error) {
	var cat Catalog
	data, err := os.ReadFile(path())
	if os.IsNotExist(err) {
		return cat, nil
	}
	if err != nil {
		return cat, err
	}
	if err = json.Unmarshal(data, &cat); err != nil {
		return Catalog{}, fmt.Errorf("models.json: %w", err)
	}
	return cat, cat.validate()
}

func (cat Catalog) validate() error {
	ids, names := map[string]bool{}, map[string]bool{}
	for _, c := range cat.Connections {
		base, err := NormalizeURL(c.BaseURL)
		name := strings.ToLower(strings.TrimSpace(c.Name))
		if err != nil || base != c.BaseURL || !ValidID(c.ID) || ids[c.ID] || name == "" || names[name] || strings.IndexFunc(c.Name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return errors.New("invalid or duplicate connection name, ID or URL")
		}
		ids[c.ID], names[name] = true, true
		for id, n := range c.ContextWindows {
			if !ValidID(id) || n <= 0 || n > 1<<30 {
				return errors.New("invalid model context window")
			}
		}
		for _, models := range [][]string{c.Models, c.Manual} {
			for _, m := range models {
				if !ValidID(m) {
					return errors.New("invalid model ID")
				}
			}
		}
	}
	if cat.Default != (Selection{}) {
		if _, err := cat.Find(cat.Default.Connection); err != nil {
			return err
		}
		if !ValidID(cat.Default.Model) {
			return errors.New("invalid default model")
		}
	}
	return nil
}

// Check the revision while holding a sidecar lock. A stale picker must
// never replace another terminal's changes, even across an atomic rename.
func (cat *Catalog) save() error {
	if err := cat.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(config.HomeDir(), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path()+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = filelock.Try(f); err != nil {
		return err
	}
	current, err := Read()
	if err != nil {
		return err
	}
	if current.Revision != cat.Revision {
		return errors.New("connections changed in another session. Reopen /model")
	}
	next := *cat
	next.Revision++
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err = tools.WriteFileAtomic(path(), append(data, '\n'), 0600, true); err != nil {
		return err
	}
	*cat = next
	return nil
}

func (cat *Catalog) SetDefault(sel Selection) error {
	next := *cat
	next.Default = sel
	if err := next.save(); err != nil {
		return err
	}
	*cat = next
	return nil
}

// Put stages a fresh key before publishing its reference. A nil key keeps
// the current credential when updating model lists.
func (cat *Catalog) Put(c Connection, key *string) (Connection, error) {
	next := *cat
	next.Connections = slices.Clone(cat.Connections)
	var old Connection
	if c.ID == "" {
		c.ID = rand.Text()
		next.Connections = append(next.Connections, c)
	} else {
		var err error
		old, err = cat.Find(c.Ref())
		if err != nil {
			return Connection{}, err
		}
	}
	c.Credential = old.Credential
	if key != nil {
		c.Credential = ""
		if *key != "" {
			c.Credential = rand.Text()
			if err := keyring.Set(service, c.account(), *key); err != nil {
				return Connection{}, fmt.Errorf("could not store API key in system keyring: %w", err)
			}
			// Some system keyring helpers report success even when a write failed.
			if saved, err := c.Key(); err != nil || saved != *key {
				return Connection{}, errors.Join(errors.New("could not verify saved API key"), c.deleteKey())
			}
		}
	}
	for i := range next.Connections {
		if next.Connections[i].ID == c.ID {
			next.Connections[i] = c
		}
	}
	if err := next.save(); err != nil {
		if key != nil && c.Credential != "" {
			err = errors.Join(err, c.deleteKey())
		}
		return Connection{}, err
	}
	*cat = next
	if key != nil {
		return c, old.deleteKey()
	}
	return c, nil
}

func (cat *Catalog) Remove(ref string) error {
	old, err := cat.Find(ref)
	if err != nil {
		return err
	}
	next := *cat
	next.Connections = slices.DeleteFunc(slices.Clone(cat.Connections), func(c Connection) bool { return c.Ref() == ref })
	if next.Default.Connection == ref {
		next.Default = Selection{}
	}
	if err = next.save(); err != nil {
		return err
	}
	*cat = next
	return old.deleteKey()
}

func (c Connection) deleteKey() error {
	if c.Credential == "" {
		return nil
	}
	if err := keyring.Delete(service, c.account()); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("could not remove old credential %s from system keyring: %w", c.account(), err)
	}
	return nil
}

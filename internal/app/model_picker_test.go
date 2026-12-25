package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/providers"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

type setupFrontend struct {
	choiceWorkspaceFrontend
	t      *testing.T
	script []string
}

func (f *setupFrontend) next(title string) string {
	f.t.Helper()
	if len(f.script) == 0 {
		f.t.Fatalf("unexpected prompt: %s", title)
	}
	v := f.script[0]
	f.script = f.script[1:]
	return v
}
func (f *setupFrontend) ReadField(title string, secret bool) (string, bool) {
	if strings.HasPrefix(title, "API key") != secret {
		f.t.Fatalf("incorrect masking for %s", title)
	}
	v := f.next(title)
	return v, v != "esc"
}
func (f *setupFrontend) PickChoice(title string, items []ui.Choice) (string, bool) {
	v := f.next(title)
	if v == "esc" {
		return "", false
	}
	for _, it := range items {
		if it.Title == v || it.ID == v || it.Title+" · "+it.Detail == v {
			return it.ID, true
		}
	}
	f.t.Fatalf("missing choice %q in %q: %v", v, title, items)
	return "", false
}

func setupApp(t *testing.T) (*App, *setupFrontend) {
	t.Helper()
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	fe := &setupFrontend{t: t}
	a := New(config.Config{Model: "initial", BaseURL: "https://original.invalid/v1", MaxSteps: 3}, fe, true, "test")
	t.Cleanup(a.Close)
	cwd, _ := os.Getwd()
	if err := a.Load(session.New(cwd, a.cfg.Model)); err != nil {
		t.Fatal(err)
	}
	return a, fe
}

func TestModelSetupSwitchResumeAndDefault(t *testing.T) {
	a, fe := setupApp(t)
	serve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if key := r.Header.Get("Authorization"); key != "Bearer personal-key" && key != "Bearer work-key" {
				t.Error("wrong discovery credentials")
			}
			fmt.Fprint(w, `{"data":[{"id":"org/shared"},{"id":"org/shared"},{"id":"other"}]}`)
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer work-key" {
				t.Error("used wrong account")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, llmtest.SSE(llmtest.TextDelta("done")))
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	}))
	defer serve.Close()
	run := func(steps ...string) {
		t.Helper()
		fe.script = steps
		a.command("/model")
		if len(fe.errors) > 0 || len(fe.script) > 0 {
			t.Fatalf("picker errors=%v pending=%d", fe.errors, len(fe.script))
		}
	}
	base := serve.URL + "/v1"
	run("add", "custom", base, "personal-key", "org/shared")
	personal := a.sess.Connection
	if personal == "" || a.agent.LLM.APIKey != "personal-key" || a.ResumeID() != "" {
		t.Fatal("first switch or empty-session persistence")
	}
	run("default")
	run("add", "custom", base, "another", "Work", "work-key", "org/shared")
	work := a.sess.Connection
	if work == personal || a.agent.Model != "org/shared" {
		t.Fatal("same model collapsed across accounts")
	}
	if err := a.Turn("hello"); err != nil {
		t.Fatal(err)
	}
	saved := a.sess.ID
	oldClient := a.agent.LLM
	run(strings.TrimPrefix(serve.URL, "http://"), "org/shared", "cancel")
	if a.sess.Connection != work || a.agent.LLM != oldClient {
		t.Fatal("cancelled switch applied")
	}
	run(strings.TrimPrefix(serve.URL, "http://"), "org/shared", "confirm")
	if a.sess.Connection != personal || oldClient.APIKey != "work-key" {
		t.Fatal("changed existing client")
	}
	run("manage", "Work", "manual", "org/extra", "confirm")
	if a.agent.Model != "org/extra" || a.sess.Connection != work {
		t.Fatal("manual add failed")
	}
	snapshot, err := session.Load(saved)
	if err != nil || snapshot.Connection != work || snapshot.Model != "org/extra" {
		t.Fatalf("switch not persisted immediately: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(config.HomeDir(), "sessions", saved+".json"))
	if err != nil || strings.Contains(string(data), "work-key") || strings.Contains(string(data), "personal-key") {
		t.Fatal("unsafe snapshot")
	}
	a.command("/new")
	if a.sess.Connection != personal || a.agent.Model != "org/shared" || a.llm.APIKey != "personal-key" {
		t.Fatal("default lost")
	}
	a.command("/resume " + saved)
	if a.sess.Connection != work || a.agent.Model != "org/extra" || a.llm.APIKey != "work-key" {
		t.Fatalf("resume failed: %v", fe.errors)
	}
	a.Close()
	b := New(config.Config{Model: "initial", BaseURL: "https://other.invalid/v1"}, fe, false, "test")
	defer b.Close()
	if err := b.Load(session.New(t.TempDir(), "initial")); err != nil || b.sess.Connection != personal || b.agent.Model != "org/shared" {
		t.Fatalf("new project failed: %v", err)
	}
}

func TestModelDiscoveryFailure(t *testing.T) {
	a, fe := setupApp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "key-rejected", 401)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	for _, key := range []string{"esc", "key-rejected"} {
		fe.script = []string{"add", "custom", srv.URL, key}
		a.command("/model")
		if a.agent.Model != "initial" || a.sess.Connection != "" {
			t.Fatal("failed switch applied")
		}
		if cat, err := providers.Read(); err != nil || len(cat.Connections) != 0 {
			t.Fatalf("saved cancelled or rejected key: %v", err)
		}
	}
	if len(fe.errors) != 1 || strings.Contains(fe.errors[0], "key-rejected") {
		t.Fatal("unexpected auth error")
	}
	fe.script = []string{"add", "custom", srv.URL, "", "confirm", "manual", "local/model"}
	a.command("/model")
	if a.agent.Model != "local/model" || a.llm.APIKey != "" {
		t.Fatal("keyless manual model unavailable")
	}
}

func TestModelResumeIsolation(t *testing.T) {
	a, fe := setupApp(t)
	cat := providers.Catalog{}
	c, err := cat.Put(providers.Connection{Name: "local", BaseURL: "http://localhost:1234/v1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = cat.SetDefault(providers.Selection{Connection: c.Ref(), Model: "local-model"}); err != nil {
		t.Fatal(err)
	}
	fresh := session.New(t.TempDir(), "override")
	a.cfg.ModelOverride = true
	target, err := a.sessionTarget(fresh)
	if err != nil || target.model != "override" || target.ref != c.Ref() {
		t.Fatal("flag did not override model")
	}
	a.cfg.ProviderOverride = true
	target, err = a.sessionTarget(fresh)
	if err != nil || target.client != a.configured {
		t.Fatal("explicit endpoint override lost")
	}
	a.cfg.ProviderOverride = false
	fresh.Messages = []llm.Message{{Role: "user", Content: "existing chat"}}
	fe.script = []string{"confirm"}
	target, err = a.sessionTarget(fresh)
	if err != nil || target.client != a.configured {
		t.Fatal("rerouted legacy chat")
	}
	fresh.Connection = c.Ref()
	if err = cat.Remove(c.Ref()); err != nil {
		t.Fatal(err)
	}
	a.workspace = nil
	if _, err = a.sessionTarget(fresh); err == nil {
		t.Fatal("silently rerouted removed connection")
	}
}

func TestSavedProviderDoesNotFollowRedirects(t *testing.T) {
	a, _ := setupApp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/different-account/models", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client := a.providerClient(providers.Connection{BaseURL: srv.URL}, "dummy-key")
	if _, err := a.discover(client); err == nil {
		t.Fatal("accepted a redirect")
	}
}

func TestModelSwitchRollsBackOnSaveFailure(t *testing.T) {
	a, fe := setupApp(t)
	a.agent.Messages = append(a.agent.Messages, llm.Message{Role: "user", Content: "existing chat"})
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	// A pending mutation deliberately prevents a session checkpoint.
	if err := a.sess.RecordMutation(session.Activity{ID: "pending", Name: "edit", State: "running"}); err != nil {
		t.Fatal(err)
	}
	original := a.agent.LLM
	fe.script = []string{"confirm"}
	err := a.switchModel(modelTarget{ref: "other", name: "Other", model: "new", client: &llm.Client{BaseURL: "https://other.invalid/v1"}})
	if err == nil || a.sess.Connection != "" || a.agent.LLM != original || a.agent.Model != "initial" || a.sess.Model != "initial" {
		t.Fatal("failed switch changed current session", err)
	}
}

func TestProviderModelGroups(t *testing.T) {
	a, fe := setupApp(t)
	cat := providers.Catalog{}
	c, err := cat.Put(providers.Connection{Name: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1",
		Models: []string{"z-ai/glm:free", "z-ai/glm", "other/glm", "openrouter/free", "unprefixed"},
		Manual: []string{"z-ai/glm", "z-ai/manual"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(connectionModels(c, providers.Selection{}, cat.Default)); got != 6 {
		t.Fatalf("got %d distinct models", got)
	}
	for _, tc := range []struct {
		steps []string
		want  string
	}{
		{[]string{"publishers", "z-ai", "z-ai/glm:free"}, "z-ai/glm:free"},
		{[]string{"free", "openrouter/free"}, "openrouter/free"},
		{[]string{"publishers", "other", "esc", "z-ai", "z-ai/manual"}, "z-ai/manual"},
		{[]string{"free", "esc", "unprefixed"}, "unprefixed"},
	} {
		fe.script = append([]string{"OpenRouter"}, tc.steps...)
		a.command("/model")
		if len(fe.errors) > 0 || len(fe.script) > 0 || a.agent.Model != tc.want || a.sess.Connection != c.Ref() || a.agent.LLM.BaseURL != c.BaseURL {
			t.Fatalf("steps %v selected %q, errors %v", tc.steps, a.agent.Model, fe.errors)
		}
	}
}

package providers

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestProviderURLs(t *testing.T) {
	var names []string
	for _, p := range Presets {
		names = append(names, p.Name)
		if base, err := NormalizeURL(p.URL); err != nil || base != p.URL {
			t.Fatalf("%s: %q %v", p.Name, base, err)
		}
	}
	if !slices.Equal(names, []string{"OpenAI", "OpenRouter", "Google Gemini", "DeepSeek", "Groq", "Mistral", "Qwen", "Kimi", "NVIDIA", "Meta", "LM Studio"}) {
		t.Fatal(names)
	}
	for _, raw := range []string{"", "localhost:1234", "http://remote.test/v1", "https://user:secret@example.org", "https://example.org/?api_key=x", "https://example.org/v1#token", "file:///etc", "http://localhost.example.org"} {
		if _, err := NormalizeURL(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"http://localhost:1234/v1", "http://127.0.0.1:8080", "http://[::1]:8888/v1", "https://example.org/path/v1"} {
		if base, err := NormalizeURL(raw + "///"); err != nil || base != raw {
			t.Errorf("got %s %v", base, err)
		}
	}
}

func TestCredentialLifecycle(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	keyring.MockInit()
	defer keyring.MockRestore()
	var cat Catalog
	const base = "https://provider.test/api/v1"
	k1, k2 := "key-personal", "key-work"
	a, err := cat.Put(Connection{Name: "Personal", BaseURL: base}, &k1)
	if err != nil {
		t.Fatal(err)
	}
	stale := cat
	b, err := cat.Put(Connection{Name: "Work", BaseURL: base}, &k2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stale.Put(a, &k2); err == nil {
		t.Fatal("stale write succeeded")
	}
	if users, _ := keyring.ListUsers(service); len(users) != 2 {
		t.Fatalf("orphan credential: %v", users)
	}
	if a.Ref() == b.Ref() {
		t.Fatal("accounts share identity")
	}
	changed := a
	changed.BaseURL += "/another"
	if _, err := changed.Key(); err == nil {
		t.Fatal("key followed URL change")
	}
	if err := cat.SetDefault(Selection{a.Ref(), "vendor/model"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path())
	if err != nil || strings.Contains(string(data), k1) || strings.Contains(string(data), k2) {
		t.Fatal("unsafe catalog", err)
	}
	loaded, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := loaded.Connections[0].Key(); err != nil || got != k1 {
		t.Fatal("missing key after restart")
	}
	fresh := "key-rotated"
	rotated, err := loaded.Put(a, &fresh)
	if err != nil || rotated.Ref() != a.Ref() {
		t.Fatal("rotation changed identity", err)
	}
	if _, err := a.Key(); err == nil {
		t.Fatal("old key exists")
	}
	if got, err := rotated.Key(); err != nil || got != fresh {
		t.Fatal("rotation failed")
	}
	if err := loaded.Remove(a.Ref()); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.Key(); err == nil || loaded.Default != (Selection{}) {
		t.Fatal("key or default survived removal")
	}
	if got, err := b.Key(); err != nil || got != k2 {
		t.Fatal("other key changed")
	}
}

func TestKeyringFailureAndKeylessServer(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	keyring.MockInitWithError(errors.New("locked"))
	defer keyring.MockRestore()
	var cat Catalog
	c := Connection{Name: "Local", BaseURL: "http://localhost:1234/v1"}
	key := "sensitive"
	if _, err := cat.Put(c, &key); err == nil {
		t.Fatal("saved without safe storage")
	}
	if _, err := os.Stat(path()); !os.IsNotExist(err) {
		t.Fatal("catalog changed")
	}
	key = ""
	local, err := cat.Put(c, &key)
	if err != nil {
		t.Fatal(err)
	}
	if k, err := local.Key(); err != nil || k != "" {
		t.Fatal("local server needs keyring")
	}
}

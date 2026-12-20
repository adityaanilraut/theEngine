package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func TestSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("THEENGINE_HOME", home)
	s := New("/proj", "m")
	s.Messages = []llm.Message{{Role: "system"}, {Role: "user", Content: "hello\nworld"}}
	s.Todos = []tools.TodoItem{{Content: "step 1", Status: "completed"}, {Content: "step 2", Status: "in_progress"}}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := Load(s.ID)
	if err != nil || len(got.Messages) != 2 || got.Title() != "hello world" {
		t.Fatalf("load: %+v %v", got, err)
	}
	if len(got.Todos) != 2 || got.Todos[0].Content != "step 1" || got.Todos[1].Status != "in_progress" {
		t.Fatalf("loaded todos = %+v", got.Todos)
	}
	listed := List("/proj")
	if len(listed) != 1 || len(List("/other")) != 0 {
		t.Fatal("List filtering")
	}
	if listed[0].Title() != "hello world" || len(listed[0].Messages) != 0 {
		t.Errorf("List should return title without loading messages: %+v", listed[0])
	}

	// Legacy session file without top-level "title" still resolves title via fallback.
	legacyPath := filepath.Join(home, "sessions", "legacy-1.json")
	legacyJSON := `{"id":"legacy-1","dir":"/legacy","model":"m","updated":"2026-01-01T00:00:00Z","messages":[{"role":"system","content":"sys"},{"role":"user","content":"legacy prompt"}]}`
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyList := List("/legacy")
	if len(legacyList) != 1 || legacyList[0].Title() != "legacy prompt" || len(legacyList[0].Messages) != 0 {
		t.Errorf("legacy List fallback: %+v", legacyList)
	}

	for _, bad := range []string{"../x", ".", "..", `a\b`, ""} {
		if _, err := Load(bad); err == nil {
			t.Errorf("invalid id %q allowed in Load", bad)
		}
		if err := (&Session{ID: bad}).Save(); err == nil {
			t.Errorf("invalid id %q allowed in Save", bad)
		}
	}
}

func TestLoadInDirAcceptsLegacySessionWithoutDirectory(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	current := t.TempDir()
	s := New("", "m")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadInDir(s.ID, current)
	if err != nil || loaded.Dir != current {
		t.Fatalf("resume = %+v, %v", loaded, err)
	}
}

func TestLoadInDirAcceptsAliasOfOriginalDirectory(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	original := t.TempDir()
	s := New(original, "m")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(original, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := LoadInDir(s.ID, alias); err != nil {
		t.Fatal(err)
	}
}

package session

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
)

func TestUncompactedTranscriptStoredOnce(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	s := New("/project", "fixture")
	s.Messages = []llm.Message{{Role: "user", Content: "task", Images: []llm.Image{{MIMEType: "image/png", Data: "YWJj"}}}}
	s.History = append(s.History, s.Messages...)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path(s.ID))
	if err != nil || bytes.Count(data, []byte("YWJj")) != 1 {
		t.Fatalf("attachment should appear once on disk: %s, %v", data, err)
	}
	got, err := Load(s.ID)
	if err != nil || len(got.History) != 1 || len(got.History[0].Images) != 1 || got.History[0].Images[0].Data != "YWJj" {
		t.Fatalf("lost transcript: %+v %v", got, err)
	}
}

func TestSessionWriter(t *testing.T) {
	if id := os.Getenv("THEENGINE_TEST_SESSION_WRITER"); id != "" {
		s, err := Load(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Acquire(); !errors.Is(err, ErrLocked) {
			t.Fatalf("second process acquired active session: %v", err)
		}
		return
	}
	t.Setenv("THEENGINE_HOME", t.TempDir())
	s := New("/project", "fixture")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	stale, err := Load(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Acquire(); err != nil {
		t.Fatal(err)
	}
	defer s.Release()
	other := exec.Command(os.Args[0], "-test.run=^TestSessionWriter$")
	other.Env = append(os.Environ(), "THEENGINE_TEST_SESSION_WRITER="+s.ID)
	if out, err := other.CombinedOutput(); err != nil {
		t.Fatalf("concurrent writer: %s: %v", out, err)
	}
	if err := stale.Save(); !errors.Is(err, ErrLocked) {
		t.Fatalf("save without lock: %v", err)
	}
	s.Messages = []llm.Message{{Role: "user", Content: "newer"}}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Release()
	if err := stale.Acquire(); !errors.Is(err, ErrStale) {
		t.Fatalf("stale writer: %v", err)
	}
	if err := stale.Save(); !errors.Is(err, ErrStale) {
		t.Fatalf("stale save: %v", err)
	}
}

func TestJournalCrashRecovery(t *testing.T) {
	if id := os.Getenv("THEENGINE_TEST_SESSION_CRASH"); id != "" {
		s, err := Load(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Acquire(); err != nil {
			t.Fatal(err)
		}
		edit := Activity{ID: "first", RunID: "run", PromptID: "prompt", Step: 2, Name: "edit", Target: "file.go"}
		if err := s.RecordMutation(edit); err != nil {
			t.Fatal(err)
		}
		edit.State, edit.Duration, edit.Diff = "done", time.Second, "+new"
		if err := s.RecordResult(edit); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordMutation(Activity{ID: "second", Name: "bash", Target: "deploy"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Save(); err == nil {
			t.Fatal("checkpoint would lose an unresolved mutation")
		}
		// Simulate a crash mid-result without releasing the writer lock.
		f, err := os.OpenFile(journalPath(id), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`{"revision":`); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	t.Setenv("THEENGINE_HOME", t.TempDir())
	stale := New("/project", "fixture")
	stale.History = []llm.Message{{Role: "user", Content: "edit the file"}}
	stale.Messages = []llm.Message{{Role: "user", Content: "summary"}}
	if err := stale.Save(); err != nil {
		t.Fatal(err)
	}
	worker := exec.Command(os.Args[0], "-test.run=^TestJournalCrashRecovery$")
	worker.Env = append(os.Environ(), "THEENGINE_TEST_SESSION_CRASH="+stale.ID)
	if out, err := worker.CombinedOutput(); err != nil {
		t.Fatalf("worker: %s: %v", out, err)
	}
	if err := stale.Acquire(); !errors.Is(err, ErrStale) {
		t.Fatalf("accepted a stale journal: %v", err)
	}
	s, err := Load(stale.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.Verification != "unchecked" || len(s.Recovered) != 2 || len(s.Activities) != 2 {
		t.Fatalf("recovery: %+v", s)
	}
	if a := s.Recovered[0]; a.State != "done" || a.Diff != "+new" || a.Duration != time.Second || a.PromptID != "prompt" || a.RunID != "run" || a.Step != 2 {
		t.Fatalf("lost completed result: %+v", a)
	}
	if s.Recovered[1].State != "unknown" || len(s.Messages) != 2 || !strings.Contains(s.Messages[1].Content, "deploy [unknown]") {
		t.Fatalf("missing interrupted result: %+v", s.Messages)
	}
	if len(s.History) != 2 || s.History[0].Content != "edit the file" || s.Messages[0].Content != "summary" {
		t.Fatalf("model context overwrote transcript: %+v", s.History)
	}
	journal, err := os.ReadFile(journalPath(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Acquire(); err != nil {
		t.Fatal(err)
	}
	s.Release()
	// Snapshot rename succeeded but the old journal entry reappears.
	if err := os.WriteFile(journalPath(s.ID), journal, 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := Load(s.ID)
	if err != nil || len(resumed.Recovered) != 0 || len(resumed.Activities) != 2 || len(resumed.Messages) != 2 {
		t.Fatalf("duplicate recovery: %+v %v", resumed, err)
	}
}

func TestConcurrentToolResults(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	s := New("/project", "fixture")
	if err := s.Acquire(); err != nil {
		t.Fatal(err)
	}
	defer s.Release()
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			if err := s.RecordResult(Activity{ID: fmt.Sprint(i), Name: "read", State: "done", Output: strings.Repeat("abc", 10000)}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := Load(s.ID)
	if err != nil || len(got.Activities) != 10 || got.Verification != "" {
		t.Fatalf("read results: %v", err)
	}
	for _, a := range got.Activities {
		if !strings.Contains(a.Output, "truncated") || len(a.Output) > 9000 {
			t.Fatalf("unbounded output: %d", len(a.Output))
		}
	}
}

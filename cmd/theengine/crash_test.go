package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/session"
)

// Kill the CLI after a mutation has settled but before a final answer exists.
// The restarted CLI must see exactly one exchange and leave later edits alone.
func TestResumeAfterProcessDeath(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("THEENGINE_TEST_ROLE", "cli")
	t.Setenv("THEENGINE_API_KEY", "fixture")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	second := make(chan struct{})
	resumed := make(chan []llm.Message, 1)
	client := llmtest.StreamServer(t, func(n int, req llm.ChatRequest, w http.ResponseWriter, r *http.Request) {
		switch n {
		case 1:
			io.WriteString(w, llmtest.SSE(llmtest.ToolDelta(0, "first-write", "write", `{"path":"marker.txt","content":"original"}`)))
		case 2:
			close(second)
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			}
		case 3:
			resumed <- req.Messages
			io.WriteString(w, llmtest.SSE(llmtest.TextDelta("resumed")))
		default:
			t.Errorf("unexpected request %d", n)
			io.WriteString(w, llmtest.SSE(llmtest.TextDelta("stop")))
		}
	})
	t.Setenv("THEENGINE_BASE_URL", client.BaseURL)
	command := func(args ...string) *exec.Cmd {
		argv := append([]string{"-test.run=^TestCLIHelper$", "--", "-final-only", "-yes", "-m", "fixture"}, args...)
		cmd := exec.CommandContext(ctx, exe, argv...)
		cmd.Dir = work
		return cmd
	}
	first := command("-p", "write the marker")
	var diagnostic bytes.Buffer
	first.Stderr = &diagnostic
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	exit := make(chan error, 1)
	go func() { exit <- first.Wait() }()
	select {
	case <-second:
	case err := <-exit:
		t.Fatalf("exited before second request: %v %s", err, &diagnostic)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := <-exit; err == nil {
		t.Fatal("expected a killed process")
	}
	marker := filepath.Join(work, "marker.txt")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "original" {
		t.Fatalf("initial write: %q %v", data, err)
	}
	if err := os.WriteFile(marker, []byte("later edit"), 0600); err != nil {
		t.Fatal(err)
	}
	list := session.List("")
	if len(list) != 1 {
		t.Fatalf("expected a checkpoint, found %d sessions", len(list))
	}
	id := list[0].ID
	out, err := command("-r", id, "-p", "continue").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "resumed") {
		t.Fatalf("resume: %q %v", out, err)
	}
	assertExchange := func(messages []llm.Message) {
		t.Helper()
		var calls, results int
		for _, msg := range messages {
			for _, call := range msg.ToolCalls {
				if call.ID == "first-write" {
					calls++
				}
			}
			if msg.Role == "tool" && msg.ToolCallID == "first-write" {
				results++
			}
		}
		if calls != 1 || results != 1 {
			t.Fatalf("expected one write exchange, got %d calls and %d results", calls, results)
		}
	}
	select {
	case messages := <-resumed:
		assertExchange(messages)
	default:
		t.Fatal("missing resumed request")
	}
	saved, err := session.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	assertExchange(saved.History)
	if len(saved.Activities) != 1 || saved.Activities[0].Name != "write" || saved.Activities[0].State != "done" {
		t.Fatalf("unexpected tool history: %+v", saved.Activities)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "later edit" {
		t.Fatalf("resume overwrote an intervening edit: %q %v", data, err)
	}
}

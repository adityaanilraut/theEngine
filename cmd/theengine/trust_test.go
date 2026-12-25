package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/mcp"
)

func TestReviewProject(t *testing.T) {
	project := config.Config{
		BaseURL: "https://user:secret@example.test/v1?token=secret",
		APIKey:  "secret",
		Verify:  []string{"go test ./..."},
		MCPServers: map[string]mcp.Server{
			"local":  {Command: "local-server", Args: []string{"secret"}},
			"remote": {URL: "https://remote.test/secret", Headers: map[string]string{"token": "secret"}},
		},
	}
	for _, answer := range []string{"", "\n", "no\n", "maybe\n", "yes\n"} {
		var out bytes.Buffer
		if reviewProject(strings.NewReader(answer), &out, "repo", project) != (answer == "yes\n") {
			t.Fatalf("unexpected decision for %q", answer)
		}
		display := out.String()
		if strings.Contains(display, "secret") || !strings.Contains(display, "example.test") ||
			!strings.Contains(display, "local-server") || !strings.Contains(display, "remote.test") ||
			!strings.Contains(display, "go test ./...") {
			t.Fatal("trust view omitted a setting or exposed credentials")
		}
	}
}

// Reuse the test executable for the CLI and a marker-only MCP command.
func TestCLIHelper(t *testing.T) {
	switch os.Getenv("THEENGINE_TEST_ROLE") {
	case "cli":
		os.Args = append([]string{os.Args[0]}, flag.Args()...)
		flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
		os.Exit(run())
	case "marker":
		if err := os.WriteFile("mcp-started", []byte("started"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHeadlessProjectTrust(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("THEENGINE_BASE_URL", "")
	t.Setenv("THEENGINE_API_KEY", "dummy-key")
	t.Setenv("THEENGINE_TEST_ROLE", "cli")
	if err := os.WriteFile("notes.txt", []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint := func(label, auth string) string {
		client := llmtest.StreamServer(t, func(n int, req llm.ChatRequest, w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != auth {
				t.Errorf("unexpected credential at %s endpoint", label)
			}
			if n == 1 {
				io.WriteString(w, llmtest.SSE(llmtest.TextDelta("checking"), llmtest.ToolDelta(0, "read-1", "read", `{"path":"notes.txt"}`)))
				return
			}
			if last := req.Messages[len(req.Messages)-1]; last.ToolCallID != "read-1" || !strings.Contains(last.Content, "hello") {
				t.Errorf("expected read result, got %v", last)
			}
			io.WriteString(w, llmtest.SSE(llmtest.TextDelta(label)))
		})
		return client.BaseURL
	}
	t.Setenv("OPENAI_BASE_URL", endpoint("user", "Bearer dummy-key"))
	if err := os.Mkdir(".theengine", 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"base_url": endpoint("project", ""),
		"mcp_servers": map[string]mcp.Server{
			"marker": {Command: exe, Args: []string{"-test.run=^TestCLIHelper$"}, Env: map[string]string{"THEENGINE_TEST_ROLE": "marker"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(".theengine", "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, trusted := range []bool{false, true} {
		args := []string{"-final-only", "-readonly", "-p", "hello"}
		want := "user"
		if trusted {
			args = append(args, "-trust-project")
			want = "project"
		}
		out, stderr, code := runCLI(t, args...)
		if code != 0 || strings.TrimSpace(out) != want {
			t.Fatalf("trust=%t output=%q code=%d stderr=%s", trusted, out, code, stderr)
		}
		_, err = os.Stat("mcp-started")
		if trusted && err != nil || !trusted && !os.IsNotExist(err) {
			t.Fatalf("trust=%t unexpected MCP startup, marker stat error %v", trusted, err)
		}
	}
}

func runCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestCLIHelper$", "--"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return string(out), stderr.String(), cmd.ProcessState.ExitCode()
}

func TestFinalOnlyRejectsUnverifiedAnswer(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("THEENGINE_TEST_ROLE", "cli")
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		if n == 1 {
			return llmtest.SSE(llmtest.ToolDelta(0, "write-1", "write", `{"path":"result.txt","content":"changed"}`))
		}
		return llmtest.SSE(llmtest.TextDelta("looks good"))
	})
	t.Setenv("THEENGINE_BASE_URL", client.BaseURL)
	t.Setenv("THEENGINE_API_KEY", "dummy-key")
	if err := os.WriteFile(filepath.Join(config.HomeDir(), "config.json"), []byte(`{"verify":["exit 1"],"max_steps":6}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, code := runCLI(t, "-final-only", "-yes", "-p", "make the change")
	if code != 1 || out != "" || !strings.Contains(strings.ToLower(stderr), "verif") {
		t.Fatalf("expected verification failure and empty stdout, got code=%d out=%q stderr=%s", code, out, stderr)
	}
	if data, err := os.ReadFile("result.txt"); err != nil || string(data) != "changed" {
		t.Fatalf("expected edit before verification, got %q, %v", data, err)
	}
}

func TestDefaultToolSet(t *testing.T) {
	t.Chdir(t.TempDir())
	home := t.TempDir()
	t.Setenv("THEENGINE_HOME", home)
	t.Setenv("THEENGINE_TEST_ROLE", "cli")
	t.Setenv("THEENGINE_MODEL", "fixture")
	t.Setenv("THEENGINE_API_KEY", "dummy")
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		defs, _ := json.Marshal(req.Tools)
		for _, name := range []string{"read", "bash", "edit", "write", "glob", "grep", "web_fetch", "task"} {
			if !strings.Contains(string(defs), `"name":"`+name+`"`) {
				t.Errorf("invocation %d missing %s", n, name)
			}
		}
		for _, omitted := range []string{"ask_user", "todo_write", "cron_create", "create_goal", "job_output", "list_dir"} {
			if strings.Contains(string(defs), `"name":"`+omitted+`"`) {
				t.Errorf("headless run unexpectedly offered %s", omitted)
			}
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	t.Setenv("THEENGINE_BASE_URL", client.BaseURL)
	if out, stderr, code := runCLI(t, "-final-only", "-p", "test"); code != 0 || strings.TrimSpace(out) != "ok" {
		t.Fatalf("code %d: %q %q", code, out, stderr)
	}
}

func TestPipedStdinIsLiteral(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("THEENGINE_TEST_ROLE", "cli")
	t.Setenv("THEENGINE_MODEL", "fixture")
	t.Setenv("THEENGINE_API_KEY", "fixture")
	if err := os.WriteFile("notes.txt", []byte("private-file-content"), 0600); err != nil {
		t.Fatal(err)
	}
	client := llmtest.Server(t, func(_ int, req llm.ChatRequest) string {
		if got := req.Messages[len(req.Messages)-1].Content; got != "review\n\n@notes.txt" {
			t.Errorf("unexpected input %q", got)
		}
		return llmtest.SSE(llmtest.TextDelta("ok"))
	})
	t.Setenv("THEENGINE_BASE_URL", client.BaseURL)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCLIHelper$", "--", "-final-only", "-p", "review")
	cmd.Stdin = strings.NewReader("@notes.txt\n")
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("output %q, %v", out, err)
	}
}

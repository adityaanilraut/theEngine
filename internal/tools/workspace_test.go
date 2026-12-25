package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func prepareNative(t *testing.T, name, args string) *tools.PreparedCall {
	t.Helper()
	for _, tool := range tools.Native() {
		if !tool.Matches(name) {
			continue
		}
		p, err := tool.Prepare(json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Fatalf("missing tool %s", name)
	return nil
}

func TestPreviewAndPersistentUndo(t *testing.T) {
	t.Chdir(t.TempDir())
	history := filepath.Join(t.TempDir(), "undo", "test.json")
	open := func() *tools.Workspace {
		w, err := tools.OpenWorkspace(history)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	w := open()
	put := func(text string) {
		if err := os.WriteFile("a", []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put("before")
	perm := &permissions.Permissions{Mode: permissions.Ask, Ask: func(_ context.Context, r permissions.Request) (string, error) {
		if r.Preview == "" || !strings.Contains(r.Details(), r.Preview) {
			t.Fatal("missing preview")
		}
		return "yes", nil
	}}
	stage := func(name, args string) *tools.PreparedCall {
		p := prepareNative(t, name, args)
		if err := w.Bind(p); err != nil {
			t.Fatal(err)
		}
		if err := perm.Authorize(t.Context(), p, "run"); err != nil {
			t.Fatal(err)
		}
		return p
	}
	apply := func(name, args string) {
		if _, err := stage(name, args).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	apply("edit", `{"path":"a","old_string":"before","new_string":"mid"}`)
	apply("write_file", `{"path":"a","content":"after"}`)
	apply("write", `{"path":"new","content":"created"}`)
	w = open()
	diff, err := w.Review("", false)
	if err != nil || !strings.Contains(diff, "before") || !strings.Contains(diff, "after") || strings.Contains(diff, "mid") {
		t.Fatalf("diff %q: %v", diff, err)
	}
	pending := stage("write", `{"path":"a","content":"other"}`)
	put("mine")
	if _, err := pending.Run(t.Context()); err == nil {
		t.Fatal("overwrote post-approval change")
	}
	if _, err := w.Review("", true); err == nil {
		t.Fatal("overwrote user changes")
	}
	if _, err := os.Stat("new"); err != nil {
		t.Fatal("partial undo")
	}
	if _, err := w.Review("new", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("new"); !os.IsNotExist(err) {
		t.Fatal("created file still present")
	}
	put("after")
	if _, err := open().Review("", true); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile("a"); err != nil || string(data) != "before" {
		t.Fatalf("undo: %q %v", data, err)
	}
	if fi, err := os.Stat(history); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("history: %v %v", fi, err)
	}
}

func TestWorkspaceBoundariesAndPermissionAliases(t *testing.T) {
	t.Chdir(t.TempDir())
	outside, extra := t.TempDir(), t.TempDir()
	w, err := tools.OpenWorkspace(filepath.Join(t.TempDir(), "undo.json"), extra)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Resolve(filepath.Join(extra, "new", "file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, "link"); err != nil {
		t.Skip(err)
	}
	for name, args := range map[string]string{
		"read":     fmt.Sprintf(`{"path":%q}`, outside),
		"write":    `{"path":"link/new/file","content":"x"}`,
		"bash":     `{"command":"pwd","cwd":"link"}`,
		"list_dir": `{"path":"link"}`,
		"grep":     `{"pattern":"x","path":"link"}`,
		"glob":     `{"pattern":"*.go","path":"link"}`,
	} {
		if err := w.Bind(prepareNative(t, name, args)); err == nil {
			t.Errorf("%s escaped", name)
		}
	}
	if err := os.WriteFile("private", []byte("hidden"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private", "public"); err != nil {
		t.Fatal(err)
	}
	for name, rule := range map[string]string{"edit": "edit_file:private", "edit_file": "edit:private"} {
		p := prepareNative(t, name, `{"path":"public","old_string":"bad","new_string":"x"}`)
		if err := w.Bind(p); err != nil {
			t.Fatal(err)
		}
		perm := &permissions.Permissions{Mode: permissions.Allow, Deny: []string{rule}}
		if err := perm.Authorize(t.Context(), p, ""); err == nil || !strings.Contains(err.Error(), "denied by rule") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSearchEndpoint(t *testing.T) {
	t.Setenv("BRAVE_SEARCH_API_KEY", "secret")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Subscription-Token") != "" || r.URL.Query().Get("q") != "one & two" || r.URL.Query().Get("format") != "json" {
			t.Error("wrong request")
		}
		fmt.Fprint(w, `{"results":[{"title":"First","url":"https://example.com/","content":"answer"},{"title":"Second","url":"https://example.com/2"}]}`)
	}))
	defer server.Close()
	out, err := tools.WebSearch(server.URL).Run(t.Context(), json.RawMessage(`{"query":"one & two","limit":1}`))
	if err != nil || !strings.Contains(out, "answer") || strings.Contains(out, "Second") {
		t.Fatalf("search %q: %v", out, err)
	}
}

func TestBackgroundCancellation(t *testing.T) {
	jobs := tools.NewJobs()
	defer jobs.KillAll()
	id := jobs.Start("worker", func(ctx context.Context) (string, error) { <-ctx.Done(); return "stopped", ctx.Err() })
	if !jobs.RunningAfter(0) {
		t.Fatal("missing worker")
	}
	if _, err := jobs.Inspect(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	jobs.KillAll()
	if jobs.RunningAfter(0) || !strings.Contains(jobs.Notices(), "worker") || jobs.Notices() != "" {
		t.Fatal("missing or repeated completion")
	}
	jobs.Reset()
	if _, err := jobs.Inspect(t.Context(), id, false); err == nil {
		t.Fatal("job leaked into new session")
	}
}

func TestReadVersionsAndCompleteDiff(t *testing.T) {
	t.Chdir(t.TempDir())
	w, err := tools.OpenWorkspace(filepath.Join(t.TempDir(), "undo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.FullDiff(); err == nil {
		t.Fatal("empty clipboard diff should fail")
	}
	var versions tools.ReadVersions
	prepare := func(name, args string) *tools.PreparedCall {
		p := prepareNative(t, name, args)
		p.Versions = &versions
		if err := w.Bind(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	read := func() {
		if _, err := prepare("read", `{"path":"a"}`).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile("a", []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	read()
	if err := os.WriteFile("a", []byte("external edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"path": "a", "content": strings.Repeat("line\n", 120) + "last\n"})
	if err := prepare("write", string(args)).Stage("run"); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("stale write: %v", err)
	}
	read()
	p := prepare("write", string(args))
	if err := p.Stage("run"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	full, err := w.FullDiff()
	if err != nil || !strings.Contains(full, "+ last") || strings.Contains(p.Preview, "+ last") {
		t.Fatalf("full=%q preview=%q err=%v", full, p.Preview, err)
	}
	if files, add, del := w.ChangeStats("run"); files != 1 || add != 121 || del != 1 {
		t.Fatalf("+%d -%d", add, del)
	}
}

func TestProtectedPaths(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if err := os.WriteFile(".theengineignore", []byte("private/\n*.hidden\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err := tools.OpenWorkspace(filepath.Join(t.TempDir(), "history"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", ".env.local", "id_rsa", "auth.pem", "private/file", "nested/test.hidden"} {
		if _, err = w.Resolve(name); err == nil {
			t.Errorf("allowed %s", name)
		}
	}
}

func TestAllowExternalReads(t *testing.T) {
	root := t.TempDir()
	ext := t.TempDir()
	t.Chdir(root)
	extFile := filepath.Join(ext, "nginx.conf")
	extSecret := filepath.Join(ext, ".env")
	if err := os.WriteFile(extFile, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extSecret, []byte("SECRET=1"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err := tools.OpenWorkspace(filepath.Join(t.TempDir(), "history"))
	if err != nil {
		t.Fatal(err)
	}
	w.SetAllowExternalReads(true)
	readTool := tools.Native()[0]
	for _, tItem := range tools.Native() {
		if tItem.Name == "read" {
			readTool = tItem
		}
	}
	callFor := func(tool *tools.Tool, args map[string]string) *tools.PreparedCall {
		raw, _ := json.Marshal(args)
		p, err := tool.Prepare(raw)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := w.Bind(callFor(readTool, map[string]string{"path": extFile})); err != nil {
		t.Fatalf("external read denied: %v", err)
	}
	if err := w.Bind(callFor(readTool, map[string]string{"path": extSecret})); err == nil {
		t.Fatal("external sensitive read allowed")
	}
	var writeTool *tools.Tool
	for _, tItem := range tools.Native() {
		if tItem.Name == "write" {
			writeTool = tItem
		}
	}
	if err := w.Bind(callFor(writeTool, map[string]string{"path": extFile, "content": "x"})); err == nil {
		t.Fatal("external write allowed")
	}
}

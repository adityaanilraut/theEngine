package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func runToolFrom(t *testing.T, ts []*Tool, name string, args any) (string, error) {
	t.Helper()
	data, _ := json.Marshal(args)
	for _, tool := range ts {
		if tool.Matches(name) {
			return tool.Run(context.Background(), data)
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

func runTool(t *testing.T, name string, args any) (string, error) {
	t.Helper()
	return runToolFrom(t, Native(), name, args)
}

func TestPreparedVerificationWithoutWorkspace(t *testing.T) {
	t.Chdir(t.TempDir())
	native := writeFile()
	args := json.RawMessage(`{"path":"example","content":"ok","verify":true}`)
	call, err := WithVerification(native).Prepare(args)
	if err != nil || !call.Verify {
		t.Fatalf("prepare with verification: %v", err)
	}
	if _, err := native.Prepare(args); err == nil {
		t.Fatal("verification flag leaked into the shared tool schema")
	}
	if _, err := call.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestFileTools(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "a.go")
	if _, err := runTool(t, "write_file", map[string]any{"path": p, "content": "package a\n\nfunc A() {}\nfunc B() {}\n"}); err != nil {
		t.Fatal(err)
	}
	out, err := runTool(t, "read_file", map[string]any{"path": p, "offset": 3, "limit": 1})
	if err != nil || !strings.Contains(out, "     3\tfunc A() {}") || !strings.Contains(out, "more lines (use offset=4 to continue)") {
		t.Fatalf("read_file: %q %v", out, err)
	}
	if out, _ := runTool(t, "read_file", map[string]any{"path": p, "limit": -1}); !strings.Contains(out, "func B") {
		t.Errorf("read_file with negative limit: %q", out)
	}
	empty := filepath.Join(dir, "empty.txt")
	os.WriteFile(empty, nil, 0o644)
	if out, _ := runTool(t, "read_file", map[string]any{"path": empty}); out != "(empty file)" {
		t.Errorf("read_file empty: %q", out)
	}
	os.Remove(empty)
	if _, err := runTool(t, "edit_file", map[string]any{"path": p, "old_string": "func", "new_string": "fn"}); err == nil {
		t.Error("ambiguous edit should fail")
	}
	if _, err := runTool(t, "edit_file", map[string]any{"path": p, "old_string": "func A", "new_string": "func Alpha"}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "notes.md"), []byte("TODO: Alpha\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755)
	os.WriteFile(filepath.Join(dir, "node_modules", "x.go"), []byte("func Alpha"), 0o644)

	out, _ = runTool(t, "grep", map[string]any{"pattern": "alpha", "path": dir, "ignore_case": true})
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "a.go:3:func Alpha") {
		t.Errorf("grep: %q", out)
	}
	out, _ = runTool(t, "grep", map[string]any{"pattern": "Alpha", "path": dir, "glob": "*.md"})
	if !strings.Contains(out, "notes.md:1:") || strings.Contains(out, "a.go") {
		t.Errorf("grep with glob: %q", out)
	}
	out, _ = runTool(t, "glob", map[string]any{"pattern": "**/*.{go,md}", "path": dir})
	if strings.Count(out, "\n") != 1 || strings.Contains(out, "node_modules") {
		t.Errorf("glob: %q", out)
	}
	out, _ = runTool(t, "list_dir", map[string]any{"path": dir})
	if !strings.Contains(out, "sub/") || !strings.Contains(out, "notes.md") {
		t.Errorf("list_dir: %q", out)
	}

	// CRLF and no trailing newline in read_file
	crlf := filepath.Join(dir, "crlf.txt")
	os.WriteFile(crlf, []byte("line1\r\nline2\r\nline3"), 0o644)
	out, err = runTool(t, "read_file", map[string]any{"path": crlf, "offset": 1, "limit": 2})
	if err != nil || strings.Contains(out, "\r") || !strings.Contains(out, "more lines (use offset=3 to continue)") {
		t.Errorf("read_file crlf: %q %v", out, err)
	}
	// Identical edit_file should fail
	if _, err := runTool(t, "edit_file", map[string]any{"path": crlf, "old_string": "line1", "new_string": "line1"}); err == nil {
		t.Error("identical edit_file should fail")
	}
	// Trailing newline should not create phantom empty-line match in grep
	out, err = runTool(t, "grep", map[string]any{"pattern": "^$", "path": filepath.Join(dir, "notes.md")})
	if err != nil || out != "no matches" {
		t.Errorf("grep phantom trailing line: %q %v", out, err)
	}
	// Single-file grep with slash glob
	out, err = runTool(t, "grep", map[string]any{"pattern": "Alpha", "path": p, "glob": "**/*.go"})
	if err != nil || !strings.Contains(out, "a.go:3:func Alpha") {
		t.Errorf("grep single file with slash glob: %q %v", out, err)
	}
	// Todo with nil logger should not panic
	if out, err := NewTodoStore().Tool(nil).Run(context.Background(), json.RawMessage(`{"todos":[{"content":"x","status":"pending"}]}`)); err != nil || out != "Plan updated." {
		t.Errorf("Todo(nil): %q %v", out, err)
	}
	// Empty glob/grep patterns should fail
	if _, err := runTool(t, "glob", map[string]any{"pattern": "", "path": dir}); err == nil {
		t.Error("empty glob pattern should fail")
	}
	if _, err := runTool(t, "grep", map[string]any{"pattern": "", "path": dir}); err == nil {
		t.Error("empty grep pattern should fail")
	}
	// Windows-style backslashes in glob patterns should normalize to slashes
	if out, err := runTool(t, "glob", map[string]any{"pattern": `sub\*.go`, "path": dir}); err != nil || !strings.Contains(out, "a.go") {
		t.Errorf("backslash glob: %q %v", out, err)
	}
}

func TestGlobRegexp(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"**/*.go", "a/b/c.go", true},
		{"**/*.go", "c.go", true},
		{"src/*.go", "src/a.go", true},
		{"src/*.go", "src/x/a.go", false},
		{"*.{go,md}", "x.md", true},
		{"a?c", "abc", true},
		{"docs/**", "docs/a/b.txt", true},
		{"café*.txt", "café-1.txt", true},
	}
	for _, c := range cases {
		re, err := globRegexp(c.pattern)
		if err != nil || re.MatchString(c.path) != c.want {
			t.Errorf("glob %q on %q: want %v (err %v)", c.pattern, c.path, c.want, err)
		}
	}
	if _, err := globRegexp("*.{go,md"); err == nil {
		t.Error("unclosed brace should fail")
	}
}

func TestHeadTailBuffer(t *testing.T) {
	b := &headTailBuffer{headMax: 10, tailMax: 10}
	b.Write([]byte("0123456789"))
	b.Write([]byte("abcdefghij"))
	if got := b.String(); got != "0123456789abcdefghij" || b.Len() != 20 {
		t.Fatalf("small: %q len=%d", got, b.Len())
	}
	b.Write([]byte("KLMNOPQRST"))
	got := b.String()
	if !strings.HasPrefix(got, "0123456789") || !strings.HasSuffix(got, "KLMNOPQRST") || !strings.Contains(got, "10 bytes omitted") || b.Len() != 30 {
		t.Errorf("capped: %q len=%d", got, b.Len())
	}
}

func TestBashAndJobs(t *testing.T) {
	jobs := NewJobs()
	defer jobs.KillAll()
	ts := NativeWithJobs(jobs)

	if _, err := runToolFrom(t, ts, "bash", map[string]any{"command": "   "}); err == nil {
		t.Error("empty bash command should fail")
	}
	out, err := runToolFrom(t, ts, "bash", map[string]any{"command": "echo out; echo err >&2; exit 3"})
	if err == nil || !strings.Contains(out, "out") || !strings.Contains(out, "err") {
		t.Fatalf("bash: %q %v", out, err)
	}
	if _, err := runToolFrom(t, ts, "bash", map[string]any{"command": "sleep 5", "timeout": 1}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout: %v", err)
	}
	if out, err := runToolFrom(t, ts, "bash", map[string]any{"command": "echo ok", "timeout": -1}); err != nil || strings.TrimSpace(out) != "ok" {
		t.Errorf("negative timeout should use the default: %q %v", out, err)
	}
	out, err = runToolFrom(t, ts, "bash", map[string]any{"command": "echo start; sleep 0.2; echo end", "background": true})
	var id int
	if _, serr := fmt.Sscanf(out, "started background job %d", &id); err != nil || serr != nil {
		t.Fatalf("background: %q %v", out, err)
	}
	out, _ = runToolFrom(t, ts, "job_output", map[string]any{"id": id, "wait": 5})
	if !strings.Contains(out, "exited: 0") || !strings.Contains(out, "end") {
		t.Errorf("job_output: %q", out)
	}
	runToolFrom(t, ts, "bash", map[string]any{"command": "sleep 30", "background": true})
	out, _ = runToolFrom(t, ts, "job_kill", map[string]any{"id": id + 1})
	if !strings.Contains(out, "exited") {
		t.Errorf("job_kill: %q", out)
	}
	runToolFrom(t, ts, "bash", map[string]any{"command": "sleep 30", "background": true})
	jobs.KillAll()
	if j := jobs.get(id + 2); j == nil || !strings.HasPrefix(j.status(), "exited") {
		t.Errorf("KillAll did not reap job: %v", j.status())
	}
}

func TestCanceledBackgroundShellDoesNotStartJob(t *testing.T) {
	jobs := NewJobs()
	defer jobs.KillAll()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := bash(jobs).Run(ctx, json.RawMessage(`{"command":"echo ok","background":true}`))
	if !errors.Is(err, context.Canceled) || jobs.list() != "no jobs" {
		t.Fatalf("canceled shell call returned %v with jobs %q", err, jobs.list())
	}
}

func findTool(ts []*Tool, name string) *Tool {
	for _, tl := range ts {
		if tl.Name == name {
			return tl
		}
	}
	return nil
}

func TestParallelEditFileSamePath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "shared.txt")
	var initial strings.Builder
	for i := range 10 {
		fmt.Fprintf(&initial, "line_%d=old\n", i)
	}
	if err := os.WriteFile(p, []byte(initial.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	edit := findTool(Native(), "edit")
	var wg sync.WaitGroup
	errs := make([]error, 10)
	for i := range 10 {
		wg.Go(func() {
			args, _ := json.Marshal(map[string]any{
				"path":       p,
				"old_string": fmt.Sprintf("line_%d=old", i),
				"new_string": fmt.Sprintf("line_%d=new", i),
			})
			_, errs[i] = edit.Run(context.Background(), args)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("edit %d failed: %v", i, err)
		}
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		want := fmt.Sprintf("line_%d=new", i)
		if !strings.Contains(string(data), want) {
			t.Errorf("lost concurrent edit %q in:\n%s", want, data)
		}
	}
}

func TestReadFileBytePaginationAndGuards(t *testing.T) {
	dir := t.TempDir()
	// Reading a directory should suggest list_dir.
	if _, err := runTool(t, "read_file", map[string]any{"path": dir}); err == nil || !strings.Contains(err.Error(), "list_dir") {
		t.Errorf("expected list_dir hint for directory, got %v", err)
	}
	// Large file (~50KB) should stop cleanly under MaxOutput and report exact next offset.
	p := filepath.Join(dir, "big.txt")
	var sb strings.Builder
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&sb, "line-%04d %s\n", i, strings.Repeat("a", 80))
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out1, err := runTool(t, "read_file", map[string]any{"path": p})
	if err != nil {
		t.Fatal(err)
	}
	if len(out1) > MaxOutput {
		t.Fatalf("read_file exceeded MaxOutput: %d", len(out1))
	}
	if !strings.Contains(out1, "output size limit reached; use offset=") {
		t.Fatalf("expected byte-limit pagination hint, got tail: %q", out1[max(0, len(out1)-120):])
	}
	var nextOffset int
	idx := strings.LastIndex(out1, "use offset=")
	if _, err := fmt.Sscanf(out1[idx:], "use offset=%d", &nextOffset); err != nil || nextOffset <= 1 {
		t.Fatalf("failed to parse next offset from %q: %v", out1[idx:], err)
	}
	// Verify the line before nextOffset was included and nextOffset was not.
	prevMarker := fmt.Sprintf("line-%04d ", nextOffset-1)
	nextMarker := fmt.Sprintf("line-%04d ", nextOffset)
	if !strings.Contains(out1, prevMarker) || strings.Contains(out1, nextMarker) {
		t.Fatalf("pagination boundary mismatch at offset=%d", nextOffset)
	}
	out2, err := runTool(t, "read_file", map[string]any{"path": p, "offset": nextOffset})
	if err != nil || !strings.Contains(out2, nextMarker) || !strings.Contains(out2, "line-0600 ") {
		t.Fatalf("second page failed: err=%v hasNext=%v hasEnd=%v", err, strings.Contains(out2, nextMarker), strings.Contains(out2, "line-0600 "))
	}
}

func TestAtomicWriteAndMultiEdit(t *testing.T) {
	dir := t.TempDir()
	// Symlink target preserved by write_file and list_dir shows symlinked dir with /.
	target := filepath.Join(dir, "real.sh")
	if err := os.WriteFile(target, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.sh")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := runTool(t, "write_file", map[string]any{"path": link, "content": "#!/bin/sh\necho new\n"}); err != nil {
			t.Fatal(err)
		}
		if lfi, err := os.Lstat(link); err != nil || lfi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("write_file replaced symlink instead of writing target")
		}
		if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("write_file did not preserve mode 0755: got %o err=%v", fi.Mode().Perm(), err)
		}
		// Symlinked directory in list_dir
		subDir := filepath.Join(dir, "realdir")
		os.Mkdir(subDir, 0o755)
		os.Symlink(subDir, filepath.Join(dir, "linkdir"))
		listed, err := runTool(t, "list_dir", map[string]any{"path": dir})
		if err != nil || !strings.Contains(listed, "linkdir/") {
			t.Errorf("list_dir symlink dir: %q %v", listed, err)
		}
	}

	// Multi-edit atomic success and rollback on failure.
	p := filepath.Join(dir, "multi.go")
	orig := "package p\n\nconst A = 1\nconst B = 2\nconst C = 3\n"
	os.WriteFile(p, []byte(orig), 0o644)
	if _, err := runTool(t, "edit_file", map[string]any{
		"path": p,
		"edits": []map[string]any{
			{"old_string": "const A = 1", "new_string": "const A = 10"},
			{"old_string": "does not exist", "new_string": "x"},
		},
	}); err == nil || !strings.Contains(err.Error(), "edit 2:") {
		t.Fatalf("expected edit 2 failure, got %v", err)
	}
	if data, _ := os.ReadFile(p); string(data) != orig {
		t.Fatalf("failed multi-edit modified file: %q", data)
	}
	out, err := runTool(t, "edit_file", map[string]any{
		"path": p,
		"edits": []map[string]any{
			{"old_string": "const A = 1", "new_string": "const A = 10"},
			{"old_string": "const C = 3", "new_string": "const C = 30"},
		},
	})
	if err != nil || !strings.Contains(out, "2 edits") {
		t.Fatalf("multi-edit failed: %q %v", out, err)
	}
	if data, _ := os.ReadFile(p); !strings.Contains(string(data), "const A = 10") || !strings.Contains(string(data), "const C = 30") {
		t.Fatalf("multi-edit content mismatch: %q", data)
	}
	// Mixing edits and old_string must fail.
	if _, err := runTool(t, "edit_file", map[string]any{
		"path":       p,
		"old_string": "const B = 2",
		"new_string": "const B = 20",
		"edits":      []map[string]any{{"old_string": "const B = 2", "new_string": "const B = 20"}},
	}); err == nil {
		t.Error("mixing edits and old_string should fail")
	}

	// CRLF fallback matching with LF input preserves CRLF.
	crlf := filepath.Join(dir, "win.txt")
	os.WriteFile(crlf, []byte("one\r\ntwo\r\nthree\r\n"), 0o644)
	if _, err := runTool(t, "edit_file", map[string]any{
		"path":       crlf,
		"old_string": "one\ntwo",
		"new_string": "ONE\nTWO",
	}); err != nil {
		t.Fatalf("CRLF edit failed: %v", err)
	}
	if data, _ := os.ReadFile(crlf); string(data) != "ONE\r\nTWO\r\nthree\r\n" {
		t.Fatalf("CRLF edit mangled line endings: %q", data)
	}

	// Binary file rejected by edit_file.
	bin := filepath.Join(dir, "bin.dat")
	os.WriteFile(bin, []byte("abc\x00def"), 0o644)
	if _, err := runTool(t, "edit_file", map[string]any{"path": bin, "old_string": "abc", "new_string": "xyz"}); err == nil {
		t.Error("binary edit_file should fail")
	}
}

func TestGitignoreAndGrepModes(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	os.MkdirAll(filepath.Join(dir, "build"), 0o755)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("# comment\n*.log\n!keep.log\nbuild/\n/rootonly.txt\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "app.log"), []byte("MATCH ignored log\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "keep.log"), []byte("MATCH kept log\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "build", "out.txt"), []byte("MATCH build\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "rootonly.txt"), []byte("MATCH root\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "rootonly.txt"), []byte("MATCH subroot\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "code.go"), []byte("l1\nl2\nfoo(bar)[0]\nl4\nl5\nl6\nl7\nfoo(bar)[0]\nl9\n"), 0o644)

	// glob honors .gitignore (negation, dir-only, anchored)
	out, err := runTool(t, "glob", map[string]any{"pattern": "**/*", "path": dir})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "app.log") || strings.Contains(out, "build/out.txt") || strings.Contains(out, filepath.Join(dir, "rootonly.txt")+"\n") {
		t.Errorf("glob failed to ignore .gitignore files:\n%s", out)
	}
	if !strings.Contains(out, "keep.log") || !strings.Contains(out, filepath.Join("sub", "rootonly.txt")) {
		t.Errorf("glob wrongly excluded files:\n%s", out)
	}
	// no_ignore includes ignored files
	outAll, err := runTool(t, "glob", map[string]any{"pattern": "*.log", "path": dir, "no_ignore": true})
	if err != nil || !strings.Contains(outAll, "app.log") {
		t.Errorf("glob no_ignore: %q %v", outAll, err)
	}
	// exclude filters files
	outEx, err := runTool(t, "glob", map[string]any{"pattern": "**/*", "path": dir, "exclude": "*.log"})
	if err != nil || strings.Contains(outEx, "keep.log") || !strings.Contains(outEx, "code.go") {
		t.Errorf("glob exclude: %q %v", outEx, err)
	}
	// Ancestor .gitignore when searching inside a subdirectory of a git repo
	os.WriteFile(filepath.Join(dir, "sub", "nested.log"), []byte("MATCH nested\n"), 0o644)
	outSub, err := runTool(t, "glob", map[string]any{"pattern": "*", "path": filepath.Join(dir, "sub")})
	if err != nil || strings.Contains(outSub, "nested.log") || !strings.Contains(outSub, "rootonly.txt") {
		t.Errorf("ancestor gitignore in sub: %q %v", outSub, err)
	}

	// grep fixed_strings + context + hunk separator
	codePath := filepath.Join(dir, "sub", "code.go")
	outGrep, err := runTool(t, "grep", map[string]any{
		"pattern":       "foo(bar)[0]",
		"path":          codePath,
		"fixed_strings": true,
		"context":       1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outGrep, "-2-l2") || !strings.Contains(outGrep, ":3:foo(bar)[0]") ||
		!strings.Contains(outGrep, "-4-l4") || !strings.Contains(outGrep, "\n--\n") ||
		!strings.Contains(outGrep, "-7-l7") || !strings.Contains(outGrep, ":8:foo(bar)[0]") {
		t.Errorf("grep context/fixed_strings unexpected:\n%s", outGrep)
	}

	// grep output_mode: files_with_matches & count
	outFiles, err := runTool(t, "grep", map[string]any{
		"pattern":     "MATCH",
		"path":        dir,
		"output_mode": "files_with_matches",
	})
	if err != nil || strings.Contains(outFiles, "app.log") || !strings.Contains(outFiles, "keep.log") || strings.Contains(outFiles, ":1:") {
		t.Errorf("grep files_with_matches: %q %v", outFiles, err)
	}
	outCount, err := runTool(t, "grep", map[string]any{
		"pattern":       "foo(bar)[0]",
		"path":          dir,
		"fixed_strings": true,
		"output_mode":   "count",
	})
	if err != nil || !strings.HasSuffix(strings.TrimSpace(outCount), "code.go:2") {
		t.Errorf("grep count: %q %v", outCount, err)
	}

	// Character class in globRegexp
	re, err := globRegexp("file[0-9][!a].txt")
	if err != nil || !re.MatchString("file5b.txt") || re.MatchString("file5a.txt") {
		t.Errorf("glob char class failed: err=%v", err)
	}
}

func TestBashCwdSigtermAndIncrementalJobs(t *testing.T) {
	jobs := NewJobs()
	defer jobs.KillAll()
	ts := NativeWithJobs(jobs)

	// cwd parameter
	sub := t.TempDir()
	out, err := runToolFrom(t, ts, "bash", map[string]any{"command": "pwd", "cwd": sub})
	if err != nil {
		t.Fatal(err)
	}
	wantDir, _ := filepath.EvalSymlinks(sub)
	gotDir, _ := filepath.EvalSymlinks(strings.TrimSpace(out))
	if wantDir != gotDir {
		t.Errorf("bash cwd = %q, want %q", gotDir, wantDir)
	}
	if _, err := runToolFrom(t, ts, "bash", map[string]any{"command": "pwd", "cwd": filepath.Join(sub, "missing")}); err == nil {
		t.Error("expected error for missing cwd")
	}

	// Graceful SIGTERM before SIGKILL on Unix
	if runtime.GOOS != "windows" {
		marker := filepath.Join(sub, "got-term")
		cmd := fmt.Sprintf("trap 'echo ok > %s; exit 0' TERM; sleep 10 & wait", marker)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		bashTool := findTool(ts, "bash")
		args, _ := json.Marshal(map[string]any{"command": cmd})
		_, _ = bashTool.Run(ctx, args)
		if data, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(data)) != "ok" {
			t.Errorf("expected graceful SIGTERM trap to write marker, err=%v data=%q", err, data)
		}
	}

	// Incremental job_output, wait_for, tail, and ctx cancellation propagation.
	out, err = runToolFrom(t, ts, "bash", map[string]any{
		"command":    "echo line1; echo READY; sleep 0.3; echo line3; echo line4",
		"background": true,
		"cwd":        sub,
	})
	if err != nil {
		t.Fatal(err)
	}
	var id int
	if _, err := fmt.Sscanf(out, "started background job %d", &id); err != nil {
		t.Fatalf("parse job id: %q %v", out, err)
	}
	// wait_for returns early once READY appears
	out1, err := runToolFrom(t, ts, "job_output", map[string]any{"id": id, "wait": 5, "wait_for": "READY", "incremental": true})
	if err != nil || !strings.Contains(out1, "READY") {
		t.Fatalf("job_output wait_for: %q %v", out1, err)
	}
	// Wait for completion, then read incrementally — body should NOT repeat line1/READY
	out2, err := runToolFrom(t, ts, "job_output", map[string]any{"id": id, "wait": 5, "incremental": true})
	_, body2, _ := strings.Cut(out2, "\n")
	if err != nil || !strings.Contains(body2, "line4") || strings.Contains(body2, "line1") || strings.Contains(body2, "READY") {
		t.Fatalf("job_output incremental: %q %v", out2, err)
	}
	// Another incremental read with no new output
	out3, err := runToolFrom(t, ts, "job_output", map[string]any{"id": id, "incremental": true})
	if err != nil || !strings.Contains(out3, "(no new output)") {
		t.Fatalf("job_output empty incremental: %q %v", out3, err)
	}
	// tail returns only last 2 lines
	outTail, err := runToolFrom(t, ts, "job_output", map[string]any{"id": id, "tail": 2})
	_, bodyTail, _ := strings.Cut(outTail, "\n")
	if err != nil || !strings.Contains(bodyTail, "line3") || !strings.Contains(bodyTail, "line4") || strings.Contains(bodyTail, "line1") {
		t.Fatalf("job_output tail: %q %v", outTail, err)
	}

	// wait with id omitted waits for any running job and lists all jobs
	if _, err := runToolFrom(t, ts, "bash", map[string]any{"command": "sleep 0.15; echo ANY_DONE", "background": true}); err != nil {
		t.Fatal(err)
	}
	waitAnyOut, err := runToolFrom(t, ts, "job_output", map[string]any{"wait": 5})
	if err != nil || !strings.Contains(waitAnyOut, "ANY_DONE") {
		t.Fatalf("job_output wait any: %q %v", waitAnyOut, err)
	}

	// Canceled ctx during job_output wait must return ctx.Err()
	out, _ = runToolFrom(t, ts, "bash", map[string]any{"command": "sleep 10", "background": true})
	var slowID int
	fmt.Sscanf(out, "started background job %d", &slowID)
	jobOutTool := findTool(ts, "job_output")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	rawArgs, _ := json.Marshal(map[string]any{"id": slowID, "wait": 10})
	if _, err := jobOutTool.Run(ctx, rawArgs); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected context.DeadlineExceeded from job_output wait, got %v", err)
	}
}

func TestBashSpillSavesFullOutput(t *testing.T) {
	// Generate ~1.2 MiB of output so RunCommand's 512 KiB head + 512 KiB tail buffer omits the middle.
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = `python -c "print('H'*600000 + 'MIDDLE_MARKER' + 'T'*600000)"`
	} else {
		cmd = `printf '%0.sH' $(seq 1 600); head -c 600000 /dev/zero | tr '\0' 'H'; printf 'MIDDLE_MARKER'; head -c 600000 /dev/zero | tr '\0' 'T'`
	}
	out, err := runTool(t, "bash", map[string]any{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, " bytes omitted] ...") {
		t.Fatalf("expected inline output to be clipped, len=%d", len(out))
	}
	const prefix = "[full output saved to "
	idx := strings.LastIndex(out, prefix)
	if idx < 0 {
		t.Fatalf("missing spill file notice in output tail: %q", out[max(0, len(out)-200):])
	}
	path := strings.TrimSuffix(out[idx+len(prefix):], "]")
	t.Cleanup(func() { os.Remove(path) })
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read spill file: %v", err)
	}
	if strings.Contains(string(saved), " bytes omitted] ...") || !strings.Contains(string(saved), "MIDDLE_MARKER") {
		t.Fatalf("spill file is truncated (len=%d)", len(saved))
	}
	if len(saved) < 1200000 {
		t.Fatalf("expected full spill >= 1200000 bytes, got %d", len(saved))
	}
}

func TestJobOutputPaginatesWithoutSkippingBytes(t *testing.T) {
	firstPage := strings.Repeat("a", jobOutputPageSize-1)
	secondPage := "€\n" + strings.Repeat("b", 1000)
	for _, mode := range []string{"incremental", "offset", "default"} {
		t.Run(mode, func(t *testing.T) {
			js := NewJobs()
			j := &job{id: 1, cmd: strings.Repeat("long command ", MaxOutput), started: time.Now(), done: make(chan struct{})}
			js.m[j.id] = j
			j.out.Write([]byte(firstPage + secondPage))
			ts := []*Tool{jobOutput(js)}

			// Tail and forward seeks are snapshots. They cannot consume unread earlier output.
			for _, args := range []map[string]any{{"id": 1, "tail": 1}, {"id": 1, "offset": len(firstPage)}} {
				if _, err := runToolFrom(t, ts, "job_output", args); err != nil {
					t.Fatal(err)
				}
			}

			args := map[string]any{"id": 1}
			switch mode {
			case "incremental":
				args["incremental"] = true
			case "offset":
				args["offset"] = 0
			}
			out, err := runToolFrom(t, ts, "job_output", args)
			header, body, _ := strings.Cut(out, "\n")
			if err != nil || body != firstPage || len(out) > MaxOutput ||
				!strings.Contains(header, fmt.Sprintf("next_offset=%d, has_more=true", len(firstPage))) {
				t.Fatalf("first page has header %q and %d bytes, error = %v", header, len(body), err)
			}

			if mode == "offset" {
				args["offset"] = len(firstPage)
			} else {
				args["incremental"] = true
			}
			out, err = runToolFrom(t, ts, "job_output", args)
			header, body, _ = strings.Cut(out, "\n")
			if err != nil || body != secondPage ||
				!strings.Contains(header, fmt.Sprintf("next_offset=%d, has_more=false", len(firstPage)+len(secondPage))) {
				t.Fatalf("second page has header %q and %d bytes, error = %v", header, len(body), err)
			}
			out, err = runToolFrom(t, ts, "job_output", map[string]any{"id": 1, "incremental": true})
			if err != nil || !strings.HasSuffix(out, "\n(no new output)") {
				t.Fatalf("end of output = %q, %v", out, err)
			}
		})
	}
}

func TestWebFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><html><head><title>Hello &amp; World</title><style>body{color:red}</style><script>alert(1)</script></head><body><h1>Heading</h1><p>First &lt;paragraph&gt; with <a href="/articles/post-1?a=1&amp;b=2">Post One</a> and <a href="https://example.org/ext">External</a> and <a href="#top">Jump</a> and <a href="javascript:void(0)">Ignore</a>.</p><ul><li>Item one</li><li>Item two</li></ul><pre>  code  indent</pre></body></html>`)
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
		case "/bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte{0x00, 0x01, 0x02, 0x03})
		case "/err":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "missing resource")
		}
	}))
	defer srv.Close()

	// HTML to text
	out, err := runTool(t, "web_fetch", map[string]any{"url": srv.URL + "/html"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Title: Hello & World") || !strings.Contains(out, "Heading") ||
		!strings.Contains(out, "First <paragraph> with Post One ("+srv.URL+"/articles/post-1?a=1&b=2) and External (https://example.org/ext) and Jump and Ignore.") ||
		!strings.Contains(out, "- Item one") ||
		!strings.Contains(out, "  code  indent") {
		t.Errorf("web_fetch html unexpected:\n%s", out)
	}
	if strings.Contains(out, "javascript:") || strings.Contains(out, "#top") {
		t.Errorf("web_fetch leaked non-http link:\n%s", out)
	}
	if strings.Contains(out, "alert(1)") || strings.Contains(out, "color:red") {
		t.Errorf("web_fetch leaked script/style:\n%s", out)
	}

	// raw=true preserves HTML
	rawOut, err := runTool(t, "web_fetch", map[string]any{"url": srv.URL + "/html", "raw": true})
	if err != nil || !strings.Contains(rawOut, "<h1>Heading</h1>") {
		t.Errorf("web_fetch raw: %q %v", rawOut, err)
	}

	// JSON untouched + max_chars truncation
	jsonOut, err := runTool(t, "web_fetch", map[string]any{"url": srv.URL + "/json"})
	if err != nil || !strings.Contains(jsonOut, `{"ok":true}`) {
		t.Errorf("web_fetch json: %q %v", jsonOut, err)
	}
	truncOut, err := runTool(t, "web_fetch", map[string]any{"url": srv.URL + "/html", "max_chars": 20})
	if err != nil || !strings.Contains(truncOut, "truncated;") {
		t.Errorf("web_fetch max_chars: %q %v", truncOut, err)
	}

	// HTTP error returns both error and response body
	errOut, err := runTool(t, "web_fetch", map[string]any{"url": srv.URL + "/err"})
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(errOut, "missing resource") {
		t.Errorf("web_fetch 404: out=%q err=%v", errOut, err)
	}

	// Reject binary media type and non-http scheme
	if _, err := runTool(t, "web_fetch", map[string]any{"url": srv.URL + "/bin"}); err == nil {
		t.Error("expected binary web_fetch to fail")
	}
	if _, err := runTool(t, "web_fetch", map[string]any{"url": "file:///etc/passwd"}); err == nil {
		t.Error("expected file:// web_fetch to fail")
	}
}

func TestTodoStore(t *testing.T) {
	store := NewTodoStore()
	var logged string
	tool := store.Tool(func(s string) { logged = s })
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"todos":[{"content":"a","status":"bogus"}]}`)); err == nil {
		t.Error("invalid status should fail")
	}
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"todos":[{"content":"  ","status":"pending"}]}`)); err == nil {
		t.Error("empty content should fail")
	}
	out, err := tool.Run(context.Background(), json.RawMessage(`{"todos":[{"content":"step 1","status":"completed"},{"content":"step 2","status":"in_progress"}]}`))
	if err != nil || out != "Plan updated." {
		t.Fatalf("todo_write: %q %v", out, err)
	}
	items := store.Items()
	if len(items) != 2 || items[0].Status != "completed" || items[1].Content != "step 2" {
		t.Fatalf("stored items = %+v", items)
	}
	if !strings.Contains(logged, "[x] step 1") || !strings.Contains(logged, "[~] step 2") {
		t.Errorf("logged = %q", logged)
	}
}

func TestEditFileExactCRLFAndDiffUpdates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.txt")
	orig := "line1 := \"hello\"\r\nline2 := a - b\r\nline3\r\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	var updates []string
	ctx := WithUpdate(context.Background(), func(line string) { updates = append(updates, line) })
	edit := findTool(Native(), "edit")
	raw, _ := json.Marshal(map[string]any{
		"path":       path,
		"old_string": "line1 := \"hello\"\nline2 := a - b",
		"new_string": "line1 := \"world\"\nline2 := a + b",
	})
	if _, err := edit.Run(ctx, raw); err != nil {
		t.Fatalf("CRLF edit_file failed: %v", err)
	}
	got, _ := os.ReadFile(path)
	want := "line1 := \"world\"\r\nline2 := a + b\r\nline3\r\n"
	if string(got) != want {
		t.Errorf("got %q, want %q", string(got), want)
	}
	joined := strings.Join(updates, "\n")
	if !strings.Contains(joined, "- line1") || !strings.Contains(joined, "+ line1 := \"world\"") {
		t.Errorf("expected compact diff updates, got %q", joined)
	}
}

func TestBashStreamsUpdates(t *testing.T) {
	var updates []string
	ctx := WithUpdate(context.Background(), func(line string) { updates = append(updates, line) })
	out, err := RunCommand(ctx, "echo first; echo second; echo third", "", 10*time.Second)
	if err != nil || !strings.Contains(out, "third") {
		t.Fatalf("RunCommand: %q %v", out, err)
	}
	if len(updates) < 3 || updates[0] != "first" || updates[2] != "third" {
		t.Errorf("unexpected streamed updates: %v", updates)
	}
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadFileImageAndWebFetchImage(t *testing.T) {
	pngBytes := makeTestPNG(t, 4, 3)
	imgPath := filepath.Join(t.TempDir(), "sample.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	native := Native()
	readTool, fetchTool := findTool(native, "read"), findTool(native, "web_fetch")

	var got []ImageAttachment
	ctx := WithImageCollector(context.Background(), func(img ImageAttachment) {
		got = append(got, img)
	})
	raw, _ := json.Marshal(map[string]any{"path": imgPath})
	out, err := readTool.Run(ctx, raw)
	if err != nil {
		t.Fatalf("read_file image failed: %v", err)
	}
	if !strings.Contains(out, "image/png") || !strings.Contains(out, "4x3") {
		t.Errorf("unexpected read_file image output: %q", out)
	}
	if len(got) != 1 || got[0].MIMEType != "image/png" || got[0].Label != imgPath || got[0].Data == "" {
		t.Fatalf("unexpected image attachment from read_file: %+v", got)
	}

	// web_fetch on an image URL should also attach the image.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}))
	defer srv.Close()
	got = nil
	fetchArgs, _ := json.Marshal(map[string]any{"url": srv.URL + "/pic.png"})
	fetchOut, err := fetchTool.Run(ctx, fetchArgs)
	if err != nil {
		t.Fatalf("web_fetch image failed: %v", err)
	}
	if !strings.Contains(fetchOut, "image/png") || !strings.Contains(fetchOut, "4x3") {
		t.Errorf("unexpected web_fetch image output: %q", fetchOut)
	}
	if len(got) != 1 || got[0].MIMEType != "image/png" || got[0].Data == "" {
		t.Fatalf("unexpected image attachment from web_fetch: %+v", got)
	}
}

func TestEditRecoveryLocations(t *testing.T) {
	const body = "private line\n  return value\nnext\n  return value\n"
	for _, tc := range []struct{ old, hint string }{
		{"return value", "[2 4]"}, {"    return value", "[2 4]"}, {"missing", "shorter distinctive fragment"},
	} {
		_, _, err := (editInput{Old: tc.old, New: "different"}).apply(body)
		if err == nil || !strings.Contains(err.Error(), tc.hint) || strings.Contains(err.Error(), "private line") {
			t.Errorf("old %q: %v", tc.old, err)
		}
	}
}

func TestJobsRunningWithPrefix(t *testing.T) {
	js := NewJobs()
	done := make(chan struct{})
	id := js.Start("agent child-1 scan", func(context.Context) (string, error) {
		<-done
		return "ok", nil
	})
	if got := js.RunningWithPrefix("agent child-1 "); got != id {
		t.Fatalf("RunningWithPrefix = %d, want %d", got, id)
	}
	if got := js.RunningWithPrefix("agent other "); got != 0 {
		t.Fatalf("unrelated prefix matched job %d", got)
	}
	close(done)
	js.workers.Wait()
	if got := js.RunningWithPrefix("agent child-1 "); got != 0 {
		t.Fatalf("finished job still reported running: %d", got)
	}
}

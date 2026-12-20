package lsp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/protect"
)

func TestClangd(t *testing.T) {
	if _, err := exec.LookPath("clangd"); err != nil {
		t.Skip("clangd unavailable")
	}
	root := t.TempDir()
	path := filepath.Join(root, "main.c")
	if err := os.WriteFile(path, []byte("int answer = 42;\nint main(){return answer;}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"definition", "references", "hover", "rename", "diagnostics"} {
		out, err := run((protect.Policy{Root: root}).Context(t.Context()), Query{Path: path, Action: action, Line: 2, Column: 20, NewName: "value"})
		if err != nil || out == "" || out == "null" || action == "rename" && !strings.Contains(out, "value") {
			t.Errorf("%s: %q %v", action, out, err)
		}
	}
}

package lsp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

type Query struct {
	Path, Action, Query string
	Line, Column        int
	NewName             string `json:"new_name"`
}

func Tool() *tools.Tool {
	return &tools.Tool{Name: "lsp", MainArgKey: "path", ReadOnly: true,
		Description: "Query an installed language server. Actions: definition, references, hover, diagnostics, symbols, rename. Rename returns a preview only; apply reviewed changes with native edits. Input positions are 1-based UTF-16, returned LSP positions are zero-based.",
		Params: tools.Object([]string{"action", "path"}, object{
			"action":   tools.Param("string", "Query action"),
			"path":     tools.Param("string", "Source file in workspace"),
			"line":     tools.Param("integer", "1-based line"),
			"column":   tools.Param("integer", "1-based UTF-16 column"),
			"query":    tools.Param("string", "Workspace symbol search"),
			"new_name": tools.Param("string", "Proposed symbol name"),
		}), Run: tools.Typed(run)}
}

func fileURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

var servers = map[string][]string{
	".go":  {"go", "gopls"},
	".ts":  {"typescript", "typescript-language-server", "--stdio"},
	".tsx": {"typescriptreact", "typescript-language-server", "--stdio"},
	".js":  {"javascript", "typescript-language-server", "--stdio"},
	".jsx": {"javascriptreact", "typescript-language-server", "--stdio"},
	".py":  {"python", "pyright-langserver", "--stdio"},
	".rs":  {"rust", "rust-analyzer"},
	".c":   {"c", "clangd"}, ".cpp": {"cpp", "clangd"}, ".h": {"cpp", "clangd"},
}

func run(ctx context.Context, q Query) (string, error) {
	switch q.Action {
	case "diagnostics", "symbols":
	case "definition", "references", "hover", "rename":
		if q.Line < 1 || q.Column < 1 {
			return "", errors.New("provide 1-based line and column")
		}
		if q.Action == "rename" && q.NewName == "" {
			return "", errors.New("provide new_name")
		}
	default:
		return "", errors.New("unsupported LSP action")
	}
	spec := servers[filepath.Ext(q.Path)]
	if spec == nil {
		return "", errors.New("unsupported source extension")
	}
	path, err := filepath.Abs(q.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return "", errors.New("expected regular source file up to 4 MiB")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", errors.New("source must be UTF-8")
	}
	policy := protect.From(ctx)
	if policy.Root == "" {
		policy.Root, _ = os.Getwd()
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, spec[1], spec[2:]...)
	if cmd.Err != nil {
		return "", fmt.Errorf("install %s on PATH: %w", spec[1], cmd.Err)
	}
	cmd.Dir = policy.Root
	if err = policy.Wrap(cmd); err != nil {
		return "", err
	}
	tools.SetProcessGroup(cmd)
	cmd.Cancel = func() error { tools.KillProcessGroup(cmd); return nil }
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = cmd.Start(); err != nil {
		return "", err
	}
	defer func() { stdin.Close(); tools.KillProcessGroup(cmd); _ = cmd.Wait() }()
	c := client{in: bufio.NewReader(stdout), out: stdin, uri: fileURI(path)}
	result, err := c.query(fileURI(policy.Root), spec[0], string(data), q)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", spec[1], err)
	}
	return string(result), nil
}

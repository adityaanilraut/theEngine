package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func indexFixture(t testing.TB, files map[string]string) context.Context {
	t.Helper()
	root := t.TempDir()
	for path, src := range files {
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return (protect.Policy{Root: root}).Context(t.Context())
}

func TestContextRanksDefinitionsTestsAndCallers(t *testing.T) {
	files := map[string]string{
		"billing/rules.go": `package billing
type Ledger struct{}
func (l *Ledger) ApplyDiscount() {}
`,
		"billing/rules_test.go": "package billing\nfunc TestBoundary() {}",
		"qa/check_test.go":      "package qa\nfunc TestCheckout() { ledger.ApplyDiscount() }",
		"cli/run.go":            "package cli\nfunc Run() { ledger.ApplyDiscount() }",
		"web/page.go":           "package web\nimport b \"example.org/shop/billing\"\nvar _ b.Ledger",
		"apply_discount.go":     "package main\n// func ApplyDiscount()\nconst example = \"ApplyDiscount\"",
		"early.go":              "package main\nfunc UnrelatedMethod() {}",
	}
	for i := range 100 {
		files[fmt.Sprintf("file%03d.go", i)] = "package main"
	}
	ctx := indexFixture(t, files)
	for _, task := range []string{"fix Ledger.ApplyDiscount", "fix apply discount", "fix ApplyDiscount\n\n<file path=\"early.go\">UnrelatedMethod</file>"} {
		hint := filepath.ToSlash(projectContext(ctx, task, nil, false, false))
		lines := strings.Split(strings.TrimSpace(hint), "\n")
		if len(lines) != 82 || lines[1] != "billing/rules.go" ||
			!slices.Contains(lines[2:4], "billing/rules_test.go") || !slices.Contains(lines[2:4], "qa/check_test.go") ||
			lines[4] != "cli/run.go" || lines[5] != "web/page.go" || !strings.HasPrefix(lines[81], "Partial list.") {
			t.Errorf("unexpected ranking for %q:\n%s", task, hint)
		}
		if strings.Contains(hint, "ApplyDiscount") {
			t.Error("source leaked into paths-only overview")
		}
	}
}

func TestIndexCommonLanguages(t *testing.T) {
	for _, tc := range []struct{ impl, src, test, caller, call, importer, imp, task string }{
		{"rules.ts", "export async function computeTax() {}", "rules.spec.ts", "run.tsx", "return computeTax();", "form.ts", "import * as helpers from './rules'", "computeTax"},
		{"rules.js", "export const computeTax = () => {}", "rules.test.js", "run.jsx", "return computeTax();", "form.js", "const h = require('./rules')", "computeTax"},
		{"rules.py", "async def compute_tax(): pass", "test_rules.py", "run.py", "return compute_tax()", "form.py", "from shop.rules import other", "compute tax"},
		{"rules.rs", "pub fn compute_tax() {}", "rules_test.rs", "run.rs", "compute_tax();", "form.rs", "use crate::rules::other;", "compute_tax"},
	} {
		t.Run(tc.impl, func(t *testing.T) {
			ctx := indexFixture(t, map[string]string{
				tc.impl: tc.src, tc.test: "", tc.caller: tc.call, tc.importer: tc.imp, "README.md": "",
			})
			paths := tools.ProjectFiles(ctx, 100)
			prioritizeSymbols(ctx, paths, tc.task)
			if !slices.Equal(paths, []string{tc.impl, tc.test, tc.caller, tc.importer, "README.md"}) {
				t.Errorf("unexpected order %v", paths)
			}
		})
	}
}

func TestIndexRespectsRootAndExclusions(t *testing.T) {
	const src = "package store\nfunc CalculateTotal() {}"
	ctx := indexFixture(t, map[string]string{
		"src/source.go": src, ".theengineignore": "private/", "private/data.go": src,
		"src/.gitignore": "internal.go", "src/internal.go": src, ".env.go": src, ".aws/key.go": src,
		"node_modules/bad.ts": "export const CalculateTotal = 1", "blob.go": "\x00" + src,
		"huge.go": src + strings.Repeat(" ", indexFileBytes),
	})
	other := indexFixture(t, map[string]string{"src/source.go": "package store\nfunc Different() {}"})
	path := filepath.Join("src", "source.go")
	if err := os.Symlink(filepath.Join(protect.From(other).Root, path), filepath.Join(protect.From(ctx).Root, "escape.go")); err != nil {
		t.Logf("symlink unavailable: %v", err)
	}
	for _, tc := range []struct {
		ctx  context.Context
		name string
	}{{ctx, "calculatetotal"}, {other, "different"}, {ctx, "calculatetotal"}} {
		idx := indexSources(tc.ctx, tools.ProjectFiles(tc.ctx, 100))
		if len(idx) != 1 || idx[path] == nil || !slices.Equal(idx[path].definitions, []string{tc.name}) {
			t.Fatalf("unexpected index %v for %s", idx, tc.name)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got := indexSources(canceled, []string{path}); len(got) != 0 {
		t.Fatal("indexed files after cancellation")
	}
}

func TestIndexStableSmallOverviewAndByteLimit(t *testing.T) {
	ctx := indexFixture(t, map[string]string{"a.go": "package main", "b.go": "package main\nfunc Reprice() {}"})
	a := projectContext(ctx, "Reprice", nil, true, true)
	b := projectContext(ctx, "a.go", nil, true, true)
	if a != b || !strings.HasSuffix(a, "a.go\nb.go\n") {
		t.Fatal("small project listing changed with task")
	}
	files := make(map[string]string)
	for i := range 75 {
		files[fmt.Sprintf("%03d-%s.go", i, strings.Repeat("x", 60))] = "package main"
	}
	files["zz.go"] = "package main\nfunc Reprice() {}"
	ctx = indexFixture(t, files)
	hint := projectContext(ctx, "Reprice", nil, true, true)
	if len(hint) > 4096 || !strings.Contains(hint, "instructions)\nzz.go\n") || !strings.Contains(hint, "Partial list.") {
		t.Fatalf("unexpected %d byte hint %q", len(hint), hint)
	}
}

func TestIndexExplicitPathAndEdits(t *testing.T) {
	ctx := indexFixture(t, map[string]string{
		"api.go": "package library\nfunc ReadBook() {}", "runner.go": "package library\nfunc run() { ReadBook() }",
		"a.go": "package library", "notes.md": "",
	})
	paths := tools.ProjectFiles(ctx, 100)
	prioritizeSymbols(ctx, paths, "edit api.go")
	if paths[0] != "api.go" || paths[1] != "runner.go" {
		t.Fatalf("missing explicit file or its caller: %v", paths)
	}
	prioritizeSymbols(ctx, paths, "update notes.md about ReadBook")
	if paths[0] != "notes.md" || paths[1] != "api.go" {
		t.Fatalf("explicit non-source file lost priority: %v", paths)
	}
	if err := os.WriteFile(filepath.Join(protect.From(ctx).Root, "api.go"), []byte("package library\nfunc ReadPage() {}"), 0600); err != nil {
		t.Fatal(err)
	}
	idx := indexSources(ctx, paths)
	if !slices.Equal(idx["api.go"].definitions, []string{"readpage"}) {
		t.Error("stale declaration after edit")
	}
}

func TestIndexTotalBytes(t *testing.T) {
	files := make(map[string]string)
	for i := range indexBytes/indexFileBytes + 1 {
		files[fmt.Sprintf("%02d.go", i)] = fmt.Sprintf("%-*s", indexFileBytes, "package shop")
	}
	ctx := indexFixture(t, files)
	if got := len(indexSources(ctx, tools.ProjectFiles(ctx, 100))); got != indexBytes/indexFileBytes {
		t.Errorf("indexed %d full size files", got)
	}
}

func BenchmarkContextSymbolRanking(b *testing.B) {
	files := make(map[string]string)
	for i := range 250 {
		var src strings.Builder
		src.WriteString("package service\n")
		for n := range 50 {
			fmt.Fprintf(&src, "func handle%d(c Client) { c.Send() }\n", i*50+n)
		}
		files[fmt.Sprintf("pkg%d/f%d.go", i/20, i)] = src.String()
	}
	files["service/rules.go"] = "package service\nfunc ApplyDiscount() {}"
	ctx := indexFixture(b, files)
	paths := tools.ProjectFiles(ctx, 12000)
	b.ReportAllocs()
	for b.Loop() {
		ranked := rankFiles(paths, "fix ApplyDiscount", nil, nil)
		prioritizeSymbols(ctx, ranked, "fix ApplyDiscount")
		if filepath.ToSlash(ranked[0]) != "service/rules.go" {
			b.Fatal("missing definition")
		}
	}
}

package app

import (
	"cmp"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

const (
	indexFiles     = 512
	indexBytes     = 2 << 20
	indexFileBytes = 64 << 10
)

type fileSymbols struct {
	definitions []string
	references  map[string]bool
	imports     []string
}

// Build only for this overview. Reuse neither source nor stale symbols across
// turns, ignore-rule changes or worktrees. Paths come exclusively from ProjectFiles,
// in relevance order so a partial scan starts with the most likely files.
func indexSources(ctx context.Context, files []string) map[string]*fileSymbols {
	if ctx.Err() != nil {
		return nil
	}
	root, err := os.OpenRoot(cmp.Or(protect.From(ctx).Root, "."))
	if err != nil {
		return nil
	}
	defer root.Close()
	index := make(map[string]*fileSymbols)
	buf := make([]byte, indexFileBytes)
	remaining, attempts := indexBytes, 0
	for _, path := range files {
		if ctx.Err() != nil || remaining == 0 || attempts == indexFiles {
			break
		}
		ext := filepath.Ext(path)
		switch ext {
		case ".go", ".py", ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".rs":
		default:
			continue
		}
		attempts++
		info, err := root.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > int64(min(remaining, len(buf))) {
			continue
		}
		if info.Size() == 0 {
			// Empty test scaffolds can still be paired by filename.
			index[path] = &fileSymbols{}
			continue
		}
		f, err := root.Open(path)
		if err != nil {
			continue
		}
		src := buf[:info.Size()]
		n, err := io.ReadFull(f, src)
		f.Close()
		remaining -= n
		if err != nil || ctx.Err() != nil || tools.IsBinary(src) || !utf8.Valid(src) {
			continue
		}
		s := &fileSymbols{references: make(map[string]bool)}
		if ext == ".go" {
			s.goSymbols(src)
		} else {
			s.textSymbols(string(src))
		}
		index[path] = s
	}
	return index
}

func symbolKey(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, "_", ""))
}

func (s *fileSymbols) define(name string) {
	if len(s.definitions) < 128 && len(name) >= 3 && len(name) <= 128 {
		s.definitions = append(s.definitions, symbolKey(name))
	}
}

func (s *fileSymbols) reference(name string) {
	if len(s.references) < 512 && len(name) >= 3 && len(name) <= 128 {
		s.references[symbolKey(name)] = true
	}
}

func (s *fileSymbols) goSymbols(src []byte) {
	// The partial AST is still useful while the user is editing a file.
	file, _ := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if file == nil {
		return
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			s.define(d.Name.Name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch x := spec.(type) {
				case *ast.TypeSpec:
					s.define(x.Name.Name)
				case *ast.ValueSpec:
					for _, name := range x.Names {
						s.define(name.Name)
					}
				case *ast.ImportSpec:
					if path, err := strconv.Unquote(x.Path.Value); err == nil && len(s.imports) < 64 {
						s.imports = append(s.imports, path)
					}
				}
			}
		}
	}
	for node := range ast.Preorder(file) {
		if id, ok := node.(*ast.Ident); ok {
			s.reference(id.Name)
		}
	}
}

// For Python, JS/TS and Rust, recognize common declarations and imports
// without running project tooling or loading language servers.
var (
	sourceDecl   = regexp.MustCompile(`^(?:(?:export|default|declare|async|abstract|pub(?:\(crate\))?|unsafe)\s+)*(?:class|def|function|interface|type|enum|const|let|var|fn|struct|trait|mod)\s+([\pL_$][\pL\pN_$]*)`)
	sourceImport = regexp.MustCompile(`(?:\bfrom\s+|^import\s+["']|\brequire\(\s*|^use\s+)["']?([\w./:-]+)`)
)

func (s *fileSymbols) textSymbols(src string) {
	for line := range strings.SplitSeq(src, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "*") {
			continue
		}
		if match := sourceDecl.FindStringSubmatch(line); match != nil {
			s.define(match[1])
		}
		if len(s.imports) < 64 {
			if match := sourceImport.FindStringSubmatch(line); match != nil {
				s.imports = append(s.imports, match[1])
			} else if rest, ok := strings.CutPrefix(line, "import "); ok {
				module, _, _ := strings.Cut(rest, " ")
				s.imports = append(s.imports, module)
			}
		}
		for name := range strings.FieldsFuncSeq(line, splitIdentifier) {
			s.reference(name)
		}
	}
}

func splitIdentifier(r rune) bool {
	return r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// Match identifiers verbatim as well as short phrases like "parse invoice"
// for parse_invoice or ParseInvoice.
func taskSymbols(input string) map[string]bool {
	words := strings.FieldsFunc(input, splitIdentifier)
	keys := make(map[string]bool)
	for i, word := range words {
		key := symbolKey(word)
		if !usefulTerm(key) {
			continue
		}
		keys[key] = true
		for _, next := range words[i+1 : min(i+3, len(words))] {
			key += symbolKey(next)
			keys[key] = true
		}
	}
	return keys
}

// Preserve the path ranking within each group. Only boost references when
// there is a matching declaration, so ordinary prose won't select every use
// of common identifiers such as "error" or "string".
func prioritizeSymbols(ctx context.Context, paths []string, input string) {
	const (
		importer = iota + 1
		reference
		relatedTest
		definition
		explicit
	)
	query := taskSymbols(input)
	if len(query) == 0 || ctx.Err() != nil {
		return
	}
	index := indexSources(ctx, paths)
	if len(index) == 0 || ctx.Err() == context.Canceled {
		return
	}
	scores := make(map[string]int)
	targets := make(map[string]bool)
	modules := make(map[string]bool)
	companions := make(map[string]bool)
	input = strings.ToLower(filepath.ToSlash(input))
	for _, path := range paths {
		if strings.Contains(input, strings.ToLower(filepath.Base(path))) {
			scores[path] = explicit
		}
	}
	for path, file := range index {
		for _, name := range file.definitions {
			if query[name] || scores[path] == explicit {
				scores[path] = max(scores[path], definition)
				targets[name] = true
			}
		}
		if scores[path] != 0 {
			stem, _ := testStem(path)
			companions[stem+filepath.Ext(path)] = true
			if filepath.Ext(path) == ".go" {
				modules["go:"+filepath.Base(filepath.Dir(path))] = true
			} else {
				modules[filepath.Base(stem)] = true
			}
		}
	}
	if len(companions) == 0 {
		return
	}
	for path, file := range index {
		if scores[path] != 0 {
			continue
		}
		stem, test := testStem(path)
		switch {
		case companions[stem+filepath.Ext(path)]:
			scores[path] = relatedTest
		case file.mentions(targets, test):
			scores[path] = reference
			if test {
				scores[path] = relatedTest
			}
		case file.importsModule(filepath.Ext(path), modules):
			scores[path] = importer
		}
	}
	slices.SortStableFunc(paths, func(a, b string) int { return cmp.Compare(scores[b], scores[a]) })
}

func (s *fileSymbols) mentions(targets map[string]bool, test bool) bool {
	for name := range s.references {
		if targets[name] || test && targets[strings.TrimPrefix(name, "test")] {
			return true
		}
	}
	return false
}

// Use the final package or module name as a weak signal. This is deliberately
// approximate: resolving module graphs would require project configuration.
func (s *fileSymbols) importsModule(ext string, modules map[string]bool) bool {
	for _, imp := range s.imports {
		key := filepath.Base(imp)
		switch ext {
		case ".go":
			key = "go:" + key
		case ".py":
			key = filepath.Base(strings.ReplaceAll(imp, ".", "/"))
		case ".rs":
			key, _, _ = strings.Cut(strings.TrimPrefix(imp, "crate::"), "::")
		default:
			key = strings.TrimSuffix(key, filepath.Ext(key))
		}
		if modules[key] {
			return true
		}
	}
	return false
}

func testStem(path string) (string, bool) {
	dir, base := filepath.Split(path)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	stem := strings.TrimPrefix(name, "test_")
	for _, suffix := range []string{"_test", ".test", ".spec"} {
		stem = strings.TrimSuffix(stem, suffix)
	}
	return dir + stem, stem != name
}

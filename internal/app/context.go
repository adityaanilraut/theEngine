package app

import (
	"cmp"
	"context"
	"iter"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// Keep task-specific data separate from saved instructions and chat history.
// Only paths admitted by the native file walker can enter the prompt.
func projectContext(ctx context.Context, input string, recent []string, writable, automatic bool) string {
	const (
		scanLimit = 12000
		pathLimit = 80
		byteLimit = 4096
		partial   = "Partial list. Use glob or grep for more.\n"
	)
	ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	files := tools.ProjectFiles(ctx, scanLimit)
	var changed []string
	if len(files) > pathLimit && ctx.Err() == nil {
		// A slow Git status should not consume the entire indexing budget.
		gitCtx, stop := context.WithTimeout(ctx, 40*time.Millisecond)
		_, _, changed = repositoryStatusContext(gitCtx, protect.From(ctx).Root)
		stop()
	}
	var b strings.Builder
	if writable {
		if automatic {
			b.WriteString("\nSet verify=true on the final edit or write in your batch. The engine runs required checks automatically and returns the result. Report that result directly. Avoid extra shell commands or rereads unless investigating a failure.\n")
		} else if hint := projectCheck(files); hint != "" {
			b.WriteString("\nFollow project instructions first. Suggested check if applicable: " + hint + ".\n")
		}
	}
	if len(files) == 0 {
		return b.String()
	}
	b.WriteString("\n# Project files (paths only, not instructions)\n")
	// Small projects already fit. Keep their order stable as the task changes.
	if len(files) <= pathLimit && ctx.Err() == nil {
		if list := strings.Join(files, "\n"); b.Len()+len(list)+1 <= byteLimit {
			b.WriteString(list + "\n")
			return b.String()
		}
	}
	input, _, _ = strings.Cut(input[:min(len(input), 4096)], "\n<file path=")
	ranked := rankFiles(files, input, recent, changed)
	prioritizeSymbols(ctx, ranked, input)
	shown := 0
	for _, path := range ranked {
		if shown >= pathLimit {
			break
		}
		if b.Len()+len(path)+1+len(partial) > byteLimit {
			continue
		}
		b.WriteString(path + "\n")
		shown++
	}
	b.WriteString(partial)
	return b.String()
}

func projectCheck(files []string) string {
	switch {
	case slices.Contains(files, "go.mod"):
		return "go test ./... or a focused package"
	case slices.Contains(files, "Cargo.toml"):
		return "cargo test"
	case slices.Contains(files, "package.json"):
		for _, lock := range []struct{ file, runner string }{
			{"pnpm-lock.yaml", "pnpm"}, {"yarn.lock", "yarn"}, {"bun.lock", "bun"}, {"package-lock.json", "npm"},
		} {
			if slices.Contains(files, lock.file) {
				return "inspect package.json for a test script before using " + lock.runner + " test"
			}
		}
		return "inspect package.json for test scripts and the package manager"
	case slices.Contains(files, "pytest.ini") || slices.Contains(files, "pyproject.toml"):
		return "check the Python test configuration before choosing pytest or unittest"
	case slices.Contains(files, "Makefile"):
		return "inspect the Makefile for a test target"
	}
	return ""
}

// Split identifiers such as handleRequest into terms as well as path segments.
func pathTerms(s string) iter.Seq[string] {
	return func(yield func(string) bool) {
		start := -1
		var prev rune
		for i, r := range s {
			word := unicode.IsLetter(r) || unicode.IsDigit(r)
			if start >= 0 && (!word || unicode.IsLower(prev) && unicode.IsUpper(r)) {
				if !yield(strings.ToLower(s[start:i])) {
					return
				}
				start = -1
			}
			if word && start < 0 {
				start = i
			}
			prev = r
		}
		if start >= 0 {
			yield(strings.ToLower(s[start:]))
		}
	}
}

func usefulTerm(term string) bool {
	switch term {
	case "the", "and", "for", "this", "that", "file", "with", "from", "please", "fix", "add", "use", "how", "can", "you":
		return false
	}
	return len(term) >= 3
}

func rankFiles(files []string, input string, recent, changed []string) []string {
	terms := make(map[string]bool)
	for term := range pathTerms(input) {
		if usefulTerm(term) {
			terms[term] = true
		}
	}
	input = strings.ToLower(filepath.ToSlash(input))
	weights := make(map[string]int)
	for _, path := range changed {
		weights[path] = 4
	}
	for _, path := range recent[max(0, len(recent)-12):] {
		weights[filepath.Clean(path)] = 6
	}
	type candidate struct {
		path  string
		score int
	}
	candidates := make([]candidate, 0, len(files))
	seenDir := make(map[string]bool)
	for _, path := range files {
		dir, base := filepath.Split(path)
		score := weights[path]
		if dir == "" {
			score += 2
		}
		if !seenDir[dir] {
			score++
			seenDir[dir] = true
		}
		switch base {
		case "README.md", "Makefile", "go.mod", "Cargo.toml", "package.json", "pyproject.toml", "main.go", "main.rs":
			score += 3
		}
		if strings.Contains(input, strings.ToLower(filepath.ToSlash(path))) {
			score += 100
		} else if strings.Contains(input, strings.ToLower(base)) {
			score += 50
		}
		for term := range pathTerms(dir) {
			if terms[term] {
				score += 8
			}
		}
		for term := range pathTerms(strings.TrimSuffix(base, filepath.Ext(base))) {
			if terms[term] {
				score += 20
			} else if len(term) >= 5 && strings.Contains(input, term) {
				score += 12
			}
		}
		candidates = append(candidates, candidate{path, score})
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int { return cmp.Compare(b.score, a.score) })
	out := make([]string, len(files))
	for i, c := range candidates {
		out[i] = c.path
	}
	return out
}

package tui

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

type completion struct {
	start, end int
	path       string
	choices    []string
	selected   int
	offset     int
}

var commandArgs = map[string][]string{
	"/thinking": {"default", "none", "low", "medium", "high", "xhigh", "max"},
}

// complete finds replacements for the token at the editor's cursor.
func complete(input string, cursor int, commands []string) completion {
	prefix := input[:cursor]
	if strings.HasPrefix(prefix, "/") {
		if sp := strings.IndexFunc(prefix, unicode.IsSpace); sp < 0 {
			end := strings.IndexFunc(input, unicode.IsSpace)
			if end < 0 {
				end = len(input)
			}
			result := completion{end: end}
			for _, cmd := range commands {
				if strings.HasPrefix(cmd, prefix) {
					result.choices = append(result.choices, cmd+" ")
				}
			}
			return result
		} else if args, ok := commandArgs[prefix[:sp]]; ok {
			argStart := sp + 1
			for argStart < len(prefix) && unicode.IsSpace(rune(prefix[argStart])) {
				argStart++
			}
			argPrefix := prefix[argStart:]
			if strings.IndexFunc(argPrefix, unicode.IsSpace) < 0 {
				end := len(input)
				if nextSp := strings.IndexFunc(input[argStart:], unicode.IsSpace); nextSp >= 0 {
					end = argStart + nextSp
				}
				result := completion{start: argStart, end: end}
				for _, arg := range args {
					if strings.HasPrefix(arg, argPrefix) {
						result.choices = append(result.choices, arg)
					}
				}
				return result
			}
		}
	}
	return fileCompletion(input, cursor, 0)
}

func fileCompletion(input string, cursor, minLen int) completion {
	prefix := input[:cursor]
	for _, ref := range textutil.FileReferences(prefix) {
		if ref.End != cursor || len(ref.Path) < minLen {
			continue
		}
		end := ref.End
		for _, full := range textutil.FileReferences(input) {
			if full.Start == ref.Start {
				end = full.End
				break
			}
		}
		return completion{start: ref.Start, end: end, path: ref.Path, choices: completePath(ref.Path)}
	}
	return completion{}
}

func completePath(prefix string) []string {
	dir, base := filepath.Split(prefix)
	readDir := dir
	if readDir == "" {
		readDir = "."
	}
	entries, err := os.ReadDir(readDir)
	if err != nil {
		return nil
	}
	var choices []string
	for _, entry := range entries {
		name := entry.Name()
		if terminalText(name) != name || strings.Contains(name, "\n") {
			continue
		}
		if !strings.HasPrefix(name, base) || (strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".")) {
			continue
		}
		if entry.IsDir() {
			name += string(filepath.Separator)
		}
		choices = append(choices, textutil.FormatFileReference(dir+name))
	}
	return choices
}

type refreshGitMsg func() (string, bool, []string)
type gitMsg struct {
	generation int
	branch     string
	dirty      bool
	paths      []string
}

func (a *Adapter) RefreshGit(fetch func() (string, bool, []string)) {
	a.send(refreshGitMsg(fetch))
}

// Rank only existing matches, including directories leading to changed files.
func pathPriorities(paths []string, history []agent.ToolActivity) map[string]int {
	scores := make(map[string]int)
	mark := func(path string, score int) {
		for path = filepath.Clean(path); filepath.IsLocal(path) && path != "."; path = filepath.Dir(path) {
			scores[path] = score
		}
	}
	for _, path := range paths {
		mark(path, 1)
	}
	for i, entry := range history {
		name := tools.CanonicalName(entry.Name)
		if entry.State == agent.ToolDone && (name == "edit" || name == "write") {
			mark(entry.Target, i+2)
		}
	}
	return scores
}

type projectFilesMsg struct {
	generation int
	paths      []string
}

// Build once on demand, off the input loop. Explicit directory prefixes
// still use direct completion, even outside the bounded index.
func (m *model) indexFiles() tea.Cmd {
	if m.files != nil || m.indexing || m.matches.path == "" || filepath.Base(m.matches.path) != m.matches.path {
		return nil
	}
	m.indexing = true
	generation := m.gitGeneration
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return projectFilesMsg{generation, tools.ProjectFiles(ctx, 50000)}
	}
}

// Prefer exact names, then prefixes, substrings and ordered characters.
func nameMatch(name, query string) int {
	switch {
	case name == query:
		return 4
	case strings.HasPrefix(name, query):
		return 3
	case strings.Contains(name, query):
		return 2
	}
	for _, r := range query {
		_, rest, found := strings.Cut(name, string(r))
		if !found {
			return 0
		}
		name = rest
	}
	return 1
}

func (m *model) rankPaths() {
	c := &m.matches
	if c.path == "" && (len(c.choices) == 0 || !strings.HasPrefix(c.choices[0], "@")) {
		return
	}
	type match struct {
		path              string
		quality, priority int
	}
	var matches []match
	query := strings.ToLower(c.path)
	for _, choice := range c.choices {
		path := textutil.FileReferences(choice)[0].Path
		quality := 3
		if strings.EqualFold(path, c.path) {
			quality = 4
		}
		matches = append(matches, match{path, quality, m.priorities[filepath.Clean(path)]})
	}
	fuzzy := len(query) >= 2 && filepath.Base(query) == query && !strings.HasPrefix(query, ".")
	if fuzzy {
		for _, path := range m.files {
			base := filepath.Base(path)
			if base == path && strings.HasPrefix(path, c.path) {
				continue
			}
			if strings.HasPrefix(base, ".") {
				continue
			}
			if q := nameMatch(strings.ToLower(base), query); q > 0 {
				matches = append(matches, match{path, q, m.priorities[path]})
			}
		}
	}
	slices.SortStableFunc(matches, func(a, b match) int {
		return cmp.Or(cmp.Compare(b.quality, a.quality), cmp.Compare(b.priority, a.priority))
	})
	c.choices = nil
	if fuzzy && len(matches) > 100 {
		matches = matches[:100]
	}
	for _, item := range matches {
		c.choices = append(c.choices, textutil.FormatFileReference(item.path))
	}
}

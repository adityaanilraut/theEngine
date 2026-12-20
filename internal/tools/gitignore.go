package tools

import (
	"bufio"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type gitignoreRule struct {
	base     string // slash-separated dir relative to walk root ("" for root, or "../" prefix encoded via ancestor)
	ancestor string // if non-empty, relative path from ancestor .gitignore dir to walk root (slash-separated)
	re       *regexp.Regexp
	negate   bool
	dirOnly  bool
	anchored bool
}

type gitignoreMatcher struct {
	rules      []gitignoreRule
	loadedDirs map[string]bool
}

func newGitignoreMatcher(root string) *gitignoreMatcher {
	m := &gitignoreMatcher{loadedDirs: map[string]bool{}}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return m
	}
	if fi, err := os.Stat(absRoot); err == nil && !fi.IsDir() {
		absRoot = filepath.Dir(absRoot)
	}
	// Only load ancestor .gitignore files when walk root is inside a git repository
	// (strictly below the directory containing .git).
	var ancestors []string
	foundGit := false
	cur := absRoot
	if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
		// Walk root itself is the git repo root; loadDir will load its .gitignore.
		return m
	}
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		ancestors = append(ancestors, parent)
		if _, err := os.Stat(filepath.Join(parent, ".git")); err == nil {
			foundGit = true
			break
		}
		cur = parent
	}
	if !foundGit {
		return m
	}
	// Load from git root down to immediate parent of absRoot.
	for _, anc := range slices.Backward(ancestors) {
		relToRoot, err := filepath.Rel(anc, absRoot)
		if err != nil {
			continue
		}
		m.loadFile(filepath.Join(anc, ".gitignore"), "", filepath.ToSlash(relToRoot))
	}
	return m
}

// loadDir loads <dir>/.gitignore if present and not already loaded.
// relDir is slash-separated relative to the walk root ("" for root).
func (m *gitignoreMatcher) loadDir(dir, relDir string) {
	if m.loadedDirs[relDir] {
		return
	}
	m.loadedDirs[relDir] = true
	m.loadFile(filepath.Join(dir, ".gitignore"), relDir, "")
}

func (m *gitignoreMatcher) loadFile(filePath, base, ancestor string) {
	if info, err := os.Lstat(filePath); err != nil || !info.Mode().IsRegular() {
		return
	}
	f, err := os.Open(filePath)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if r, ok := parseGitignoreLine(line, base, ancestor); ok {
			m.rules = append(m.rules, r)
		}
	}
}

func parseGitignoreLine(line, base, ancestor string) (gitignoreRule, bool) {
	line = trimTrailingUnescapedSpaces(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return gitignoreRule{}, false
	}
	r := gitignoreRule{base: base, ancestor: ancestor}
	if strings.HasPrefix(line, "!") {
		r.negate = true
		line = line[1:]
	} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
		line = line[1:]
	}
	if line == "" {
		return gitignoreRule{}, false
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly = true
		line = strings.TrimRight(line, "/")
		if line == "" {
			return gitignoreRule{}, false
		}
	}
	if strings.HasPrefix(line, "/") {
		r.anchored = true
		line = strings.TrimLeft(line, "/")
	} else if strings.Contains(line, "/") {
		r.anchored = true
	}
	if line == "" {
		return gitignoreRule{}, false
	}
	re, err := globRegexp(line)
	if err != nil {
		return gitignoreRule{}, false
	}
	r.re = re
	return r, true
}

func trimTrailingUnescapedSpaces(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		bs := 0
		for i := end - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			return s[:end-2] + " "
		}
		end--
	}
	return s[:end]
}

// ignored reports whether relPath (slash-separated, relative to walk root) is
// ignored by any loaded .gitignore rule.
func (m *gitignoreMatcher) ignored(relPath string, isDir bool) bool {
	if len(m.rules) == 0 {
		return false
	}
	ignored := false
	for _, r := range m.rules {
		if r.dirOnly && !isDir {
			continue
		}
		sub := relPath
		if r.ancestor != "" {
			sub = r.ancestor + "/" + relPath
		} else if r.base != "" {
			if !strings.HasPrefix(relPath, r.base+"/") {
				continue
			}
			sub = relPath[len(r.base)+1:]
		}
		var matched bool
		if r.anchored {
			matched = r.re.MatchString(sub)
		} else {
			matched = r.re.MatchString(path.Base(sub))
		}
		if matched {
			ignored = !r.negate
		}
	}
	return ignored
}

// Engine exclusions apply even when a search bypasses Git ignores.
func ignorePaths(root string) func(string, bool) bool {
	if root == "" {
		root, _ = os.Getwd()
	}
	m := new(gitignoreMatcher)
	m.loadFile(filepath.Join(root, ".theengineignore"), "", "")
	return func(path string, dir bool) bool {
		if len(m.rules) == 0 {
			return false
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return true
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return true
		}
		for rel != "." && filepath.IsLocal(rel) {
			if m.ignored(filepath.ToSlash(rel), dir) {
				return true
			}
			rel, dir = filepath.Dir(rel), true
		}
		return false
	}
}

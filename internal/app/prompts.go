package app

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

// PromptTemplate represents a reusable markdown prompt loaded from disk.
type PromptTemplate struct {
	Name        string
	Description string
	Body        string
}

func promptDirs() []string {
	return []string{
		filepath.Join(".theengine", "prompts"),
		filepath.Join(config.HomeDir(), "prompts"),
	}
}

// loadPromptTemplates scans each directory for *.md files. Earlier directories
// take precedence when names collide.
func loadPromptTemplates(dirs ...string) []PromptTemplate {
	seen := map[string]bool{}
	var out []PromptTemplate
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".md")
			if name == "" || seen[name] {
				continue
			}
			p := filepath.Join(dir, e.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			meta, body := textutil.Frontmatter(string(data))
			body = strings.TrimSpace(body)
			if body == "" {
				continue
			}
			seen[name] = true
			out = append(out, PromptTemplate{
				Name:        name,
				Description: meta["description"],
				Body:        body,
			})
		}
	}
	slices.SortFunc(out, func(a, b PromptTemplate) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// expandTemplate substitutes $ARGUMENTS, $@, and $1..$9 in body. If none of
// those placeholders appear and rawArgs is non-empty, rawArgs is appended.
func expandTemplate(body, rawArgs string) string {
	hasPlaceholder := strings.Contains(body, "$ARGUMENTS") || strings.Contains(body, "$@")
	args := splitArgs(rawArgs)
	var pairs []string
	pairs = append(pairs, "$ARGUMENTS", rawArgs, "$@", rawArgs)
	for i := 1; i <= 9; i++ {
		ph := "$" + string(rune('0'+i))
		if strings.Contains(body, ph) {
			hasPlaceholder = true
		}
		val := ""
		if i-1 < len(args) {
			val = args[i-1]
		}
		pairs = append(pairs, ph, val)
	}
	out := strings.NewReplacer(pairs...).Replace(body)
	if !hasPlaceholder && rawArgs != "" {
		out += "\n\n" + rawArgs
	}
	return out
}

func splitArgs(s string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	inArg := false
	escaped := false
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inArg = true
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			inArg = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			inArg = true
		case ' ', '\t', '\n', '\r':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if inArg {
		args = append(args, cur.String())
	}
	return args
}

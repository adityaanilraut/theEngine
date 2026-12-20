// Package skills loads Markdown skills and exposes them through the skill tool.
package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// Skill is a Markdown instruction file (<dir>/<name>/SKILL.md) with optional
// YAML-style frontmatter providing name and description.
type Skill struct {
	Name, Description, Path, Body string
}

// Load reads skills from dirs; earlier dirs win on name conflicts.
func Load(dirs ...string) []Skill {
	var skills []Skill
	seen := map[string]bool{}
	for _, dir := range dirs {
		paths, _ := filepath.Glob(filepath.Join(dir, "*", "SKILL.md"))
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			meta, body := textutil.Frontmatter(string(data))
			name := meta["name"]
			if name == "" {
				name = filepath.Base(filepath.Dir(p))
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			skills = append(skills, Skill{Name: name, Description: meta["description"], Path: p, Body: body})
		}
	}
	return skills
}

// Tool returns the skill tool, which loads the full text of a skill.
func Tool(skills []Skill) *tools.Tool {
	return &tools.Tool{
		Name:        "skill",
		Description: "Load the full instructions of a skill listed in the system prompt. Do this before working on a task that matches a skill's description.",
		Params:      tools.Object([]string{"name"}, map[string]any{"name": tools.Param("string", "Skill name")}),
		MainArgKey:  "name",
		ReadOnly:    true,
		Run: tools.Typed(func(ctx context.Context, in struct{ Name string }) (string, error) {
			for _, s := range skills {
				if s.Name == in.Name {
					return fmt.Sprintf("Skill %q (files relative to %s)\n\n%s", s.Name, filepath.Dir(s.Path), s.Body), nil
				}
			}
			return "", fmt.Errorf("unknown skill %q", in.Name)
		}),
	}
}

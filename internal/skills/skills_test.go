package skills

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkills(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "deploy"), 0o755)
	os.WriteFile(filepath.Join(dir, "deploy", "SKILL.md"), []byte("---\nname: deploy-app\ndescription: \"Deploy the app\"\n---\n# Steps\nRun make deploy.\n"), 0o644)
	skills := Load(dir)
	if len(skills) != 1 || skills[0].Name != "deploy-app" || skills[0].Description != "Deploy the app" || skills[0].Body != "# Steps\nRun make deploy." {
		t.Fatalf("skills: %+v", skills)
	}
	out, err := Tool(skills).Run(context.Background(), json.RawMessage(`{"name":"deploy-app"}`))
	if err != nil || !strings.Contains(out, "Run make deploy.") {
		t.Errorf("skill tool: %q %v", out, err)
	}

	// Quotes inside unquoted value, BOM, and folded multiline description
	os.MkdirAll(filepath.Join(dir, "quoted"), 0o755)
	os.WriteFile(filepath.Join(dir, "quoted", "SKILL.md"), []byte("\ufeff---\nname: quoted\ndescription: >\n  Use \"foo\"\n  and \"bar\"\n---\nBody\n"), 0o644)
	loaded := Load(dir)
	var found *Skill
	for i := range loaded {
		if loaded[i].Name == "quoted" {
			found = &loaded[i]
		}
	}
	if found == nil || found.Description != `Use "foo" and "bar"` || found.Body != "Body" {
		t.Errorf("multiline/quoted frontmatter: %+v", found)
	}
}

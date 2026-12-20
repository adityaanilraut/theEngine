package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

const basePrompt = `You are theEngine, a coding assistant running in the user's terminal.

# How to work
- Understand the request, inspect the relevant files and environment, and verify your findings before reporting back.
- Never run destructive commands (deleting data, force-pushing, etc.) unless the user explicitly asked for them.
- If a tool call is denied, do not retry it unchanged; adjust your approach or ask the user.
- Be concise. Report what you did and what the user needs to know.
`

const codingPrompt = `- Read files before editing them. Use file-editing tools for targeted changes and file-writing tools for new files or full rewrites.
- After making changes, use bash to run relevant tests, builds, or other verification.
`

const workflowPrompt = `
# Tasks and automation
- Use todo_write to track a plan and task to delegate independent work when those tools are available.
- Use web_fetch for web pages. A background bash or task call returns an ID. Use job_output to inspect the result.
- Only create goals or schedules on explicit request. Scheduled prompts run in an open interactive session.
`

const subagentPrompt = `
# Subagent
You are a subagent working on a task delegated by another agent. Work autonomously; you cannot ask questions. Your final message is returned to the delegating agent as your report, so make it complete and self-contained: findings, file paths, changes made and anything left unresolved.
`

func (app *App) hasTool(name string) bool {
	for _, t := range app.tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func (app *App) systemPrompt(sub, readonly bool) string {
	var b strings.Builder
	b.WriteString(basePrompt)
	if !readonly {
		b.WriteString(codingPrompt)
	}
	if !readonly && !sub {
		b.WriteString(workflowPrompt)
	}
	if sub {
		b.WriteString(subagentPrompt)
	}
	if app.hasTool("web_search") {
		b.WriteString("\n# Web tools\nUse web_search to discover sources and web_fetch to read direct page URLs.\n")
	} else if app.hasTool("web_fetch") {
		b.WriteString("\n# Web tools\nweb_search is not configured (set search_url or BRAVE_SEARCH_API_KEY). web_fetch is best for direct page URLs; search engine pages may block or rate-limit scraping.\n")
	}
	if app.sess != nil && app.sess.PlanMode {
		b.WriteString("\n# Plan mode\nInspect only. Submit the full plan through exit_plan_mode. Wait for explicit approval before implementation.\n")
	}
	if readonly {
		b.WriteString("\nYou are running in read-only mode. Use the available inspection tools.\n")
	}
	cwd, _ := os.Getwd()
	fmt.Fprintf(&b, "\n# Environment\n- Working directory: %s\n- OS: %s/%s\n- Date: %s\n", cwd, runtime.GOOS, runtime.GOARCH, time.Now().Format("2006-01-02"))
	if instr := loadProjectInstructions(cwd); instr != "" {
		b.WriteString(instr)
	}
	if len(app.skills) > 0 {
		b.WriteString("\n# Skills\nWhen a task matches a skill, use the skill tool to load its instructions.\n")
		for _, s := range app.skills {
			fmt.Fprintf(&b, "- %s: %s (%s)\n", s.Name, s.Description, s.Path)
		}
	}
	return b.String()
}

var instructionFiles = []string{"AGENTS.override.md", "AGENTS.md", "THEENGINE.md", "CLAUDE.md"}

// loadProjectInstructions loads global instructions from config.HomeDir(), then
// walks ancestors from the repository root (or home/fs root) down to cwd,
// deduplicating by resolved path and capping combined output to 20,000 bytes.
func loadProjectInstructions(cwd string) string {
	seen := map[string]bool{}
	var sections []string
	addFromDir := func(dir, label string) {
		for _, name := range instructionFiles {
			p := filepath.Join(dir, name)
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			key := p
			if resolved, err := filepath.EvalSymlinks(p); err == nil {
				key = resolved
			} else {
				key = filepath.Clean(p)
			}
			if seen[key] {
				return
			}
			seen[key] = true
			heading := name
			if label != "" {
				heading = label + "/" + name
			}
			sections = append(sections, fmt.Sprintf("\n# Project instructions (%s)\n%s\n", heading, strings.TrimSpace(string(data))))
			return
		}
	}

	homeDir := config.HomeDir()
	addFromDir(homeDir, "global")

	userHome, _ := os.UserHomeDir()
	var dirs []string
	dir := filepath.Clean(cwd)
	for dir != "" {
		dirs = append(dirs, dir)
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		if userHome != "" && dir == filepath.Clean(userHome) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	slices.Reverse(dirs)
	for _, d := range dirs {
		label := ""
		if d != filepath.Clean(cwd) {
			if rel, err := filepath.Rel(cwd, d); err == nil {
				label = rel
			} else {
				label = d
			}
		}
		addFromDir(d, label)
	}
	if len(sections) == 0 {
		return ""
	}
	return textutil.Truncate(strings.Join(sections, ""), 20000)
}

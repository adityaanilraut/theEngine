package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

const basePrompt = `You are theEngine, a fast, precise coding assistant in the user's terminal.

# Rules
- Be direct and minimize turns. Never run destructive commands unless explicitly asked.
- If a tool call is denied, adjust your approach instead of retrying unchanged.
- Batch independent read calls in parallel. Do not grep small files you are about to read in full, and do not re-list files already shown in # Project files.
- Use the exact runtimes listed in <env> (e.g. python3 when python is absent).
- Be concise in your final answer: state what changed and what was verified.
`

const codingPrompt = `- Read files before editing them.
- For multiple changes in one file, batch them into a single edit call using the edits array (disjoint old_string/new_string entries). Issue independent cross-file edit calls in parallel in the same turn. Use write only for new files or full rewrites.
- After editing, verify in a SINGLE bash call running the project's test suite (prefer ` + "`python3 -m unittest discover -s tests -v`" + ` for unittest repos, or ` + "`python3 -m pytest`" + ` if pytest is configured) chained with ` + "`git diff --stat --check`" + `. Keep any extra assertion check tiny (a few lines via ` + "`python3 -c`" + ` in the same bash call, never temporary files).
- Do not dump full git diff or run redundant git status / compileall / duplicate test commands once tests pass cleanly. Stop immediately after verification passes.
`

const interactiveWorkflowPrompt = `
# Interactive tools
- Only use todo_write for complex multi-phase tasks (>5 files), and NEVER emit todo_write as a standalone turn—always batch it in parallel with real work.
- Only create goals or schedules on explicit request.
`

const subagentPrompt = `
# Subagent
You are a subagent working autonomously on a delegated task. Return a concise, self-contained report: findings, file paths, changes made, and anything unresolved.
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
	if !readonly && !sub && app.interactive {
		b.WriteString(interactiveWorkflowPrompt)
	}
	if sub {
		b.WriteString(subagentPrompt)
	}
	if app.hasTool("web_search") {
		b.WriteString("\nUse web_search to discover sources and web_fetch for direct URLs.\n")
	}
	if app.sess != nil && app.sess.PlanMode {
		b.WriteString("\n# Plan mode\nInspect only. Submit the full plan through exit_plan_mode. Wait for explicit approval before implementation.\n")
	}
	if readonly {
		b.WriteString("\nYou are running in read-only mode. Use the available inspection tools.\n")
	}
	cwd, _ := os.Getwd()
	b.WriteString("\n")
	b.WriteString(runtimeEnvLine(cwd))
	b.WriteString("\n")
	if files := projectFileSummary(80); files != "" {
		b.WriteString("\n# Project files\n")
		b.WriteString(files)
		b.WriteString("\n")
	}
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

// runtimeEnvLine probes OS, shell, and common dev runtimes (<5ms via PATH lookup).
func runtimeEnvLine(cwd string) string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		if runtime.GOOS == "windows" {
			shell = "cmd.exe"
		} else {
			shell = "/bin/sh"
		}
	}
	var runtimes []string
	_, hasPy3 := exec.LookPath("python3")
	_, hasPy := exec.LookPath("python")
	switch {
	case hasPy3 == nil && hasPy == nil:
		runtimes = append(runtimes, "python3", "python")
	case hasPy3 == nil:
		runtimes = append(runtimes, "python3(no python)")
	case hasPy == nil:
		runtimes = append(runtimes, "python")
	}
	for _, bin := range []string{"go", "node", "npm", "cargo", "make", "git"} {
		if _, err := exec.LookPath(bin); err == nil {
			runtimes = append(runtimes, bin)
		}
	}
	rt := "none"
	if len(runtimes) > 0 {
		rt = strings.Join(runtimes, ",")
	}
	return fmt.Sprintf("<env>cwd=%s os=%s/%s shell=%s date=%s runtimes=%s</env>",
		cwd, runtime.GOOS, runtime.GOARCH, shell, time.Now().Format("2006-01-02"), rt)
}

// projectFileSummary returns a compact sorted list of up to limit workspace files.
func projectFileSummary(limit int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	files := tools.ProjectFiles(ctx, limit+1)
	if len(files) == 0 {
		return ""
	}
	truncated := len(files) > limit
	if truncated {
		files = files[:limit]
	}
	slices.Sort(files)
	out := strings.Join(files, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (first %d files shown; use glob/grep for more)", limit)
	}
	return out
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

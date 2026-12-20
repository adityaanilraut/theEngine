<div align="center">

# theEngine

**A fast, single-binary local coding agent written in Go.**

Supports OpenAI-compatible Chat Completions (including Ollama and LM Studio) and the OpenAI Responses API, with an inline Bubble Tea TUI, persistent sessions, native coding tools, background jobs, delegation, goals, cron schedules, and MCP servers.

[![Version](https://img.shields.io/badge/version-0.1.0-0ea5e9)](https://github.com/adityaanilraut/theEngine)
[![Go](https://img.shields.io/badge/go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![CI](https://github.com/adityaanilraut/theEngine/actions/workflows/ci.yml/badge.svg)](https://github.com/adityaanilraut/theEngine/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

<br />

<img src="docs/cli-preview.png" alt="theEngine CLI preview showing an interactive Bubble Tea session editing code with inline diff, running go test, and displaying model status" width="840" />

</div>

## Highlights

- **Single static binary** — compiled with `CGO_ENABLED=0` for macOS, Linux, and Windows (`amd64` / `arm64`).
- **Inline Bubble Tea TUI** — preserves native terminal scrollback, live streaming Markdown, intra-line diff previews, command/path completion, and approval prompts (with `-plain` and `NO_COLOR=1` fallbacks).
- **Any OpenAI-compatible backend** — works out of the box with OpenAI, OpenRouter, Ollama, LM Studio, or any custom endpoint via Chat Completions or the Responses API.
- **Safety & project trust** — granular `ask` / `allow` / `readonly` modes, wildcard `allow` / `deny` rules, workspace path confinement, explicit project config trust, undo snapshots, and automated `verify` checks.
- **Built for real workflows** — parallel read tools, mid-turn steering & follow-up queues, subagent delegation, background jobs, autonomous `/goal` budgets, `/cron` schedules, skills, prompt templates, and stdio/HTTP MCP servers.

## Install & Build

Requires Go 1.26+.

```sh
# Install directly from GitHub
go install github.com/adityaanilraut/theEngine/cmd/theengine@latest

# Or build from source
git clone https://github.com/adityaanilraut/theEngine.git
cd theEngine
make build                        # build ./bin/theengine (version 0.1.0)
make test                         # go mod verify, go vet, and go test -race ./...
make dist                         # cross-compile macOS, Linux, and Windows into ./dist/
```

To install the built binary into `PATH`:

- **macOS / Linux:** `install -m 755 bin/theengine ~/.local/bin/theengine` (or `/usr/local/bin/theengine` with `sudo`)
- **Windows (PowerShell):** `go build -ldflags "-s -w" -o "$env:LOCALAPPDATA\Programs\theengine\theengine.exe" .\cmd\theengine`

## Quickstart

```sh
export OPENAI_API_KEY=sk-...
theengine                                   # interactive TUI
theengine "review parser.go"                # headless single prompt
git diff | theengine -p "review this diff"  # piped stdin appended to prompt
theengine -final-only -p "audit repo"       # buffer final answer for scripts
theengine -c                                # continue latest session here
```

Using a local model with Ollama or LM Studio? Point `OPENAI_BASE_URL` (or `THEENGINE_BASE_URL`) at the server:

```sh
export THEENGINE_BASE_URL=http://localhost:11434/v1
export THEENGINE_MODEL=qwen3-coder
theengine
```

## CLI Flags

| Flag | Description |
|---|---|
| `-m <model>` | Model override (default `gpt-6-luna`) |
| `-p <prompt>` | Run one prompt headless and exit |
| `-headless` | Non-interactive mode (implied by `-p`, prompt args, or piped stdin) |
| `-final-only` | Headless mode; print only the final accepted answer to stdout |
| `-trust-project` | Trust `./.theengine/config.json` for this run |
| `-log` | Print step, timing, token, and cache diagnostics to stderr |
| `-c` | Continue the latest session in the current directory |
| `-r <id>` | Resume a specific session ID in its original directory |
| `-sessions` | List saved sessions in the current directory and exit |
| `-ask` | Require approval for non-read-only tools (default) |
| `-yes` | Allow tools without prompting (still subject to `deny` rules) |
| `-readonly` | Restrict the agent to read-only tools |
| `-plan` | Inspect files and propose a plan without making edits |
| `-plain` | Use the line-based UI instead of the Bubble Tea TUI |
| `-version` | Print version and exit |

## Interactive Controls

Interactive mode runs an inline Bubble Tea TUI that preserves native scrollback. Use `-plain` (or `TERM=dumb`) for the line-based prompt, and `NO_COLOR=1` to disable ANSI colors.

| Input | Action |
|---|---|
| `Enter` | Send prompt (or steer mid-turn) |
| `Alt+Enter`, `Ctrl+J`, `Shift+Enter` | Insert newline (`\` line continuation in `-plain`) |
| `↑` / `↓` | Move across lines or browse input history |
| `/` | Filter and insert slash commands (`↑`/`↓`, `Enter`/`Tab`) |
| `Tab` | Complete `/commands` and `@paths` |
| `Ctrl+O` / `Ctrl+T` | Inspect recent tool output and diffs / latest thinking |
| `Ctrl+G` | Open the background agents panel |
| `Ctrl+A` / `Ctrl+E`, `Alt+←` / `Alt+→` | Line start/end, word left/right |
| `Ctrl+W`, `Ctrl+U`, `Ctrl+K` | Delete word, to line start, or to line end |
| `Esc` / `Ctrl+C` | Interrupt turn or clear draft; `Esc` denies approval, `Ctrl+C`/`Ctrl+D` on empty idle prompt exits |
| `y` / `n` / `a` / `f` (approval) | Allow once, deny, allow tool until exit, or deny with feedback (`Enter` confirms) |

### Slash Commands & Escapes

| Command | Description |
|---|---|
| `!cmd` / `!!cmd` | Run shell command; `!cmd` attaches output to the next prompt, `!!cmd` does not |
| `@path`, `@"path with spaces"` | Attach a file or image to a prompt, steering message, or follow-up |
| `/goal [cmd]` | Start or manage a goal (`new`, `budget <unit> <n>`, `pause`, `resume`, `cancel`, `replace`, `status`) |
| `/cron [cmd]` | Manage scheduled prompts (`list`, `add EXPR PROMPT`, `once EXPR PROMPT`, `delete ID`) |
| `/tasks [id\|stop id]` | List, inspect, or stop background jobs |
| `/agents` | List built-in (`coder`, `explore`, `plan`), custom profiles, and resumable child agents |
| `/plan [on\|off\|show\|approve\|req]` | Toggle plan mode, inspect saved plan, or approve implementation |
| `/diff [path]` / `/undo [path]` | Preview or restore the latest native write/edit group |
| `/new` / `/sessions` / `/resume [id]` | Start, list, or resume sessions in the current directory |
| `/compact` | Summarize older conversation to free context |
| `/model [name]` | Show or switch the active model |
| `/thinking [default\|off\|low\|medium\|high]` | Control reasoning effort (uses `/responses` on OpenAI `gpt-6-luna` when enabled) |
| `/output` | Open the tool output and diff picker (same as `Ctrl+O`) |
| `/tools` / `/skills` / `/prompts` | List active tools, loaded skills, or prompt templates |
| `/status` | Show model, session, token estimate, permission mode, goal, thinking, and cache hit rate |
| `/queue <message>` | Queue a follow-up during a run (sent immediately when idle) |
| `/help` / `/exit` (`/quit`) | Show shortcuts or exit |

## Configuration

Settings merge in order (later wins):

1. Defaults (`https://api.openai.com/v1`, `gpt-6-luna`, `context_window: 128000`, `max_steps: 200`, `max_retries: 4`, `permission: "ask"`)
2. `OPENAI_API_KEY`, `OPENAI_BASE_URL`
3. `~/.theengine/config.json` (relocated by `THEENGINE_HOME`)
4. Trusted `./.theengine/config.json`
5. `THEENGINE_API_KEY`, `THEENGINE_BASE_URL`, `THEENGINE_MODEL`, `THEENGINE_SUBAGENT_MODEL`, `THEENGINE_REASONING_EFFORT`, `THEENGINE_SEARCH_URL`
6. CLI flags

```json
{
  "base_url": "https://openrouter.ai/api/v1",
  "api_key": "$OPENROUTER_API_KEY",
  "model": "anthropic/claude-sonnet-4.5",
  "context_window": 200000,
  "max_tokens": 0,
  "max_steps": 200,
  "max_retries": 4,
  "permission": "ask",
  "allow": ["bash:git status", "bash:go test ./..."],
  "deny": ["bash:rm -rf*"],
  "verify": ["go test ./..."],
  "workspace_dirs": ["../shared"],
  "profiles": {
    "reviewer": {
      "instructions": "Review the changes and cite file paths.",
      "readonly": true,
      "tools": ["read", "grep", "glob", "list_dir"],
      "max_steps": 12
    }
  },
  "mcp_servers": {
    "fs": { "command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "."] },
    "remote": { "url": "https://example.com/mcp", "headers": { "Authorization": "Bearer $TOKEN" } }
  }
}
```

For local servers, set `base_url` to `http://localhost:11434/v1` (Ollama) or `http://localhost:1234/v1` (LM Studio). Changing the endpoint clears any inherited API key unless set in the same layer. The default HTTP client rejects cross-origin redirects.

### Project Trust & Verification

Interactive startup asks whether to trust `./.theengine/config.json` for the current run. Declining or running headless loads only its `deny` rules (pass `-trust-project` to opt in). Configured `verify` commands run in order after relevant mutations (including delegated edits and potentially mutating shell/MCP calls), with up to two repair attempts within `max_steps`. A failing required check returns a nonzero exit code.

## Tools & Permissions

| Group | Tools |
|---|---|
| Files & search | `read`, `edit`, `write`, `bash`, `list_dir`, `glob`, `grep` |
| Web | `web_fetch`; `web_search` when `BRAVE_SEARCH_API_KEY`, `THEENGINE_SEARCH_URL`, or `search_url` is set |
| Background jobs | `job_output`, `job_kill` |
| Delegation & planning | `task`, `todo_write`, `exit_plan_mode` (plan mode) |
| Automation | `create_goal`, `get_goal`, `set_goal_budget`, `update_goal`, `cron_create`, `cron_list`, `cron_delete` |
| Interaction | `ask_user`, `notify_user` (interactive sessions) |
| Extensions | `skill` (when skills exist), MCP tools, `tool_search` (for catalogs with >=10 MCP tools or >=40 KiB) |

- Independent reads run in parallel; writes and shell commands run in order.
- `edit` matches exact text (with CRLF line-ending normalization).
- Permission rules use `tool` or `tool:pattern` (`*` wildcard matched against the call's main argument). Deny rules always win. Headless runs deny calls that require approval.
- The legacy names `read_file`, `edit_file`, and `write_file` are still accepted in rules, profiles, and saved conversations.
- Native paths, shell `cwd`, and `@file` attachments are constrained to the current directory plus `workspace_dirs` (symlinks resolved). Undo snapshots live under `~/.theengine/undo` (max 100 changes, 32 MiB total, 10 MiB per file).

## Features in Brief

- **Steering & queues:** Typing during a turn steers the run (superseding preparation or streaming text; tool batches settle first). `/queue <msg>` adds a follow-up. On stop, pending messages return to the editor.
- **Goals & schedules:** `/goal` tracks cumulative step/token limits and wall-clock deadlines. `/cron` stores up to 50 local-time 5-field schedules per session (recurring schedules expire after 7 days); prompts dispatch only when idle outside plan/read-only/goal modes, coalescing missed runs.
- **Skills, prompts & instructions:** Skills load from `.theengine/skills`, `.agents/skills`, and `.claude/skills` (`<name>/SKILL.md`, project and home). Prompt templates load from `.theengine/prompts` and `$THEENGINE_HOME/prompts`. Project instructions load from `AGENTS.override.md`, `AGENTS.md`, `THEENGINE.md`, or `CLAUDE.md`.
- **Sessions & compaction:** Sessions persist as JSON snapshots under `$THEENGINE_HOME/sessions/<id>.json` with an adjacent `<id>.jsonl` mutation journal and single-writer lock. On restart, missing results are marked unknown and never auto-replayed. Context compacts automatically at 80% of `context_window` (or on overflow retry).

## Architecture

```text
cmd/theengine/     CLI entrypoint, flags, and project trust prompt
internal/
  app/             Wiring, slash commands, system prompt, goals, schedules, delegation
  agent/           Turn loop, inference, tool execution, stop checks, compaction
  llm/             OpenAI-compatible Chat Completions + Responses streaming client
    llmtest/       Scripted fake SSE server for tests
  automation/      Goal budgets and cron scheduling
  tools/           Shared Tool type and native tools (files, search, shell, jobs, web, undo)
  mcp/             MCP client (stdio + streamable HTTP)
  permissions/     Permission modes, allow/deny rules, approval prompts
  config/          Layered config loading and trust gating
  session/         JSON snapshots, mutation journal, writer locks
  skills/          SKILL.md loader and skill tool
  ui/              Frontend interface, Status struct, and plain terminal UI
  tui/             Inline Bubble Tea frontend
  textutil/        Truncation, formatting, frontmatter, terminal, and @file helpers
```

The CLI selects a frontend and loads a session. `app` wires the model, tools, and permissions into `agent`, forwards structured events and status updates to the frontend, and checkpoints settled state. Native, MCP, and subagent tools share the same `Tool` type and run through the same turn loop.

## License

[MIT](LICENSE) © 2026 Aditya Anil Raut

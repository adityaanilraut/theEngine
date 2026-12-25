<div align="center">

# theEngine

**A fast, single-binary local coding agent written in Go.**

Supports OpenAI-compatible Chat Completions (including Ollama and LM Studio) and the OpenAI Responses API, with an inline Bubble Tea TUI, persistent sessions, native coding tools, background jobs, delegation, goals, cron schedules, and MCP servers.

[![Version](https://img.shields.io/badge/version-0.2.0-0ea5e9)](https://github.com/adityaanilraut/theEngine)
[![Go](https://img.shields.io/badge/go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![CI](https://github.com/adityaanilraut/theEngine/actions/workflows/ci.yml/badge.svg)](https://github.com/adityaanilraut/theEngine/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

<br />

<img src="docs/cli-preview.png" alt="theEngine CLI preview showing an interactive Bubble Tea session editing code with inline diff, running go test, and displaying model status" width="840" />

</div>

## Highlights

- **Single static binary** — compiled with `CGO_ENABLED=0` for macOS, Linux, and Windows (`amd64` / `arm64`).
- **Inline Bubble Tea TUI** — preserves native terminal scrollback, live streaming Markdown, intra-line diff previews, fuzzy file completion, searchable tool output, and approval prompts (with `-plain` and `NO_COLOR=1` fallbacks).
- **Any OpenAI-compatible backend** — works out of the box with OpenAI, OpenRouter, Ollama, LM Studio, or any custom endpoint via Chat Completions or the Responses API.
- **Safety & project trust** — granular `ask` / `allow` / `readonly` modes, wildcard `allow` / `deny` rules, workspace path confinement, explicit project config trust, undo snapshots, and automated `verify` checks.
- **Built for real workflows** — parallel read tools, mid-turn steering & follow-up queues, subagent delegation, background jobs, autonomous `/goal` budgets, `/cron` schedules, skills, prompt templates, and stdio/HTTP MCP servers.
- **[Agent coordination](#coordinating-agents)** — send messages to running workers, schedule dependent tasks, and review changes before handing them off.

## Install & Build

Requires Go 1.26+.

```sh
# Install the latest tagged release
go install github.com/adityaanilraut/theEngine/cmd/theengine@latest

# Or install the current development branch, including multi-agent coordination
go install github.com/adityaanilraut/theEngine/cmd/theengine@main

# Or build from source
git clone https://github.com/adityaanilraut/theEngine.git
cd theEngine
make build                        # build ./bin/theengine (version 0.2.0)
make test                         # go mod verify, go vet, and go test -race ./...
make eval                         # offline coding task checks
make dist                         # cross-compile macOS, Linux, and Windows into ./dist/
```

To install the built binary into `PATH`:

- **macOS / Linux:** `install -m 755 bin/theengine ~/.local/bin/theengine` (or `/usr/local/bin/theengine` with `sudo`)
- **Windows (PowerShell):** `go build -ldflags "-s -w" -o "$env:LOCALAPPDATA\Programs\theengine\theengine.exe" .\cmd\theengine`

## Quickstart

Start `theengine` in an interactive terminal. Open **`/model` → Add connection**, pick a provider and paste your API key in the masked field. For a local server without authentication, leave the field blank. Pick a model, then open **`/model` → Set current model as default** to use it in new sessions.

You can also use environment variables for scripts or a one-off run.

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

Only explicit prompts expand `@path` references. Piped stdin and output attached with `!cmd` are literal data, so file references in a diff or log cannot attach additional files.

### Saved connections

See the [provider reference](docs/openai-compatible-providers.md) for endpoint examples and [connection storage](docs/model-setup.md) for credential and session handling.

Presets include OpenAI, OpenRouter, Google Gemini, DeepSeek, Groq, Mistral, Qwen, Kimi, NVIDIA, Meta and LM Studio. **Custom** accepts an OpenAI-compatible base URL including its API path. Use HTTPS for remote servers. Loopback HTTP works for local servers. Enter the key only in the masked field.

- **Switch models.** Open `/model`, choose a saved provider, then search its full model list or use **Browse by publisher**. On OpenRouter, **Free models** lists the free variants and puts `openrouter/free` first for automatic routing. If a specific free model is overloaded, select that router and resend your prompt. `/model <id>` switches directly on the active connection. Switching connections in an existing chat asks for confirmation before sharing its history.
- **Add models.** Use **Manage connections → provider → Refresh models** or **Enter model ID**. Servers without a model list can be saved after confirmation. Model discovery does not test chat, streaming or tools.
- **Manage accounts.** Add the same URL again to name another account. Use **Manage connections** to replace a key or remove an inactive connection. Switch away before removing the active one.
- **Reuse across projects.** An explicit default applies to new sessions and `/new`. Resuming a saved chat restores its connection and model. **Configured endpoint** uses the original configuration. Plain mode and scripts can reuse saved defaults. Manage keys in the interactive terminal.

Chats using a configured URL store a fingerprint of the endpoint. If the URL changes or an older chat has no fingerprint, the interactive picker asks for confirmation before sharing its history. Headless and plain sessions stop until you confirm in the TUI. Restart with the original URL to keep using a previously bound endpoint.

The catalog lives in `$THEENGINE_HOME/models.json` (normally `~/.theengine/models.json`). It stores connection details, model lists and key references. API keys entered through the picker use the OS credential store, including Keychain on macOS. If storage fails, theEngine will not save the key as plaintext. Existing config files and environment variables remain available.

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
| `Tab` | Complete `/commands` and `@paths`. Tab on an empty prompt leaves permissions unchanged |
| `Ctrl+O` / `Ctrl+T` | Inspect recent tool output and diffs / latest thinking |
| `/` in a tool result | Find matching lines, then use `Enter` and `n` / `N` for next / previous |
| `Ctrl+R` / `Ctrl+L` | Search this directory’s prompt history / clear the screen while keeping the conversation |
| `Shift+Tab` / `Alt+T` | Cycle mode / reasoning effort |
| `Ctrl+G` | Open the background agents panel |
| `Ctrl+A` / `Ctrl+E`, `Alt+←` / `Alt+→` | Line start/end, word left/right |
| `Ctrl+W`, `Ctrl+U`, `Ctrl+K` | Delete word, to line start, or to line end |
| `Esc` / `Ctrl+C` | Interrupt turn or clear draft; `Esc` denies approval, `Ctrl+C`/`Ctrl+D` on empty idle prompt exits |
| `d` (bash approval) | Switch between the command preview and full JSON arguments |
| `y` / `n` / `a` / `f` (approval) | Allow once, deny, allow tool until exit (exact arguments for bash), or deny with feedback (`Enter` confirms) |

### Slash Commands & Escapes

| Command | Description |
|---|---|
| `!cmd` / `!!cmd` | Run shell command; `!cmd` attaches output to the next prompt, `!!cmd` does not |
| `@path`, `@"path with spaces"` | Attach a file or image to a prompt, steering message, or follow-up |
| `/goal [cmd]` | Start or manage a goal (`new`, `budget <unit> <n>`, `pause`, `resume`, `cancel`, `replace`, `status`) |
| `/cron [cmd]` | Manage scheduled prompts (`list`, `add EXPR PROMPT`, `once EXPR PROMPT`, `delete ID`) |
| `/tasks [id\|stop id]` | List, inspect, or stop background jobs |
| `/agents` | Show profiles (`coder`, `explore`, `plan`, `research` and custom), agent IDs, parents, activity, tokens and cost |
| `/send ID message` | Steer an agent now or queue a message for its next resume |
| `/messages [ID]` | Show message history, optionally for one agent, with delivery status |
| `/board [retry ID [profile]]` | Show task owners, prerequisites and results, or queue a retry with an optional new profile |
| `/plan [on\|off\|show\|approve\|req]` | Toggle plan mode, inspect saved plan, or approve implementation |
| `/checkpoints` | List saved turns with file changes, newest first |
| `/rewind ID [files\|chat\|both]` | Restore the state before the selected turn |
| `/worktrees [diff ID\|apply ID\|discard ID]` | Inspect or integrate isolated agent changes |
| `/diff [path]` / `/undo [path]` | Preview or restore the latest native write/edit group |
| `/copy [last\|diff\|plan]` | Copy the latest response, complete native diff, or saved plan |
| `/rename <title>` | Rename the current session |
| `/tokens` | Inspect context, auto-compaction threshold, cache hits, and session cost |
| `/new` / `/sessions` / `/resume [id]` | Start, list, or resume sessions in the current directory |
| `/compact` | Summarize older conversation to free context |
| `/memory [add NOTE\|remove NUMBER]` | List, add or remove notes shared by sessions in the current directory |
| `/model [name]` | Manage connections, set a default or switch by model ID |
| `/thinking [default\|none\|low\|medium\|high\|xhigh\|max]` | Control reasoning effort (uses `/responses` on OpenAI `gpt-6-luna` when enabled) |
| `/output` | Open the tool output and diff picker (same as `Ctrl+O`) |
| `/tools` / `/skills` / `/prompts` | List active tools, loaded skills, or prompt templates |
| `/status` | Show model, session, token estimate, permission mode, goal, thinking, and cache hit rate |
| `/queue <message>` | Queue a follow-up during a run (sent immediately when idle) |
| `/help` / `/exit` (`/quit`) | Filter commands and view shortcuts in the TUI, or exit |

Type `@model.go` or `@mdl` to find files by name across the project. Within equally good matches, recent edits and Git changes come first. The background search follows the glob tool’s ignore rules and stops after 50,000 files or three seconds. Explicit directory completion remains available. The TUI reports skipped or shortened attachments.

Consecutive reads share one transcript line. Open `Ctrl+O` to inspect each result. The footer warns at 90% of the auto-compaction threshold, and `/tokens` shows detailed usage. After edits, the file and line counts reflect the native diff preview, including unchanged lines between separated edits. Shell changes are excluded. The summary shows `✓ Verified` only when configured checks ran and passed.

Prompt history lives under `~/.theengine/histories/` in a separate file per working directory. Set `THEENGINE_NO_HISTORY=1` to keep input history in memory only. Saved conversations are independent. The old shared history file is left untouched and no longer loaded.

Session totals include the main agent and its children, including resumed agents. `/tokens` breaks out their token counts. An explicit provider charge of zero counts as free. Session cost combines reported charges with estimates for requests that omit cost. If a rate is missing, the total is unavailable. For older sessions, aggregate tokens without a reported cost use the saved model. To specify rates in USD per million tokens, add e.g. `"pricing": {"my-model": {"input": 2, "cached": 0.5, "output": 8}}` to your config.

## Configuration

Settings merge in order (later wins):

1. Defaults (`https://api.openai.com/v1`, `gpt-6-luna`, `context_window: 300000`, `max_steps: 200`, `max_retries: 4`, `permission: "ask"`)
2. `OPENAI_API_KEY`, `OPENAI_BASE_URL`
3. `~/.theengine/config.json` (relocated by `THEENGINE_HOME`)
4. Trusted `./.theengine/config.json`
5. `THEENGINE_API_KEY`, `THEENGINE_BASE_URL`, `THEENGINE_MODEL`, `THEENGINE_SUBAGENT_MODEL`, `THEENGINE_REASONING_EFFORT`, `THEENGINE_SEARCH_URL`
6. CLI flags

A saved provider default overrides the user configuration for new sessions. Explicit provider settings from a trusted project, `THEENGINE_BASE_URL` or `THEENGINE_API_KEY` take priority over that default. A trusted project model, `THEENGINE_MODEL` or `-m` overrides the model for a new session. On resume, `-m` overrides the saved model on the same connection.

```json
{
  "base_url": "https://openrouter.ai/api/v1",
  "api_key": "$OPENROUTER_API_KEY",
  "model": "anthropic/claude-sonnet-4.5",
  "context_window": 300000,
  "model_context_windows": {"local/small": 8192},
  "stream_idle_timeout_seconds": 120,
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

The model picker reads `context_length` and `max_context_length` when available and caches limits with saved connections. A discovered limit can reduce the global `context_window`. An exact model ID in `model_context_windows` takes precedence, including for subagents. Check `/tokens` after switching to see the active limit.

The default stream timeout allows 120 seconds between response reads. Set `stream_idle_timeout_seconds` to zero to disable it for slow local models. A stalled request can retry before the first text or reasoning delta. Once output starts, the engine stops on timeout to avoid duplicating partial text.

### Project Trust & Verification

Interactive startup asks whether to trust `./.theengine/config.json` for the current run. Declining or running headless loads only its `deny` rules (pass `-trust-project` to opt in). Configured `verify` commands run in order after relevant mutations (including delegated edits and potentially mutating shell/MCP calls), with up to two repair attempts within `max_steps`. For an exact `go test ./...` entry, the engine first tests affected Go packages it can identify from native edits. The full suite still runs after those pass. A failing required check returns a nonzero exit code.

With configured checks, the agent can set `verify: true` on the last `edit` or `write` in a batch. The engine waits for the batch to finish and returns the check result to the model before it answers. The completion gate still enforces required checks if the flag is omitted or more changes follow.

Within a parallel batch, identical file reads and searches share one execution. Later steps inspect the filesystem again. Native edits check file identity, size and modification time against the agent’s last read, then compare the staged contents again before writing.

When the agent has already run a required command successfully in the workspace root, the engine can reuse that result. The most recent consecutive foreground commands must match the beginning of the configured sequence exactly and in order. Further edits, commands that may have changed the workspace, and background shell launches invalidate reuse. A passing full Go suite also covers its optional package check.

Without `verify`, the engine recognizes common test, build, lint and type-check commands and prompts for follow-up when a native edit lacks a passing check. A failed check stays open for the turn until the same command passes in the same directory. An unrelated command such as `pwd` cannot clear it. These reminders are advisory. Configure `verify` for mandatory checks or custom scripts.

## Project context and recovery

- The project overview lists up to 80 file paths. Small projects keep a stable order. Larger lists prioritize the task, recent native edits, project entry points and available Git changes. The scan uses native exclusions and stops at 12,000 files or 150 ms. Project manifests and lockfiles guide test suggestions.
- In larger projects, the engine ranks matching definitions, related tests, references and imports using a temporary index. It parses Go syntax and uses lightweight rules for Python, JavaScript, TypeScript and Rust. Each overview examines up to 512 candidate source files, 64 KiB each and 2 MiB in total, within the scan budget. Only file paths enter the overview.
- To help providers reuse cached input, the engine keeps the initial overview stable until compaction and attaches changed listings to the relevant user input. Sessions use a hashed workspace key with separate routing for subagents. Cache availability depends on the provider and matching prompt prefixes.
- Isolated agents use the detached checkout for the working directory, file list, project instructions and local skills, including when resumed.
- Repeating an unchanged read or empty search prompts a more focused next step. Failed exact edits can suggest line numbers to inspect. The engine never applies an approximate match.
- Only during compaction can the engine shorten a large read superseded by a later read of the same range or a successful native edit. The latest tool exchange and the original session transcript stay intact. Automatic compaction keeps the active request, the latest correction, short excerpts of up to two earlier corrections and unresolved check information.

### Project memory

Use `/memory add Use pnpm for this repo` to save a convention, `/memory` to reload and list notes, and `/memory remove 1` to delete a numbered note. Only explicit commands save notes. Each note is a single line of up to 512 bytes, with 4 KiB total per working directory.

Notes live in `$THEENGINE_HOME/memory`. They are included in model requests for this directory across sessions and providers, including headless runs and subagents. Keep secrets out of notes. Removing a note updates the active chat's next request. Other open sessions reload on `/memory` or restart. Previously sent requests and text quoted in responses are unaffected.

## Tools & Permissions

| Group | Tools |
|---|---|
| Files & search | `read`, `edit`, `write`, `bash`, `list_dir`, `glob`, `grep` |
| Web | `web_fetch`; `web_search` when `BRAVE_SEARCH_API_KEY`, `THEENGINE_SEARCH_URL`, or `search_url` is set |
| Background jobs | `job_output`, `job_kill` |
| Delegation & planning | `task`, `todo_write`, `exit_plan_mode` (plan mode) |
| Agent coordination | `list_agents`, `agent_status`, `wait_agent`, `send_message`, `broadcast_message`, `message_history`, `request_help` (children), `handoff` |
| Shared work | `task_board`, `run_board` (supervisor) |
| Automation | `create_goal`, `get_goal`, `set_goal_budget`, `update_goal`, `cron_create`, `cron_list`, `cron_delete` |
| Interaction | `ask_user`, `notify_user` (interactive sessions) |
| Extensions | `skill` (when skills exist), MCP tools, `tool_search` (for catalogs with >=10 MCP tools or >=40 KiB) |

- Independent reads run in parallel. In auto-approve mode, native edits to distinct files can also run in parallel. Shell commands and edits to the same file run in order.
- `edit` matches exact text (with CRLF line-ending normalization).
- Permission rules use `tool` or `tool:pattern` (`*` wildcard matched against the call's main argument). Deny rules always win. Headless runs deny calls that require approval.
- The legacy names `read_file`, `edit_file`, and `write_file` are still accepted in rules, profiles, and saved conversations.
- Native paths, shell `cwd`, and `@file` attachments are constrained to the current directory plus `workspace_dirs` (symlinks resolved). Undo snapshots live under `~/.theengine/undo` (max 100 changes, 32 MiB total, 10 MiB per file).

## Coordinating agents

Use `task` for a single assignment. For a workflow with prerequisites, ask the main agent to supervise a shared board. For example, try this prompt.

> Use task_board to assign separate read-only inspections of the parser and its tests. Make the implementation depend on both reports. Give it two review rounds. Run the board and summarize what passed and what remains blocked.

Open **Ctrl+G** to inspect live workers. Enter opens a transcript with the parent ID, step times, tool results and incoming messages. Use `/agents`, `/messages` and `/board` during a turn to see progress. Use `/send ID text` to redirect a child without steering the main agent. A running tool batch settles before new instructions take effect.

### Limits and access

An example configuration enabling one nested level and sibling communication follows.

```json
{
  "max_agents": 4,
  "max_agent_depth": 2,
  "peer_messaging": true,
  "agent_token_budget": 60000,
  "agent_timeout_seconds": 600
}
```

- By default, up to four children can run at once, including foreground, background and nested workers. A direct launch at capacity returns an error so the caller can wait or retry. The board sizes parallel groups to fit available slots. The maximum configurable limit is 64.
- The main agent has depth zero. The default depth limit of one allows direct children. The maximum is eight. Only writable agents in the shared checkout can delegate further. Nested calls run in the foreground and inherit the intersection of tool allowlists. Profile and permission rules still apply.
- Sibling communication is off by default. The supervisor can reach all agents in the same session and connection. Children can communicate with their parent and direct children. Enabling `peer_messaging` also permits siblings to exchange messages and inspect reports. Board entries are shared with workers that have `task_board` access.
- Zero selects the default concurrency or depth. Token and time limits default to unlimited within the existing step and goal limits. A profile or `task` call may specify `token_budget` and `timeout_seconds` (maximum 86400). The tightest positive limit wins. Each invocation gets a fresh allowance. Descendants share ancestor token budgets and deadlines. A finite token budget serializes competing model requests to prevent double spending. Provider usage is estimated when omitted.

### Messaging and completion

`send_message` addresses a recipient by `to` and `message`. `main` identifies the root. `broadcast_message` reaches active workers in scope. `request_help` addresses the parent. `handoff` sends work context and optional `artifacts` containing paths or IDs. References never attach file contents automatically. Include `task_id` in a supervisor handoff to assign pending board work to an idle, compatible direct child in the shared checkout. The next `run_board` resumes that worker. For a message alone, resume a stopped child with `task` and `resume`.

A direct message interrupts speculative inference. The mailbox supplies the message again until a successful step checkpoints it. `message_history` shows recent sent and received messages or a specific message ID. Acknowledgement confirms delivery. Check the task status to verify completion. A crash between checkpoint and acknowledgement can cause redelivery. Check the message ID before repeating a side effect.

Foreground children return reports directly. Background reports go into the parent's inbox. A shared writer must finish and its report must reach the parent before the parent can finalize. Independent read-only and isolated workers can finish later. `wait_agent` waits for a single child for up to 300 seconds. An interrupted parent stops its attached writers. Independent jobs continue until stopped or the session closes. Interrupting an active goal stops all jobs started in that turn. Goal deadlines include final checks.

### Task board and recovery

The supervisor adds tasks in prerequisite order, then calls `run_board`. For example, the following are arguments for three successive `task_board` calls.

```jsonl
{"action":"add","id":"parser","profile":"explore","prompt":"Inspect parser behavior","retries":1}
{"action":"add","id":"tests","readonly":true,"prompt":"Find test gaps"}
{"action":"add","id":"fix","depends_on":["parser","tests"],"prompt":"Fix the reported gaps","review_rounds":2}
```

Independent inspections run together. Board writers run one at a time in the shared checkout. Each task receives its prerequisites' reports. A failed or interrupted prerequisite blocks downstream tasks while unrelated branches can finish. The board holds up to 128 tasks per session and connection.

`review_rounds` reserves up to three independent read-only reviews. A rejection resumes the original worker for repair if another review remains. Invalid verdicts and exhausted reviews fail the task. Configured project checks still apply. Automatic retries are opt-in, limited to three and restricted to read-only work.

After a failure, inspect any partial changes. Use `/board retry ID [profile]` while idle to queue another attempt, then ask the supervisor to call `run_board`. The equivalent tool actions are `retry` and `reassign`. Interrupted work is never automatically replayed after a restart. Worker sessions, the board and pending mail survive restarts. Coordination records live under `$THEENGINE_HOME/teams` and are scoped to the parent session and connection. Keep secrets out of prompts and reports.

## Checkpoints and isolated agents

**Rewind.** Run `/checkpoints`, then `/rewind ID` to restore files and chat to just before that turn. Use `files` or `chat` to restore one side. Chat includes the plan and todos. Usage, goals, schedules, Git history and the index stay unchanged. File rewind checks for subsequent edits before writing and consumes the selected and newer checkpoints. Chat-only rewind keeps the files and checkpoints.

For native edits alone, the engine builds checkpoints from the original and updated bytes already captured for undo. Shell commands, writable delegates in the same workspace, running jobs and configured verification can change additional files, so these turns use a full workspace scan. Mixed turns reconstruct earlier native edits in memory to preserve the original baseline. Shell escapes and applied worktree patches also create checkpoints. Avoid simultaneous manual edits during a turn. Changes made during capture can be included and background writes after turn end are outside that checkpoint. Interrupted processes may leave no completed checkpoint.

The last 20 changed turns are stored under `$THEENGINE_HOME/checkpoints` with private file permissions. Each scan is limited to 64 MiB and 20,000 files. Oversized scans and changes to ignore rules report a warning and skip checkpointing. Git-ignored files, default search exclusions, protected paths, symlinks and extra workspace roots are excluded. Snapshots contain original bytes and conversation history. Treat them as private data.

Headless delegation runs in the foreground. Interactive sessions wait for background agents that can edit the shared workspace before accepting a final answer. The parent runs configured checks on the resulting workspace. Read-only jobs and independent worktrees can continue in the background.

**Parallel edits.** In an interactive session, start at the repository root with an existing commit. Ask the agent to delegate each task with `isolate: true` and `background: true`. Each gets a detached Git worktree from committed HEAD, independent native tools, shell working directory and verification. Parent uncommitted changes are excluded. Resume by child ID while the worktree exists. MCP tools are unavailable in isolated children. Worktrees separate changes but share Git metadata and do not restrict shell access by themselves.

1. Use `/tasks` to check completion and `/worktrees` to find the agent ID.
2. Run `/worktrees diff ID` to review the patch, including non-ignored new files.
3. Run `/worktrees apply ID` to check for conflicts and apply the reviewed patch without staging it. Changed patches need another review. Use `/worktrees discard ID` to abandon changes.

Apply and discard remove the temporary worktree, including ignored build outputs. Resolve conflicts before retrying. Neither action creates a commit.

## Shell policy and language servers

These settings are opt-in. Add them to the user configuration at `~/.theengine/config.json`.

```json
{
  "sandbox": { "enabled": true, "network": false, "pass_env": ["GOPATH"] },
  "lsp": true
}
```

**Shell policy.** The macOS sandbox uses `sandbox-exec` for foreground and background commands, shell escapes, verification and language servers. It permits workspace writes, blocks Git metadata writes and common credential paths, and allows reads from selected system directories. Network access is disabled unless enabled explicitly. Tools requiring external caches or temporary directories may need workspace-local paths. On unsupported platforms an enabled sandbox refuses execution. Project configuration cannot override the user sandbox. MCP servers, native Web tools and Git worktree management are outside this sandbox.

Subprocess environments use a small OS variable allowlist even without sandboxing. Add required variables via `sandbox.pass_env` for shells and language servers, or per-server `env` for MCP. Native tools and attachments block common credential paths such as `.env`, SSH keys and PEM files. Add Git-style patterns to a workspace-root `.theengineignore` for further native exclusions. These patterns do not constrain external processes. Common credential formats are masked in tool results and text attachments. Redaction is best effort. Raw prompts, snapshots, tool arguments and unsandboxed shell spill files may still contain secrets.

**Code intelligence.** With `lsp` enabled, the agent can request `definition`, `references`, `hover`, `symbols`, `diagnostics` and a `rename` preview. Apply reviewed rename edits with the normal file tools. Inputs use one-based lines and UTF-16 columns. Results use zero-based LSP positions. Each query starts a fresh installed server with a 30-second timeout. Diagnostics require server push support. Only enable language servers for trusted projects, as some run project tooling.

| Language | Executable on PATH |
|---|---|
| Go | `gopls` |
| JavaScript and TypeScript | `typescript-language-server` |
| Python | `pyright-langserver` |
| Rust | `rust-analyzer` |
| C and C++ | `clangd` |

## Features in Brief

- **Steering & queues:** Typing during a turn steers the run (superseding preparation or streaming text; tool batches settle first). `/queue <msg>` adds a follow-up. On stop, pending messages return to the editor.
- **Goals & schedules:** `/goal` tracks cumulative step/token limits and wall-clock deadlines. `/cron` stores up to 50 local-time 5-field schedules per session (recurring schedules expire after 7 days); prompts dispatch only when idle outside plan/read-only/goal modes, coalescing missed runs.
- **Skills, prompts & instructions:** Skills load from `.theengine/skills`, `.agents/skills`, and `.claude/skills` (`<name>/SKILL.md`, project and home). Prompt templates load from `.theengine/prompts` and `$THEENGINE_HOME/prompts`. Project instructions load from `AGENTS.override.md`, `AGENTS.md`, `THEENGINE.md`, or `CLAUDE.md`.
- **Sessions & compaction:** Sessions persist as JSON snapshots under `$THEENGINE_HOME/sessions/<id>.json` with an adjacent `<id>.jsonl` mutation journal and single-writer lock. On restart, missing results are marked unknown and never auto-replayed. Context compacts automatically at 95% of `context_window` (285,000 tokens by default). Compaction can happen earlier to reserve space for output or when retrying after a provider context overflow.

## Coding evaluations

`make eval` exercises three temporary Go projects with scripted model replies. It checks a boundary condition, a cross-file rename and a missing helper. The harness compares formatted source against the expected edits and reports elapsed time, model steps, token counts, tool calls, repeated calls and available cost data.

To evaluate a real model, set `THEENGINE_EVAL_URL`, `THEENGINE_EVAL_MODEL` and optionally `THEENGINE_EVAL_KEY`, then run `make eval-live`. This sends synthetic project prompts to that endpoint and may incur charges. Each task has a ten-step limit and only native file inspection and editing tools. The harness never runs generated code. Equivalent implementations with different formatted source may fail the comparison.

## Architecture

```text
cmd/theengine/     CLI entrypoint, flags, and project trust prompt
internal/
  app/             Wiring, slash commands, system prompt, goals, schedules, delegation
  agent/           Turn loop, inference, tool execution, stop checks, compaction
  llm/             OpenAI-compatible Chat Completions + Responses streaming client
    llmtest/       Scripted fake SSE server for tests
  automation/      Goal budgets and cron scheduling
  orchestration/   Agent registry, mailboxes and task scheduling
  tools/           Shared Tool type and native tools (files, search, shell, jobs, web, undo)
  mcp/             MCP client (stdio + streamable HTTP)
  permissions/     Permission modes, allow/deny rules, approval prompts
  config/          Layered config loading and trust gating
  providers/       Saved connections, model catalogs and OS credential storage
  filelock/        Cross-process writer locks for Unix and Windows
  protect/         Sandbox policies and secret redaction
  session/         JSON snapshots, mutation journal, writer locks
  skills/          SKILL.md loader and skill tool
  ui/              Frontend interface, Status struct, and plain terminal UI
  tui/             Inline Bubble Tea frontend
  textutil/        Truncation, formatting, frontmatter, terminal, and @file helpers
```

The CLI selects a frontend and loads a session. `app` wires the model, tools, and permissions into `agent`, forwards structured events and status updates to the frontend, and checkpoints settled state. Native, MCP, and subagent tools share the same `Tool` type and run through the same turn loop.

## License

[MIT](LICENSE) © 2026 Aditya Anil Raut

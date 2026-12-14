# Pearl CLI

Pearl is a background agent task manager for the terminal. Queue coding jobs, close your terminal, and come back to saved transcripts, file diffs, and test results. Supports ChatGPT (Codex), Claude Code, and Antigravity (Gemini).

## Install

**macOS & Linux:**

```bash
curl -fsSL https://raw.githubusercontent.com/August-H/pearl-cli/main/install.sh | sh
```

**Windows (PowerShell):**

```powershell
irm https://raw.githubusercontent.com/August-H/pearl-cli/main/install.ps1 | iex
```

**From source** (requires Go and a C toolchain for SQLite/cgo):

```bash
make install
```

## Quick start

Sign in to a provider and pick a model:

```bash
pearl auth login chatgpt       # or: claude, antigravity
pearl model                    # pick a model across signed-in accounts
```

Launch the interactive dashboard:

```bash
pearl
```

The Inbox puts jobs waiting for input first. Use ↑/↓ to select a job, `r` to reply to a waiting job, or Enter to open its transcript. Press Esc to go back.

Press `:` to focus the command box, then type a command without the `pearl` prefix. Use ↑/↓ on an empty command line for history. To type `run`, `retry`, or `respond` while a question is selected, press `:` first so `r` doesn't open the reply editor.

Or run the same workflow directly from your shell:

```bash
pearl job "inspect this repository and fix the failing tests" -n "fix tests"
pearl run "fix tests"
pearl jobs
pearl jobs view "fix tests"
```

When an agent pauses for input (or after a job finishes), reply or follow up with:

```bash
pearl respond <job-id>
```

## Providers & harnesses

The model you pick in `pearl model` selects both the provider and its harness:

| Provider | Sign-in | Harness |
|---|---|---|
| Claude | `pearl auth login claude` | Installed `claude` CLI (`PEARL_CLAUDE_PATH`) |
| GPT | `pearl auth login chatgpt` | Installed `codex` CLI (`PEARL_CODEX_PATH`) |
| Gemini | `pearl auth login antigravity` | Antigravity CLI (`PEARL_ANTIGRAVITY_PATH`, downloaded automatically on login) |

Pearl does not bundle Codex or Claude Code—install them yourself if you use those models. For Gemini, `pearl auth login antigravity` (or `pearl auth login gemini`) uses an existing Antigravity CLI / T3 Code install or downloads Google's Antigravity CLI automatically. Check live plan limits with `pearl usage` or `pearl accounts`.

## Autonomous mode

For larger goals, start an orchestrator that plans work, dispatches parallel subagents (mixing any signed-in models), and merges verified changes:

```bash
pearl autonomous "audit the release, fix issues, and verify tests"
pearl autonomous --latest              # reattach to the last session
pearl autonomous --resume <session-id> # reattach to a specific session
```

In Git repositories, each subagent runs in an isolated Git worktree (`pearl/<job-id>`) and integrates through a serialized merge queue that rebases, runs tests, and fast-forward merges. Press `Esc` to detach without stopping the session.

## Commands

```bash
# Jobs
pearl job "<prompt>" [-n <name>] [-d | --workspace <path>] [--folder <name>]
pearl run [--detach] <job-id>
pearl jobs [--all]                     # list workspace (or all) jobs
pearl jobs view <job-id>               # inspect transcript, diffs, and tool calls
pearl respond <job-id>                 # answer a paused job or send a follow-up
pearl attach|cancel|retry <job-id>
pearl archive [--all]

# Folders & skills
pearl folder create <name> [--workspace <path>]
pearl folder [edit|remove <name>]
pearl skills [list|path]               # manage reusable Markdown skill files

# Auth, models, and usage
pearl auth login|logout <chatgpt|claude|antigravity>
pearl auth status                     # sign-ins, live plan limits, model and billing
pearl auth status <chatgpt|codex|claude|antigravity>
pearl auth accounts | pearl auth use <n>
pearl model [--list | --set <id>]
pearl usage [chatgpt|claude|antigravity]
pearl accounts

# Daemon & updates
pearl status
pearl daemon install|uninstall|start|stop|restart|run
pearl update [--check]
```

Pass `--workspace <path>` before a command to target another directory, and `--json` on `version`, `status`, `daemon status`, `jobs`, `jobs view`, or `archive` for scripting. Run `pearl help` or `<command> --help` for full flags.

## Daemon service

Run the daemon automatically at login (launchd on macOS, systemd user service on Linux):

```bash
pearl daemon install
pearl daemon restart
```

## Configuration & safety

Pearl stores its SQLite database, credentials, logs, and `settings.json` in your platform user config directory under `pearl/` (override with `PEARL_CONFIG_DIR` and `PEARL_SOCKET`). Repository-level settings are never loaded.

Key `settings.json` options (restart daemon after edits):

- `max_concurrency` — daemon-wide parallel job cap (default `1` on first run).
- `max_tokens` / `max_cost_usd` — global usage caps (`0` disables); `session_max_tokens`, `session_max_cost_usd`, and `max_session_jobs` bound autonomous sessions.
- `approved_workspace_roots` — restrict jobs to specific directory trees.
- `allowed_commands` — executables Pearl's built-in loop may run (disabled by default). Commands run in an OS sandbox (`sandbox-exec` on macOS, `bwrap` on Linux) with no network and a stripped environment (`allow_command_network`, `allow_unsandboxed_commands`, `allowed_command_env` to customize).
- `merge_check_command` — command array run after rebase before fast-forward merging autonomous worktrees.
- `outside_access` — how workspace-escape requests are handled: `review` (default), `ask`, or `deny`.

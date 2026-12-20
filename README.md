# Pearl CLI

Pearl is a background agent task manager for the terminal. Queue coding jobs, close your terminal, and come back to saved transcripts, file diffs, and test results. Supports ChatGPT (Codex), Claude Code, and Antigravity (Gemini).

## Install

Binary installs and `pearl update` require a current [GitHub CLI](https://cli.github.com/) authenticated to github.com (`gh auth login`). Installers also require curl (`curl.exe` on Windows). Pearl verifies GitHub's attestation for the platform checksum against the official repository, release workflow and tag, then checks the binary before replacement. Unattested releases are rejected, even with `--force`. Until the first attested release, build from source. These checks cover release assets, not the installer script itself; run only a script you trust.

**macOS & Linux:**

```bash
curl -q -fsSL --proto '=https' --proto-redir '=https' https://raw.githubusercontent.com/August-H/pearl-cli/main/install.sh | sh
```

**Windows (PowerShell):**

```powershell
irm https://raw.githubusercontent.com/August-H/pearl-cli/main/install.ps1 | iex
```

**From source**

Install stable Rust with Cargo, Go (see `go.mod`), and a C compiler for SQLite/cgo. Build this branch locally to try the Rust client. The installation scripts above fetch the latest published release.

```bash
make install
```

## Rust client and background engine

`make release` builds `target/release/pearl`. The command parser, terminal UI, HTTP client, event stream, JSON exports, model picker, skills, service registration and autonomous session UI are Rust. The default binary embeds the Go engine for daemon work, SQLite, agent execution and sandboxing, provider sign-in and live requests, and verified updates. Existing workspaces and running Pearl daemons use the same socket API. The original Go client remains available for regression tests.

When the engine is needed, Pearl stores a versioned executable in the private `runtime/` subdirectory of the config directory. It checks the cached file against the digest embedded at build time. A running daemon keeps its own version until restarted.

To build just the Rust client without a Go toolchain, run `cargo build --release --locked --no-default-features`. It works with an existing daemon. Starting a daemon or using other engine-backed operations requires a matching `pearl-engine` executable beside the client. Build that helper separately with `go build -trimpath -o target/release/pearl-engine ./cmd/pearl-engine` if needed.

`make test` runs the Rust unit tests and the Go suites, using the Rust executable for end-to-end CLI tests. The [memory benchmark](benchmarks/README.md) compares client peak RSS with the original Go build. Large JSON exports use an anonymous temporary file after 128 KiB so an incomplete result never reaches stdout on a daemon error.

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

In Git repositories each subagent works in a separate Git worktree (`pearl/<job-id>`). **Configure a trusted `merge_check_command` before starting** if you want automatic integration. The queue rebases when needed and requires a fresh successful check of the candidate commit before every fast-forward. Missing configuration, an unavailable sandbox or an unsuccessful check prevents integration and preserves the branch. Press `Esc` to detach without stopping the session.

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
pearl folder [list] [--search <text>] [--json]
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

Pass `--workspace <path>` before a command to target another directory, and `--json` on `version`, `status`, `daemon status`, `jobs`, `jobs view`, `folder list`, or `archive` for scripting. Run `pearl help` or `<command> --help` for full flags.

`pearl folder list --search docs` finds saved folders across all workspaces whose name or directory contains `docs`, ignoring case. Add `--json` to get an array with `name`, the full `workspace_root`, `created_at`, and the number of unarchived jobs in `job_count`. An empty result is `[]`. JSON queries require a running daemon.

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
- `approved_workspace_roots` — restrict where jobs may start. An empty list adds no project allowlist.
- `allowed_commands` — executables the built-in loop may run (none by default). `allowed_command_env` adds environment names for these commands and merge checks, not provider CLIs.
- `merge_check_command` — a separate executable and argument array in user settings, e.g. `"merge_check_command": ["go", "test", "./..."]`. Use a trusted absolute executable path or a name on a trusted PATH. Pearl does not replay model-reported checks. This setting applies across projects; prefer an independent checker when repository code is not trusted.
- `outside_access` — built-in file requests only: `review` (default, model review), `ask` (human approval for that request only), or `deny`. Old grants without matching policy metadata require fresh approval.

### Execution boundaries

Built-in commands and merge checks use `sandbox-exec` on macOS or Bubblewrap (`bwrap`) on Linux. They get a disposable home, temporary directory and caches, workspace access, and selected system/toolchain reads. Built-in commands also get approved writable paths. Host networking, including loopback, is off unless `allow_command_network` is true. Use vendored dependencies for offline checks. `allow_unsandboxed_commands` permits built-in commands and Antigravity to run without isolation when the OS sandbox is unavailable. It **never** applies to merge checks; automatic integration is unavailable on Windows.

The run stream shows the requested policy. External providers are trusted programs with their own sign-in and model connection. Pearl's built-in command allowlist does not control them.

| Runner | Tool policy |
| --- | --- |
| Codex | Requests a workspace profile with protected paths, read access to loaded skills, private temporary storage, no command networking, web search, delegation or approval escalation. Requires a CLI supporting permission profiles. |
| Claude Code | Requests file tools and task tracking only, plus web tools if networking is enabled. No Bash or native delegation. Pearl restricts file approval requests to the workspace and individual read-only Markdown skills. |
| Antigravity | Jobs and planning require `allow_command_network: true` because the server and its tools share networking. The server receives a temporary copy of its own sign-in, not the persistent profile. Changes to that copy are discarded; session resumption or token rotation may require signing in again. Pearl denies explicit execution requests and applies the same file callback rules as for Claude. |

Provider enforcement varies by version and OS. A worktree is not a process sandbox. For untrusted repositories, use a disposable VM without host credentials, independent network restrictions and independent CI.

# pearl-cli Security Audit — December 2026

## Follow-up: command isolation, permissions and distribution

- Built-in commands and merge checks now use private scratch storage, default-off networking including loopback, and narrower filesystem policies. Linux masks existing protected workspace entries and sockets at launch; this is not a continuous name filter or a guarantee against concurrent changes.
- Codex receives a restricted permission profile. Claude jobs have an explicit tool list without Bash or delegation. Claude and Antigravity file callbacks reject ordinary outside paths. Antigravity requires network opt-in and uses a disposable profile containing its sign-in. The server and its subprocesses must be trusted with that copy.
- Built-in human approvals are bound to the pending request. Tool records remain distinct from user input across history rebuilding. The merge queue requires an explicit sandboxed check before every fast-forward and stops on incomplete conflict-marker inspections.
- The release workflow builds with read-only permissions, then attests the checksum manifests and publishes from a separate job. Repository maintainers must enable GitHub artifact attestations and protect release tags and workflow changes. Installers and self-update require a matching GitHub-hosted workflow, tag and checksum. Existing unsigned assets do not qualify.

## Follow-up: provider and daemon hardening

The findings and counts below are the original audit snapshot, not a count of open issues. This follow-up covers these controls:

- **Provider startup (L2-01, L2-03, L2-13):** Claude jobs, orchestration, and model queries use user settings only, disable hooks, and request strict MCP configuration. Provider processes receive allowlisted environments. Claude and Codex reject option-like model and session arguments. Codex jobs use process-group cleanup.
- **File access (L1-08, L1-09, L2-02, L2-05, L2-06):** Pearl creates private skill directories and reads skills through bounded, link-rejecting file operations. Antigravity file reads use the checked canonical path. Recursive search requests cannot cover protected credential directories. Claude file requests must identify the expected target unambiguously.
- **Permissions (L2-07):** Pearl declines explicit Antigravity execution and unknown-tool approval requests. Network requests require `allow_command_network`. File approvals check nested targets. These checks apply when the provider asks for permission; they do not isolate the provider's own network connection or replace an OS sandbox.
- **Input limits (L2-14):** Provider stdout messages are limited to 16 MiB per line. The daemon limits request bodies to 2 MiB, requires a single JSON value for JSON endpoints, and sets read and idle timeouts.
- **Linux isolation (L1-02, partial):** Bubblewrap starts a new session, isolates IPC, and drops capabilities. This does not isolate all host Unix sockets.

## Original findings

Seven parallel auditors each reviewed one layer of the codebase line by line. Every finding below was checked against the code and its callers.

| Layer | Scope | Critical | High | Medium | Low/Info |
|---|---|---:|---:|---:|---:|
| L1 | `agent/`, `agent_functions/` (sandbox, tools, skills) | 2 | 4 | 3 | 4 |
| L2 | `internal/daemon/` (IPC, orchestrator, external harnesses) | 2 | 6 | 7 | 1 |
| L3 | `internal/chatgpt/`, `pearlpaths/`, `filelock/` | 0 | 0 | 5 | 4 |
| L4 | `internal/store/`, `resource/`, `verification/`, `goal/` | 0 | 1 | 5 | 3 |
| L5 | `internal/workspacepath/`, `workspacechanges/`, `worktree/` | 1 | 4 | 4 | 1 |
| L6 | `cmd/pearl/`, `cli/` (self-update, TUI, client) | 0 | 3 | 3 | 4 |
| L7 | CI/CD, installers, deps, build | 0 | 3 | 5 | 5 |
| **Total** | | **5** | **21** | **32** | **22** |

## Critical

- **L1-01 — macOS Seatbelt profile is `(allow default)`.** It does not block Mach IPC (launchd, securityd, pasteboard), Unix sockets (including `pearl.sock`), DNS exfiltration, or inbound binds. `agent/command_sandbox.go`
- **L1-02 — Linux bwrap exposes host Unix sockets.** Through `--ro-bind / /` and the shared `/tmp`, commands can reach the D-Bus user session, Docker, ssh-agent, and the Pearl socket. It also lacks `--new-session`, `--unshare-ipc`, and `--cap-drop ALL`. `agent/command_sandbox.go`
- **L2-01 — Claude runs hooks and MCP servers unsandboxed.** The Claude runner and orchestrator omit `disableAllHooks` and `--strict-mcp-config` and run in the workspace. Repo or agent-written `.claude/settings.json` hooks and `.mcp.json` servers then run on the host outside the sandbox. `internal/daemon/claude.go`, `orchestrator.go`
- **L2-02 — Antigravity `fs/read_text_file` re-canonicalizes after its policy check (TOCTOU).** A sandboxed agent can swap a symlink in `/tmp` between check and read, and the unsandboxed daemon then returns denied credential files. `internal/daemon/antigravity.go`
- **L5-01 — Repo `.git/config` drivers still run.** Custom filter/merge/diff drivers, gpg signing, and a rewritten worktree `.git` gitfile all execute when the unsandboxed daemon runs git (`worktree add`, `add -A`, `commit`, `rebase`). The current `-c` blocklist misses them. `internal/worktree/`

## High

- **L1-03:** Workspace `.git/` and `.env*` are read-write inside the command sandbox, which allows hook planting and secret reads.
- **L1-04:** Host `/tmp`, `~/.cache`, `~/Library/Caches`, and the `/var/folders/...` parent are sandbox-writable, which allows persistent cache poisoning.
- **L1-05:** `clearResponsesHistory` turns tool output into `user` messages, which then reach the outside-access reviewer's trusted `<user_task>`. Untrusted fields can also inject XML delimiters.
- **L1-06 / L2-08 / L4-01:** Merge verification re-runs agent-recorded `VerificationCommand` strings that were flattened unquoted. Absolute-path binaries and flags like `-exec`, `-C`, and `-f` are allowed, and `allowed_commands` is never checked.
- **L2-03:** Claude, Antigravity, and Codex usage subprocesses inherit the daemon's full environment through a denylist rather than `SafeCommandEnvironment`.
- **L2-04:** The Antigravity OAuth refresh token lives in a writable profile inside a network-enabled sandbox, and `~/.gemini` and `~/.claude*` are missing from `DeniedRoots()`.
- **L2-05:** `agentMayRead` permits ancestors of denied roots, so `Grep`/`Glob` with `path=$HOME` can search into `~/.ssh` and `~/.aws`.
- **L2-06:** In the `NotebookEdit` check, the `file_path` value is validated and `notebook_path` is ignored.
- **L2-07:** The Antigravity permission handler fails open for `execute`, network, unknown, and nested-path tools.
- **L4-01:** See L1-06.
- **L5-02:** Conflict excerpt and marker scans call `os.ReadFile`, which follows symlinks, reads hard links, FIFOs, and `/dev/zero`, and loads whole files before the size check. Secrets can end up in LLM prompts, the daemon can run out of memory, and the merge lock can deadlock.
- **L5-03:** Worktrees sit in the sandbox-writable cache directory, and `cleanupLocked` calls `os.RemoveAll` on unvalidated paths, including paths reached through symlinks.
- **L5-04:** `canonicalOrClean` does not resolve dangling symlinks, so they bypass `Denied` and `WriteDenied`. On Windows, `Canonical` opens with `GENERIC_READ`.
- **L5-05:** In non-git workspaces, a FIFO at `.gitignore` or `.pearlignore`, or one swapped in mid-capture, hangs `Capture` permanently, including daemon startup recovery.
- **L6-01:** Self-update checks only a SHA-256 hash served from the same origin as the binary. There is no signature, and download and redirect hosts are not allowlisted.
- **L6-02:** `TIOCSTI` / `WriteConsoleInputW` preloading injects job and folder names into the user's shell with only whitespace and quote escaping, so `;`, `$()`, and backticks pass through.
- **L6-03:** Raw agent, skill, and remote text reaches the terminal, allowing ANSI, OSC 52 (clipboard), and OSC 8 escape injection in `attach`/`run`, `skills`, `respond`, and the TUIs.
- **L7-01:** Actions are pinned to mutable tags (including `softprops/action-gh-release` running with `contents: write`), and `golangci-lint` and `govulncheck` are installed at `@latest`.
- **L7-02:** Releases have no signing and no SLSA provenance.
- **L7-03:** The installers do not enforce HTTPS or TLS 1.2+, and `curl -L` will follow a downgrade.

## Medium

- **L1-07:** Outside-access grants bypass `.git`/`.env` protection when the grant base itself is inside `.git`.
- **L1-08:** `EnsureSkillsDirectory` creates the config directory with mode `0755`.
- **L1-09:** Skills follow symlinks, read FIFOs without a size bound, and apply no cap to `name` in the system prompt.
- **L2-09:** Claude's auto-allowed sandboxed Bash can read `.env*` and write `.git/hooks`.
- **L2-10:** The Unix socket exists with umask permissions before `chmod`, peer UID is never checked, and a socket outside the config directory is not denied to sandboxes.
- **L2-11:** API requests can raise the autonomous session job, token, and cost limits above the values in `settings.json`.
- **L2-12:** Cancelling a job or session at the moment it is claimed or started can be lost.
- **L2-13:** The Codex runner does not use a process group, positional `threadID` and model values are not validated against flag injection, and on Windows denied roots are not enforced.
- **L2-14:** CLI stream readers use unbounded `ReadBytes('\n')`, `/v1/archive` is unbounded, and the server has no `IdleTimeout` or `MaxBytesReader`.
- **L2-15:** Subagent output reaches the orchestrator prompt without framing, and the orchestrator can answer human-only approval prompts.
- **L3-01:** The config directory, credential file, and lock file are symlink-followed, and permissions and sizes go unverified.
- **L3-02:** On Windows, credentials have no owner-only ACL.
- **L3-03:** The OAuth URL appears in argv, and an unverified `client_id` is persisted before the token exchange.
- **L3-04:** `PEARL_SOCKET` is not validated, can be relative, and is not denied to sandboxes.
- **L3-05:** The SSE parser accumulates memory without bound, and the proxy has no concurrency cap or idle timeout.
- **L4-02:** The SQLite DSN is built by string concatenation, so `?`, `#`, or `%` in the path can inject parameters.
- **L4-03:** The DB, WAL, and SHM files are created with umask permissions before `chmod`, and symlinks are followed.
- **L4-04:** `UsageReader` drops usage on lines over 1 MiB and latches on the first empty usage object, which bypasses budgets.
- **L4-05:** Verification can be spoofed with `PATH=`, `cd /tmp`, `--collect-only`, `./pytest`, and similar.
- **L4-06:** Queries are uncapped, the database grows without bound, and there is no hard delete or `secure_delete`.
- **L5-06:** Between `Resolve` and `os.Root` open there is a TOCTOU window that allows intra-root symlinks into `.git`/`.env`.
- **L5-07:** `Integrate` verifies `HEAD` but fast-forwards the bare branch name, and `--` terminators are missing.
- **L5-08:** On Windows, 8.3 short names (`GIT~1`), ADS, and trailing dots bypass protected-segment checks.
- **L5-09:** On macOS, NFC/NFD Unicode differences bypass `containsFold`.
- **L6-04:** On Linux, the daemon restarted after an update runs the old binary, because `/proc/self/exe` now points to `.old`.
- **L6-05:** `selfupdate` stages the new binary at a predictable path without `O_EXCL` and leaves a `.old` binary behind.
- **L6-06:** `fmt.Fprintf(row+"%s")` means a job ID like `%999999999s` can exhaust memory in `pearl jobs`.
- **L7-04:** `release.yml` grants `contents: write` workflow-wide, leaves checkout credentials persisted, and publishes non-atomically.
- **L7-05:** If no hashing tool is present, `install.sh` fails open, and an empty `.sha256` file passes the check.
- **L7-06:** Git tags are expanded unquoted in the `Makefile` shell, allowing ldflags injection.
- **L7-07:** The bundled SQLite is 3.46.1, which has known CVEs, and `govulncheck` does not scan CGo code.
- **L7-08:** `ci_summary.go` allows workflow-command injection through `\r` and markdown injection.

## Low / Info

L1-10 (outside-access policy fails open on read errors), L1-11 (`OnlyTools` runs can still call `request_user_input`), L1-12 (a nil env slice inherits the full environment, and missing config panics), L1-13 (junctions don't return `SkipDir`), L2-16 (late workspace re-validation), L3-06 (proxy budget bypass on lines over 1 MiB, and nested namespace tools are not checked), L3-07 (no `Host` header validation or timeouts), L3-08 (logout holds the lock during network I/O, and `EINTR` is not retried), L3-09 (`IDToken` persisted, nil-client panic, JWT edge cases), L4-07 (`RetryJob` TOCTOU), L4-08 (`\` and `:` allowed in names), L4-09 (`goal` has no containment check), L5-10 (a `chmod 000` file aborts the change report), L6-07 (unbounded client decoding and no timeouts), L6-08 (PowerShell `-Command` concatenation), L6-09 (unvalidated URL/folder openers and cache reads), L6-10 (systemd `%` specifiers), L7-09 (MotW stripped and `REG_EXPAND_SZ` flattened), L7-10 (`install.sh` trap and `--` issues), L7-11 (`selfupdate` staging file), L7-12 (no `gosec`/`errcheck`/`bidichk`), L7-13 (release timeout and `.gitignore`).

## Controls verified solid

- All SQL is parameterized.
- OAuth uses PKCE S256 and 256-bit state and nonce, with RS256 JWKS verification.
- The ChatGPT transport refuses redirects. Update and Antigravity downloads permit bounded HTTPS redirects.
- `os.Root`-based file tools reject hard links and write atomically.
- No shell is invoked for `run_command`.
- Repo-local `settings.json` is never trusted.
- Codex credentials are isolated behind an authenticated loopback proxy.
- CI and benchmark workflows are read-only, with no `pull_request_target`.

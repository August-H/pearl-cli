mod api;
mod autonomous;
mod engine;
mod jobs;
mod providers;
mod service;
mod skills;
mod ui;
#[cfg(windows)]
mod windows_acl;

use anyhow::{Context, Result, bail, ensure};
use engine::{compat, compat_command, config_dir, ensure_config, ensure_running, socket_path};
use serde_json::{Value, json};
use std::{
    env,
    io::{self, IsTerminal, Write},
    path::PathBuf,
    process::ExitCode,
};

const COMMANDS: &[(&str, &str, &str)] = &[
    (
        "job",
        "\"prompt\" [-n name] [-f folder | -d | --workspace path]",
        "Create a pending job",
    ),
    (
        "run",
        "[--detach] <job-id>",
        "Start a pending or finished job",
    ),
    (
        "jobs",
        "[--all] [--json] [view <job-id>]",
        "List jobs or inspect a transcript, tools and diffs",
    ),
    ("archive", "[--all] [--json]", "List archived jobs"),
    ("attach", "<job-id>", "Stream a job's output"),
    (
        "respond",
        "[--detach] [job-id]",
        "Answer a question or follow up, optionally via stdin",
    ),
    ("cancel", "<job-id>", "Cancel a job"),
    (
        "retry",
        "<job-id>",
        "Retry a finished job and stream its output",
    ),
    ("dashboard", "", "Open the interactive inbox"),
    (
        "autonomous",
        "[\"goal\"] [--workspace path] | --latest | --resume <id> | --status [--resume <id>] [--json]",
        "Start, resume or inspect an autonomous session",
    ),
    (
        "folder",
        "[list] [--search text] [--json] | create <name> [-d | --workspace path] | edit <name> [--workspace path] | remove <name>",
        "Manage saved workspaces",
    ),
    (
        "skills",
        "[open | list | show <name> | path]",
        "Discover reusable Markdown skills",
    ),
    (
        "auth",
        "login|logout <chatgpt|claude|antigravity> | status [provider] | accounts | use <id>",
        "Manage provider connections",
    ),
    (
        "model",
        "[--list | --set <model-id>] [--search <query>] [--refresh]",
        "Browse or change models",
    ),
    ("accounts", "", "List signed-in accounts and limits"),
    ("usage", "[chatgpt|claude|antigravity]", "Check plan limits"),
    ("status", "[--json]", "Show daemon and queue status"),
    (
        "daemon",
        "<run|start|stop|restart|status|install|uninstall>",
        "Manage the background service",
    ),
    ("version", "[--json]", "Show version and build information"),
    (
        "update",
        "[--check] [--force]",
        "Check or install a verified release",
    ),
];

fn help(args: &[String]) -> Result<()> {
    if args.is_empty() {
        println!("Pearl CLI\n\nUsage: pearl [--workspace <path>] [command]\n");
        for (cmd, _, desc) in COMMANDS {
            println!("  {cmd:12} {desc}");
        }
        println!(
            "\nRun pearl with no arguments to open the inbox. Use pearl help <command> for flags."
        );
        return Ok(());
    }
    let name = match args[0].as_str() {
        "skill" => "skills",
        "folders" => "folder",
        other => other,
    };
    let Some((_, usage, desc)) = COMMANDS.iter().find(|(cmd, _, _)| *cmd == name) else {
        bail!("Usage: pearl help [command]");
    };
    ensure!(args.len() <= 2, "Usage: pearl help [command]");
    match (name, args.get(1).map(String::as_str)) {
        ("jobs", Some("view")) => println!("Usage: pearl jobs view <job-id> [--json]"),
        (
            "daemon",
            Some(
                action
                @ ("run" | "start" | "stop" | "restart" | "status" | "install" | "uninstall"),
            ),
        ) => println!(
            "Usage: pearl daemon {action}{}",
            if action == "status" { " [--json]" } else { "" }
        ),
        _ => println!("Usage: pearl {name} {usage}\n\n{desc}"),
    }
    match name {
        "auth" => {
            println!("  Login options include --no-browser, --new-account and --account <n>.")
        }
        "job" => println!(
            "  -n, --name <id>     Use up to 20 characters\n  -f, --folder <name> Use the folder's workspace\n  -d, --directory     Choose a directory interactively"
        ),
        "autonomous" => println!(
            "  --max-jobs N  --max-tokens N  --max-cost-usd USD\n  Zero uses the configured limit."
        ),
        "respond" => println!(
            "Omit the ID when exactly one job is waiting in this workspace. Piped responses can span multiple lines, up to 1 MiB."
        ),
        "skills" => println!("Add <name>.md or <name>/SKILL.md under the skills directory."),
        _ => {}
    }
    Ok(())
}

fn clean(s: &str) -> String {
    s.chars()
        .filter(|&c| !c.is_control() || matches!(c, '\n' | '\t'))
        .collect()
}

fn text<'a>(value: &'a Value, key: &str) -> &'a str {
    value[key].as_str().unwrap_or_default()
}

fn print_json(value: &Value) -> Result<()> {
    let mut out = io::BufWriter::new(io::stdout().lock());
    serde_json::to_writer(&mut out, value)?;
    writeln!(out)?;
    out.flush()?;
    Ok(())
}

fn workspace(s: &str) -> Result<PathBuf> {
    ensure!(!s.trim().is_empty(), "missing workspace directory");
    let path = if s == "~" || s.starts_with("~/") {
        env::home_dir()
            .context("cannot resolve home directory")?
            .join(s.trim_start_matches('~').trim_start_matches('/'))
    } else {
        PathBuf::from(s)
    };
    let path = path
        .canonicalize()
        .with_context(|| format!("cannot open workspace {s:?}"))?;
    ensure!(path.is_dir(), "expected a workspace directory");
    Ok(path)
}

// Split flags around positional prompts without re-tokenizing shell arguments.
// '--' leaves every following argument untouched, including literal flag names.
#[derive(Default)]
struct Flags {
    positionals: Vec<String>,
    values: std::collections::HashMap<String, String>,
}

impl Flags {
    fn parse(args: &[String], switches: &[&str], valued: &[&str]) -> Result<Self> {
        let mut flags = Self::default();
        let mut iter = args.iter();
        while let Some(arg) = iter.next() {
            if arg == "--" {
                flags.positionals.extend(iter.cloned());
                break;
            }
            if !arg.starts_with('-') || arg == "-" {
                flags.positionals.push(arg.clone());
                continue;
            }
            let (name, attached) = arg
                .split_once('=')
                .map_or((arg.as_str(), None), |(k, v)| (k, Some(v)));
            let name = match name {
                "-n" => "--name",
                "-d" => "--directory",
                "-f" => "--folder",
                _ => name,
            };
            let value = if switches.contains(&name) && attached.is_none() {
                ""
            } else if valued.contains(&name) {
                attached
                    .or_else(|| iter.next().map(String::as_str))
                    .filter(|v| !v.trim().is_empty())
                    .with_context(|| format!("Usage: missing value for {name}"))?
            } else {
                bail!("Usage: unexpected flag {arg:?}");
            };
            flags.values.insert(name.to_owned(), value.to_owned());
        }
        Ok(flags)
    }

    fn get(&self, name: &str) -> Option<&str> {
        self.values.get(name).map(String::as_str)
    }
    fn has(&self, name: &str) -> bool {
        self.values.contains_key(name)
    }
    fn joined(&self) -> String {
        self.positionals.join(" ").trim().to_string()
    }
}

fn dispatch(mut args: Vec<String>, as_json: &mut bool) -> Result<()> {
    if args.first().is_some_and(|a| a == "--workspace") {
        let dir = args
            .get(1)
            .context("Usage: pearl --workspace <path> [command]")?;
        env::set_current_dir(workspace(dir)?)?;
        args.drain(..2);
    }
    if args.first().is_some_and(|s| s == "help") {
        return help(&args[1..]);
    }
    if let Some(i) = args
        .iter()
        .take_while(|s| s.as_str() != "--")
        .position(|s| matches!(s.as_str(), "-h" | "--help" | "-help"))
    {
        return help(&args[..i.min(2)]);
    }
    if matches!(
        args.first().map(String::as_str),
        Some(
            "--json"
                | "version"
                | "status"
                | "jobs"
                | "archive"
                | "folder"
                | "folders"
                | "autonomous"
                | "daemon"
        )
    ) {
        let mut parse = true;
        args.retain(|s| {
            if s == "--" {
                parse = false;
            }
            if parse && s == "--json" {
                *as_json = true;
                return false;
            }
            true
        });
    }
    let cmd = args.first().map(String::as_str).unwrap_or("dashboard");
    let rest = args.get(1..).unwrap_or_default();
    if *as_json {
        ensure!(
            matches!(
                cmd,
                "version" | "status" | "jobs" | "archive" | "folder" | "folders" | "autonomous"
            ) || (cmd == "daemon" && rest == ["status"]),
            "--json requires an inspection command"
        );
    }
    match cmd {
        "version" | "-v" | "--version" => {
            ensure!(rest.is_empty(), "Usage: pearl version [--json]");
            let (version, commit, date) = (
                env!("PEARL_VERSION"),
                env!("PEARL_COMMIT"),
                env!("PEARL_DATE"),
            );
            if *as_json {
                return print_json(&json!({"version":version,"commit":commit,"date":date}));
            }
            println!("pearl version {version}");
            if commit != "none" {
                println!("commit {commit}, built {date}");
            }
            Ok(())
        }
        "status" if rest.is_empty() => engine::status(*as_json),
        "daemon" if *as_json => engine::status(true),
        "daemon" => engine::daemon(&args),
        "job" => jobs::create(rest),
        "jobs" | "archive" => jobs::list(rest, cmd == "archive", *as_json),
        "folder" | "folders" => jobs::folder(rest, *as_json),
        "attach" | "cancel" | "retry" | "run" | "respond" => jobs::action(cmd, rest),
        "skill" | "skills" => skills::run(rest),
        "model" | "auth" | "accounts" | "usage" => providers::run(&args),
        "autonomous" => autonomous::run(rest, *as_json),
        "update" => Flags::parse(rest, &["--check", "--force"], &[]).and_then(|flags| {
            ensure!(
                flags.positionals.is_empty(),
                "Usage: pearl update [--check] [--force]"
            );
            compat(&args)
        }),
        "dashboard" if rest.is_empty() => {
            ensure!(
                io::stdin().is_terminal() && io::stdout().is_terminal(),
                "dashboard requires an interactive terminal"
            );
            if engine::startup_update()? {
                return Ok(());
            }
            ensure_running()?;
            ui::dashboard()
        }
        _ => bail!("Usage: invalid command {cmd:?}. Run `pearl help` for commands."),
    }
}

fn main() -> ExitCode {
    let mut as_json = false;
    match dispatch(env::args().skip(1).collect(), &mut as_json) {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            let msg = clean(&format!("{err:#}"));
            if as_json {
                eprintln!("{}", json!({"error":msg}));
            } else {
                eprintln!("{msg}");
            }
            if !as_json && msg.starts_with("Usage:") {
                ExitCode::from(2)
            } else {
                ExitCode::FAILURE
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn prompt_remains_literal_after_separator() {
        let args = ["-n=some job", "before", "--", "--help", "--json", "-f"].map(String::from);
        let parsed = Flags::parse(&args, &[], &["--name"]).unwrap();
        assert_eq!(parsed.get("--name"), Some("some job"));
        assert_eq!(parsed.joined(), "before --help --json -f");
    }
}

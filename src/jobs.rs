use crate::{Flags, api, clean, ensure_running, print_json, text, ui, workspace};
use anyhow::{Context, Result, bail, ensure};
use serde::Deserialize;
use serde_json::{Value, json};
use std::{
    collections::HashMap,
    env,
    io::{self, IsTerminal, Read, Write},
    path::PathBuf,
};

fn check_name(s: &str, max: usize) -> Result<()> {
    ensure!(
        !s.is_empty()
            && !s.starts_with('-')
            && !matches!(s, "." | "..")
            && s.chars().count() <= max
            && !s.contains(['/', '\\', ':'])
            && !s.contains(char::is_control),
        "invalid name {s:?}, use 1–{max} characters without slashes, colons, control characters or a leading hyphen"
    );
    Ok(())
}

fn directory(flags: &Flags, edit: bool) -> Result<PathBuf> {
    match (flags.has("--directory"), flags.get("--workspace")) {
        (true, Some(_)) => bail!("use either --directory or --workspace"),
        (_, Some(s)) => workspace(s),
        (true, None) => ui::pick_dir(),
        (false, None) if edit => ui::pick_dir(),
        _ => Ok(env::current_dir()?),
    }
}

pub fn create(args: &[String]) -> Result<()> {
    let flags = Flags::parse(
        args,
        &["--directory"],
        &["--workspace", "--name", "--folder"],
    )?;
    let prompt = flags.joined();
    ensure!(
        !prompt.is_empty(),
        "Usage: pearl job \"prompt\" [-n name] [-f folder | -d | --workspace path]"
    );
    let mut body = json!({"prompt":prompt});
    if let Some(name) = flags.get("--name") {
        check_name(name.trim(), 20)?;
        body["name"] = json!(name.trim());
    }
    if let Some(folder) = flags.get("--folder") {
        ensure!(
            !flags.has("--workspace") && !flags.has("--directory"),
            "a folder sets the directory, drop --directory or --workspace"
        );
        check_name(folder.trim(), 40)?;
        body["folder"] = json!(folder.trim());
    } else {
        body["workspace_root"] = json!(directory(&flags, false)?);
    }
    ensure_running()?;
    let job = api::post("/v1/jobs", body)?;
    for (label, key) in [
        ("Job", "id"),
        ("Folder", "folder"),
        ("Directory", "workspace_root"),
        ("Harness", "harness"),
    ] {
        if let Some(s) = job[key].as_str().filter(|s| !s.is_empty()) {
            println!("{label}: {}", clean(s));
        }
    }
    Ok(())
}

pub fn list(args: &[String], archive: bool, json: bool) -> Result<()> {
    let flags = Flags::parse(args, &["--all"], &[])?;
    let all = flags.has("--all");
    match flags.positionals.as_slice() {
        [] if json => api::print_jobs(archive, all),
        [] => {
            ensure_running()?;
            ui::jobs(archive, all)
        }
        [action, id] if action == "view" && !archive => {
            check_name(id, 20)?;
            if json {
                api::print_details(id)
            } else {
                ensure_running()?;
                ui::details(id)
            }
        }
        _ => bail!(
            "Usage: pearl jobs [--all] [--json] [view <job-id>] or pearl archive [--all] [--json]"
        ),
    }
}

pub fn folder(args: &[String], json: bool) -> Result<()> {
    let action = args.first().map(String::as_str).unwrap_or("list");
    if matches!(action, "list" | "ls") || action.starts_with("--search") {
        let tail = if action.starts_with("--search") {
            args
        } else {
            args.get(1..).unwrap_or_default()
        };
        let flags = Flags::parse(tail, &[], &["--search"])?;
        ensure!(
            flags.positionals.is_empty(),
            "Usage: pearl folder list [--search text] [--json]"
        );
        if !json {
            ensure_running()?;
        }
        return folder_list(flags.get("--search").unwrap_or("").trim(), json);
    }
    let remove = matches!(action, "remove" | "rm" | "delete");
    ensure!(
        !json && (remove || matches!(action, "create" | "edit" | "new")),
        "Usage: pearl folder [list|create|edit|remove]"
    );
    let flags = if remove {
        Flags::parse(&args[1..], &[], &[])?
    } else {
        Flags::parse(&args[1..], &["--directory"], &["--workspace"])?
    };
    let name = flags.joined();
    check_name(&name, 40)?;
    let path = format!("/v1/folders/{}", api::encode(&name));
    if remove {
        ensure_running()?;
        api::delete(&path)?;
        println!("Removed folder {name}. Jobs were kept.");
    } else {
        let root = directory(&flags, action == "edit")?;
        ensure_running()?;
        let item = if action == "edit" {
            api::patch(&path, json!({"workspace_root":root}))?
        } else {
            api::post("/v1/folders", json!({"workspace_root":root,"name":name}))?
        };
        println!(
            "Folder: {name}\nDirectory: {}",
            clean(text(&item, "workspace_root"))
        );
    }
    Ok(())
}

fn folder_list(search: &str, json: bool) -> Result<()> {
    #[derive(Deserialize)]
    struct Membership {
        #[serde(default)]
        folder: String,
    }
    let query = search.to_lowercase();
    let mut rows = match api::get("/v1/folders")? {
        Value::Array(rows) => rows,
        Value::Null => Vec::new(),
        _ => bail!("invalid folder list"),
    };
    rows.retain(|f| {
        ["name", "workspace_root"]
            .iter()
            .any(|key| text(f, key).to_lowercase().contains(&query))
    });
    if !rows.is_empty() {
        let mut counts = HashMap::<String, u64>::new();
        api::each_job(false, true, true, |raw| {
            let job: Membership = serde_json::from_str(raw)?;
            if !job.folder.is_empty() {
                *counts.entry(job.folder).or_default() += 1;
            }
            Ok(())
        })?;
        for f in &mut rows {
            f["job_count"] = json!(counts.get(text(f, "name")).copied().unwrap_or_default());
        }
    }
    if json {
        return print_json(&Value::Array(rows));
    }
    if rows.is_empty() {
        println!("No matching folders. Create one with `pearl folder create <name>`.");
    } else {
        let width = rows
            .iter()
            .map(|f| text(f, "name").chars().count())
            .max()
            .unwrap_or(0)
            .max(6);
        println!("{:width$}  JOBS  DIRECTORY", "FOLDER");
        for row in rows {
            println!(
                "{:width$}  {:4}  {}",
                clean(text(&row, "name")),
                row["job_count"],
                clean(text(&row, "workspace_root"))
            );
        }
    }
    Ok(())
}

fn waiting_id() -> Result<String> {
    let mut ids = api::waiting_ids(false)?.into_iter();
    let id = ids
        .next()
        .context("no jobs waiting in this workspace, specify a job ID to follow up")?;
    ensure!(
        ids.next().is_none(),
        "multiple jobs are waiting, specify a job ID"
    );
    Ok(id)
}

fn read_answer(mut stream: impl Read) -> Result<String> {
    let mut s = String::new();
    stream.by_ref().take((1 << 20) + 1).read_to_string(&mut s)?;
    ensure!(s.len() <= 1 << 20, "answer exceeds 1 MiB");
    ensure!(!s.trim().is_empty(), "answer cannot be empty");
    Ok(s.trim().to_owned())
}

fn response(job: &Value, detach: bool) -> Result<Option<String>> {
    ensure!(job["archived_at"].is_null(), "job is archived");
    let status = text(job, "status");
    ensure!(
        matches!(
            status,
            "completed" | "failed" | "cancelled" | "waiting_input" | "interrupted"
        ),
        "wait until the job needs input or finishes"
    );
    if io::stdin().is_terminal() {
        return ui::response(job);
    }
    if !detach {
        println!("Job: {}", clean(text(job, "id")));
        if status == "waiting_input" {
            println!("{}", clean(text(job, "question")));
        } else {
            println!("Follow up on this job:");
            for key in ["prompt", "result", "error"] {
                if let Some(body) = job[key].as_str() {
                    println!("{}", clean(body));
                }
            }
        }
        print!("Answer: ");
        io::stdout().flush()?;
    }
    Ok(Some(read_answer(io::stdin().lock())?))
}

pub fn action(cmd: &str, args: &[String]) -> Result<()> {
    let switches: &[&str] = if matches!(cmd, "run" | "respond") {
        &["--detach"]
    } else {
        &[]
    };
    let flags = Flags::parse(args, switches, &[])?;
    let detach = flags.has("--detach");
    let id = match flags.positionals.as_slice() {
        [] if cmd == "respond" => waiting_id()?,
        [id] => id.clone(),
        [_, ..] if cmd == "run" => flags.joined(),
        _ => bail!("Usage: pearl {cmd} <job-id>"),
    };
    check_name(&id, 20)?;
    if cmd == "attach" {
        return attach(&id, 0);
    }
    if cmd != "cancel" {
        ensure_running()?;
    }
    let path = format!("/v1/jobs/{}", api::encode(&id));
    let body = if cmd == "respond" {
        let Some(answer) = response(&api::get(&path)?, detach)? else {
            println!("Response canceled.");
            return Ok(());
        };
        json!({"response":answer})
    } else {
        json!({})
    };
    let job = api::post(&format!("{path}/{cmd}"), body)?;
    if cmd == "run" {
        println!("Job: {id}");
    } else {
        println!("{id}: {}", clean(text(&job, "status")));
    }
    if cmd == "cancel" {
        return Ok(());
    }
    if detach {
        println!("Attach: pearl attach {}", shell_words::quote(&id));
        return Ok(());
    }
    attach(&id, job["event_sequence"].as_u64().unwrap_or(0))
}

fn attach(id: &str, after: u64) -> Result<()> {
    let mut out = io::stdout().lock();
    let mut section = String::new();
    let mut models = Vec::new();
    let detached = api::events(id, after, |event| {
        let kind = text(&event, "type");
        let data = clean(text(&event, "data"));
        if matches!(kind, "answer" | "reasoning") {
            if section != kind {
                if !section.is_empty() {
                    writeln!(out)?;
                }
                writeln!(out, "[{kind}]")?;
                section = kind.to_string();
            }
            write!(out, "{data}")?;
            out.flush()?;
            return Ok(());
        }
        if !section.is_empty() && kind != "live" {
            writeln!(out)?;
            section.clear();
        }
        match kind {
            "tool" | "tool_cached" | "context" | "review" | "worktree" | "merge" | "recovery"
            | "input_required" | "user_input" => {
                writeln!(out, "[{}] {data}", kind.replace('_', " "))?
            }
            "run_config" | "verification" => {
                if let Ok(v) = serde_json::from_str::<Value>(&data) {
                    if kind == "run_config" {
                        writeln!(
                            out,
                            "[run] {} · {} · Harness: {}",
                            clean(text(&v, "provider")),
                            clean(text(&v, "model")),
                            clean(text(&v, "harness"))
                        )?;
                        if let Some(policy) = v["policy"].as_str() {
                            writeln!(out, "[policy] {}", clean(policy))?;
                        }
                    } else if v["status"] != "not_run" {
                        writeln!(
                            out,
                            "[tests] {} {}",
                            clean(text(&v, "status")),
                            clean(text(&v, "command"))
                        )?;
                    }
                }
            }
            "model" if !data.is_empty() && !models.contains(&data) => models.push(data),
            _ => {}
        }
        Ok(())
    })?;
    if !section.is_empty() {
        writeln!(out)?;
    }
    if !models.is_empty() {
        writeln!(out, "[model] {}", models.join(", "))?;
    }
    let job = api::get(&format!("/v1/jobs/{}", api::encode(id)))?;
    match text(&job, "status") {
        "running" | "queued" if detached => {
            writeln!(
                out,
                "Detached. Job {id} continues in the background. Reattach with pearl attach {}",
                shell_words::quote(id)
            )?;
        }
        "completed" => {
            let label = match text(&job, "verification") {
                "" | "not_run" => "not run",
                other => other,
            };
            writeln!(out, "Tests: {}", clean(label))?;
        }
        "waiting_input" => writeln!(
            out,
            "Job is paused. Run pearl respond {}",
            shell_words::quote(id)
        )?,
        other => bail!("Job {}: {}", clean(other), clean(text(&job, "error"))),
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn validates_ids_before_starting() {
        for name in ["", "a/b", "x:y", "--name", "..", "bad\nname"] {
            assert!(check_name(name, 20).is_err());
        }
        assert!(check_name("café % #", 20).is_ok());
        assert!(check_name(&"ℹ".repeat(21), 20).is_err());
    }
    #[test]
    fn multiline_answers_are_bounded() {
        assert_eq!(
            read_answer("  hi\nthere\n".as_bytes()).unwrap(),
            "hi\nthere"
        );
        assert!(read_answer(&vec![b'x'; (1 << 20) + 1][..]).is_err());
        assert!(read_answer(&b"\n"[..]).is_err());
    }
}

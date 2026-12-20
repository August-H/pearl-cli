//! Autonomous sessions use the daemon's model, workspace and usage limit
//! contract. Status is read-only and never opens a screen or starts a daemon.
use crate::{Flags, api, ensure_running, print_json, providers, text, ui, workspace};
use anyhow::{Context, Result, ensure};
use chrono::{DateTime, Utc};
use crossterm::{event::KeyCode as Key, style::Color};
use serde_json::{Value, json};
use std::{
    thread,
    time::{Duration, Instant},
};
use ui::{Draft, Frame, Input, Screen};

const ENDPOINT: &str = "/v1/autonomous";
const STATUS_USAGE: &str = "Usage: pearl autonomous --status [--resume <id>] [--json]";
const USAGE: &str =
    "Usage: pearl autonomous [goal] [--workspace <path>] | --latest | --resume <id>";

#[derive(Default)]
struct Limits {
    jobs: i64,
    tokens: i64,
    cost: f64,
}

impl Limits {
    fn parse(flags: &Flags) -> Result<Self> {
        let integer = |name| {
            flags
                .get(name)
                .unwrap_or("0")
                .parse::<i64>()
                .with_context(|| format!("Usage: {name} requires a nonnegative integer"))
        };
        let limits = Self {
            jobs: integer("--max-jobs")?,
            tokens: integer("--max-tokens")?,
            cost: flags
                .get("--max-cost-usd")
                .unwrap_or("0")
                .parse()
                .context("Usage: --max-cost-usd requires a nonnegative number")?,
        };
        ensure!(
            limits.jobs >= 0 && limits.tokens >= 0 && limits.cost.is_finite() && limits.cost >= 0.0,
            "Usage: session limits must be finite and nonnegative"
        );
        Ok(limits)
    }
}

pub fn run(args: &[String], as_json: bool) -> Result<()> {
    let options = [
        "--workspace",
        "--max-jobs",
        "--max-tokens",
        "--max-cost-usd",
    ];
    let flags = Flags::parse(
        args,
        &["--status", "--latest"],
        &[&options[..], &["--resume"]].concat(),
    )?;
    let resume = flags.get("--resume").map(str::trim);
    let latest = flags.has("--latest");
    let can_open = !(latest && resume.is_some())
        && flags.positionals.is_empty()
        && !options.iter().any(|key| flags.has(key));
    if flags.has("--status") || as_json {
        ensure!(flags.has("--status") && can_open, "{STATUS_USAGE}");
        return status(resume, as_json);
    }
    let opening = latest || resume.is_some();
    ensure!(!opening || can_open, "{USAGE}");
    let limits = Limits::parse(&flags)?;
    ensure!(
        ui::interactive(),
        "Autonomous mode requires an interactive terminal"
    );
    if opening {
        ensure_running()?;
        return ui::autonomous(&session_id(resume)?);
    }
    let directory = workspace(flags.get("--workspace").unwrap_or("."))?;
    ensure_running()?;
    if let Some(id) = start(
        flags.joined(),
        directory.to_string_lossy().into_owned(),
        limits,
    )? {
        ui::autonomous(&id)?;
    }
    Ok(())
}

fn session_id(resume: Option<&str>) -> Result<String> {
    if let Some(id) = resume {
        return Ok(id.into());
    }
    let session = api::get(ENDPOINT)?;
    session["id"]
        .as_str()
        .filter(|id| !id.is_empty())
        .map(str::to_string)
        .context("No autonomous sessions found")
}

fn rows(value: &Value) -> &[Value] {
    value.as_array().map(Vec::as_slice).unwrap_or_default()
}

// Explicitly allow only public fields. A plan, turn reasoning, completed job
// results and past questions must never be copied into status logs.
fn snapshot(data: &Value) -> Value {
    let session = &data["session"];
    let mut result = json!({
        "usage": {"tokens": data["usage"]["tokens"], "cost_usd": data["usage"]["cost_usd"]},
        "jobs": rows(&data["jobs"]).iter().map(|job| {
            let mut row = json!({"id": job["id"], "status": job["status"]});
            if job["status"] == "waiting_input" && !text(job, "question").is_empty() {
                row["question"] = job["question"].clone();
            }
            row
        }).collect::<Vec<_>>(),
    });
    for key in [
        "id",
        "status",
        "goal",
        "workspace_root",
        "created_at",
        "finished_at",
        "summary",
        "error",
    ] {
        if let Some(value) = session[key].as_str().filter(|s| !s.is_empty()) {
            result[key] = value.into();
        }
    }
    result
}

fn line(value: &Value, key: &str) -> String {
    text(value, key)
        .chars()
        .map(|c| if c.is_control() { ' ' } else { c })
        .collect()
}

fn describe(data: &Value) -> String {
    let session = &data["session"];
    let id = line(session, "id");
    let jobs = rows(&data["jobs"]);
    let mut lines = vec![
        format!("Session {id}  {}", line(session, "status")),
        format!("Goal: {}", line(session, "goal")),
        format!("Workspace: {}", line(session, "workspace_root")),
    ];
    let mut parts = vec![];
    if let Ok(start) = DateTime::parse_from_rfc3339(text(session, "created_at")) {
        let end = DateTime::parse_from_rfc3339(text(session, "finished_at"))
            .unwrap_or_else(|_| Utc::now().fixed_offset());
        let elapsed = (end - start).num_seconds().max(0);
        parts.push(format!("Elapsed {elapsed}s"));
    }
    parts.push(format!("Jobs: {} created", jobs.len()));
    for (field, status, label) in [
        ("status", "completed", "completed"),
        ("status", "running", "running"),
        ("status", "queued", "queued"),
        ("status", "waiting_input", "need your answer"),
        ("status", "failed", "failed"),
        ("status", "interrupted", "interrupted"),
        ("status", "cancelled", "cancelled"),
        ("verification", "passed", "tests passed"),
        ("verification", "failed", "tests failed"),
    ] {
        let count = jobs.iter().filter(|job| job[field] == status).count();
        if count > 0 {
            parts.push(format!("{count} {label}"));
        }
    }
    if let Some(turn) = rows(&data["turns"]).last().and_then(|t| t["turn"].as_u64()) {
        parts.push(format!("Turn {turn}"));
    }
    lines.push(parts.join(" · "));
    let tokens = data["usage"]["tokens"].as_u64().unwrap_or_default();
    let cost = data["usage"]["cost_usd"].as_f64().unwrap_or_default();
    if tokens > 0 || cost > 0.0 {
        let mut count = tokens.to_string();
        for i in (1..count.len()).rev().skip(2).step_by(3) {
            count.insert(i, ',');
        }
        lines.push(format!("Recorded usage: {count} tokens, ${cost:.4}"));
    }
    for job in jobs.iter().filter(|j| j["status"] == "waiting_input") {
        lines.push(format!(
            "Needs input: {}  {}",
            line(job, "id"),
            line(job, "question")
        ));
    }
    if !text(session, "error").is_empty() {
        lines.push(format!("Error: {}", line(session, "error")));
    } else if !text(session, "summary").is_empty() {
        lines.push(format!("Summary: {}", line(session, "summary")));
    }
    lines.push(format!(
        "Resume: pearl autonomous --resume {}",
        shell_words::quote(&id)
    ));
    lines.join("\n")
}

fn status(resume: Option<&str>, as_json: bool) -> Result<()> {
    let get = || api::get(&format!("{ENDPOINT}/{}", api::encode(&session_id(resume)?)));
    let data = get().map_err(|err| {
        if err.is::<std::io::Error>() {
            err.context("Cannot reach the daemon. Try pearl daemon start")
        } else {
            err
        }
    })?;
    if as_json {
        return print_json(&snapshot(&data));
    }
    println!("{}", describe(&data));
    Ok(())
}

#[derive(Default)]
struct Models {
    entries: Vec<Value>,
    lead: usize,
    enabled: Vec<bool>,
}

impl Models {
    fn load() -> Result<Self> {
        let (provider, id) = providers::selected()?;
        let mut models = Self::default();
        for catalog in providers::catalogs()? {
            let name = text(&catalog, "provider");
            for model in rows(&catalog["models"]) {
                if name == provider && model["id"] == id {
                    models.lead = models.entries.len();
                }
                models.entries.push(json!({
                    "provider": name, "id": model["id"], "name": text(model, "name")
                }));
                models.enabled.push(true);
            }
        }
        ensure!(
            !models.entries.is_empty(),
            "No models available. Sign in with pearl auth login."
        );
        Ok(models)
    }

    fn label(&self, i: usize) -> String {
        let model = &self.entries[i];
        let name = text(model, "name");
        let name = if name.is_empty() {
            text(model, "id")
        } else {
            name
        };
        format!("{name} · {}", text(model, "provider"))
    }

    // Keep changes local until Enter. Escape restores the original selection.
    fn pick(&mut self, multiple: bool) -> Result<()> {
        let mut enabled = self.enabled.clone();
        let mut cursor = if multiple { 0 } else { self.lead };
        let mut query = Draft::default();
        loop {
            let filter = query.text.to_lowercase();
            let mut indices: Vec<Option<usize>> = Vec::new();
            if multiple {
                indices.push(None);
            }
            for (i, model) in self.entries.iter().enumerate() {
                let searchable = format!("{} {}", self.label(i), text(model, "id")).to_lowercase();
                if filter
                    .split_whitespace()
                    .all(|token| searchable.contains(token))
                {
                    indices.push(Some(i));
                }
            }
            let last = indices.len().saturating_sub(1);
            cursor = cursor.min(last);
            let mut frame = Frame::new()?;
            frame.heading(if multiple {
                "Subagent models"
            } else {
                "Orchestrator"
            });
            query.draw(&mut frame, "Search  ", 1);
            let page = frame.remaining().saturating_sub(1).max(1);
            let all = enabled.iter().all(|v| *v);
            if indices.is_empty() {
                frame.text("No matching models");
            }
            for (row, index) in indices
                .iter()
                .enumerate()
                .skip((cursor + 1).saturating_sub(page))
                .take(page)
            {
                let label = index.map_or_else(|| "All models".into(), |i| self.label(i));
                let selected = index.map_or(all, |i| enabled[i]);
                let mark = if !multiple {
                    ""
                } else if selected {
                    "[x] "
                } else {
                    "[ ] "
                };
                frame.selected(&format!("{mark}{label}"), row == cursor);
            }
            frame.draw(if multiple {
                "↑↓ move   Space toggle   Enter apply   Esc cancel"
            } else {
                "↑↓ move   Enter select   Esc cancel"
            })?;
            match ui::input(None)? {
                Input::Interrupt | Input::Key(Key::Esc) => return Ok(()),
                Input::Key(Key::Enter) if multiple => {
                    self.enabled = enabled;
                    return Ok(());
                }
                Input::Key(Key::Enter) => {
                    if let Some(Some(i)) = indices.get(cursor) {
                        self.lead = *i;
                        return Ok(());
                    }
                }
                Input::Key(Key::Char(' ')) if multiple => match indices[cursor] {
                    Some(i) => enabled[i] = !enabled[i],
                    None => enabled.fill(!all),
                },
                Input::Key(
                    key @ (Key::Up
                    | Key::Down
                    | Key::PageUp
                    | Key::PageDown
                    | Key::Tab
                    | Key::BackTab),
                ) => ui::navigate(&mut cursor, last, page, key),
                Input::Resize => (),
                other => {
                    query.edit(other);
                    cursor = 0;
                }
            }
        }
    }
}

const GOAL: usize = 0;
const REPOSITORY: usize = 1;
const ORCHESTRATOR: usize = 2;
const SUBAGENTS: usize = 3;
const MAX: usize = 4;
const START: usize = 5;

struct Form {
    goal: Draft,
    directory: Draft,
    models: Models,
    max: String,
    focus: usize,
    notice: String,
}

impl Form {
    fn new(goal: String, directory: String) -> Self {
        let mut form = Self {
            goal: Draft::default(),
            directory: Draft::default(),
            models: Models::default(),
            max: "3".into(),
            focus: GOAL,
            notice: String::new(),
        };
        form.goal.set(goal);
        form.directory.set(directory);
        form
    }

    fn config(&self, limits: &Limits) -> Result<Value> {
        let goal = self.goal.text.trim();
        ensure!(
            !goal.is_empty() && goal.len() <= 65536,
            "Enter a goal up to 64 KiB"
        );
        let root = workspace(self.directory.text.trim())?;
        let lead = self
            .models
            .entries
            .get(self.models.lead)
            .context("Select an orchestrator")?;
        let allowed: Vec<_> = self
            .models
            .entries
            .iter()
            .zip(&self.models.enabled)
            .filter_map(|(model, &enabled)| enabled.then_some(model))
            .collect();
        ensure!(!allowed.is_empty(), "Choose at least one subagent model");
        let max = self.max.parse::<u8>().unwrap_or_default();
        ensure!(
            (1..=16).contains(&max),
            "Choose 1 to 16 concurrent subagents"
        );
        Ok(json!({
            "goal":goal, "workspace_root": root, "orchestrator":lead,
            "allowed_models":allowed, "all_models":allowed.len() == self.models.entries.len(),
            "max_subagents":max, "max_jobs":limits.jobs, "max_tokens":limits.tokens,
            "max_cost_usd":limits.cost,
        }))
    }

    fn draw(&self, loading: bool) -> Result<()> {
        let mut frame = Frame::new()?;
        frame.heading("New autonomous session");
        let height = frame.remaining().saturating_sub(9).clamp(1, 5);
        if self.focus == GOAL {
            self.goal.draw(&mut frame, "› Goal           ", height);
        } else {
            frame.text(format!("  Goal           {}", self.goal.text));
        }
        if self.focus == REPOSITORY {
            self.directory.draw(&mut frame, "› Repository     ", 1);
        } else {
            frame.text(format!("  Repository     {}", self.directory.text));
        }
        let lead = if loading {
            "Loading models…".to_owned()
        } else if self.models.entries.is_empty() {
            "Unavailable".to_owned()
        } else {
            self.models.label(self.models.lead)
        };
        let count = self.models.enabled.iter().filter(|&&v| v).count();
        frame.selected(
            &format!("Orchestrator   {lead}"),
            self.focus == ORCHESTRATOR,
        );
        frame.selected(
            &format!(
                "Subagents      {count} of {} models",
                self.models.entries.len()
            ),
            self.focus == SUBAGENTS,
        );
        frame.selected(&format!("Max subagents  {}", self.max), self.focus == MAX);
        frame.selected("Start session", self.focus == START);
        if !self.notice.is_empty() {
            frame.line(&self.notice, Color::Yellow);
        }
        let hint = match self.focus {
            GOAL => "Ctrl-J newline",
            REPOSITORY => "Ctrl-F browse",
            ORCHESTRATOR | SUBAGENTS if self.models.entries.is_empty() => "r reload",
            ORCHESTRATOR | SUBAGENTS => "Enter choose",
            MAX => "←→ adjust",
            _ => "Enter start",
        };
        frame.draw(&format!(
            "{hint}   Tab next   Ctrl-S start   Ctrl-O latest   Esc cancel"
        ))
    }
}

fn start(goal: String, directory: String, limits: Limits) -> Result<Option<String>> {
    let mut screen = Screen::enter()?;
    let mut form = Form::new(goal, directory);
    let mut loading = Some(thread::spawn(Models::load));
    loop {
        if loading.as_ref().is_some_and(|task| task.is_finished()) {
            let result = loading
                .take()
                .unwrap()
                .join()
                .map_err(|_| anyhow::anyhow!("Model lookup failed"))?;
            match result {
                Ok(models) => form.models = models,
                Err(error) => form.notice = error.to_string(),
            }
        }
        form.draw(loading.is_some())?;
        let deadline = loading
            .as_ref()
            .map(|_| Instant::now() + Duration::from_millis(100));
        let event = ui::input(deadline)?;
        match event {
            Input::Interrupt | Input::Key(Key::Esc) => return Ok(None),
            Input::Refresh | Input::Resize => continue,
            _ => form.notice.clear(),
        }
        match (form.focus, event) {
            (_, Input::Key(Key::Char('\x0f'))) => return session_id(None).map(Some),
            (_, Input::Key(Key::Char('\x13')))
            | (START, Input::Key(Key::Enter | Key::Char(' '))) => {
                let config = match form.config(&limits) {
                    Ok(config) => config,
                    Err(error) => {
                        form.notice = error.to_string();
                        continue;
                    }
                };
                let session = api::post(ENDPOINT, config)?;
                return session["id"]
                    .as_str()
                    .filter(|id| !id.is_empty())
                    .map(|s| Some(s.to_owned()))
                    .context("Missing session identifier. Check pearl autonomous --latest");
            }
            (_, Input::Key(Key::BackTab | Key::Up)) => {
                form.focus = (form.focus + START) % (START + 1)
            }
            (_, Input::Key(Key::Tab | Key::Down)) => form.focus = (form.focus + 1) % (START + 1),
            (REPOSITORY, Input::Key(Key::Char('\x06'))) => {
                drop(screen);
                let path = ui::pick_dir();
                screen = Screen::enter()?;
                match path {
                    Ok(path) => form.directory.set(path.to_string_lossy().into_owned()),
                    Err(error) => form.notice = error.to_string(),
                }
            }
            (ORCHESTRATOR | SUBAGENTS, Input::Key(Key::Char('r' | 'R')))
                if loading.is_none() && form.models.entries.is_empty() =>
            {
                loading = Some(thread::spawn(Models::load))
            }
            (ORCHESTRATOR | SUBAGENTS, Input::Key(Key::Enter | Key::Char(' '))) => {
                if !form.models.entries.is_empty() {
                    form.models.pick(form.focus == SUBAGENTS)?;
                }
            }
            (_, Input::Key(Key::Enter)) => form.focus += 1,
            (REPOSITORY, Input::Paste(s)) => {
                form.directory
                    .edit(Input::Paste(s.replace(['\r', '\n'], "")));
            }
            (GOAL | REPOSITORY, event) => {
                let draft = if form.focus == GOAL {
                    &mut form.goal
                } else {
                    &mut form.directory
                };
                if !draft.edit(event) {
                    form.notice = "Input exceeds 1 MiB".into();
                }
            }
            (MAX, Input::Key(Key::Left)) => {
                form.max = form
                    .max
                    .parse::<u8>()
                    .unwrap_or(3)
                    .saturating_sub(1)
                    .clamp(1, 16)
                    .to_string()
            }
            (MAX, Input::Key(Key::Right)) => {
                form.max = form
                    .max
                    .parse::<u8>()
                    .unwrap_or(3)
                    .saturating_add(1)
                    .clamp(1, 16)
                    .to_string()
            }
            (MAX, Input::Key(Key::Backspace)) => {
                form.max.pop();
            }
            (MAX, Input::Key(Key::Char(c))) if c.is_ascii_digit() && form.max.len() < 2 => {
                form.max.push(c)
            }
            _ => (),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn status_includes_only_current_questions_and_public_metadata() {
        let data = json!({
            "session": {
                "id": "auto_2", "status": "waiting_input", "goal": "ship\nthis\u{1b}[2J",
                "workspace_root": "/work/pearl", "created_at": "2026-12-01T12:00:00Z",
                "plan": "private plan"
            },
            "usage": {"tokens": 1234567, "cost_usd": 0.75, "extra": "private"},
            "jobs": [
                {"id":"a","status":"completed","prompt":"private prompt","result":"private result","question":"private old question"},
                {"id":"b","status":"waiting_input","question":"Which\nfile?"}
            ],
            "turns": [{"turn":2, "reasoning":"private reasoning"}]
        });
        let result = snapshot(&data);
        assert!(!result.to_string().contains("private"));
        assert_eq!(result["jobs"][1]["question"], "Which\nfile?");
        assert_eq!(result["usage"]["tokens"], 1_234_567);
        let out = describe(&data);
        assert!(!out.contains("private") && !out.contains('\x1b'));
        for piece in [
            "ship this",
            "1,234,567 tokens",
            "Which file?",
            "pearl autonomous --resume auto_2",
        ] {
            assert!(out.contains(piece), "{piece} missing from {out}");
        }
    }

    #[test]
    fn finished_status_uses_terminal_time_and_favors_error() {
        let data = json!({"session": {
            "id": "auto_1", "status": "failed", "error": "Build failed", "summary": "Shipped",
            "created_at": "2026-12-01T12:00:00Z", "finished_at": "2026-12-01T12:00:05Z"
        }});
        let out = describe(&data);
        assert!(out.contains("Elapsed 5s"));
        assert!(out.contains("Build failed") && !out.contains("Shipped"));
        assert_eq!(snapshot(&data)["jobs"], json!([]));
    }

    #[test]
    fn invalid_flags_are_rejected_before_contacting_the_daemon() {
        for input in [
            "--status new goal",
            "--status --max-jobs 0",
            "--status --workspace .",
            "--status --latest --resume session",
            "--latest goal",
            "--max-tokens -1",
            "--max-cost-usd NaN",
            "--max-cost-usd inf",
            "--max-jobs -2",
        ] {
            let args: Vec<String> = input.split_whitespace().map(str::to_string).collect();
            let err = run(&args, false).unwrap_err().to_string();
            assert!(err.starts_with("Usage:"), "{input} returned {err}");
        }
        assert!(run(&[], true).is_err());
    }

    #[test]
    fn submission_preserves_model_restrictions_and_limits() {
        let mut form = Form::new("  Build docs ".into(), ".".into());
        let limits = Limits {
            jobs: 7,
            tokens: 3000,
            cost: 1.25,
        };
        assert!(form.config(&limits).is_err());
        form.models = Models {
            entries: vec![
                json!({"provider":"chatgpt","id":"first"}),
                json!({"provider":"claude","id":"second"}),
            ],
            lead: 1,
            enabled: vec![true, false],
        };
        let config = form.config(&limits).unwrap();
        assert_eq!(config["goal"], "Build docs");
        assert_eq!(config["orchestrator"]["id"], "second");
        assert_eq!(
            config["allowed_models"],
            json!([{"provider":"chatgpt","id":"first"}])
        );
        assert_eq!(config["all_models"], false);
        assert_eq!(config["max_jobs"], 7);
        assert_eq!(config["max_tokens"], 3000);
        assert_eq!(config["max_cost_usd"], 1.25);
        form.models.enabled.fill(false);
        assert!(form.config(&limits).is_err());
        form.models.enabled.fill(true);
        assert_eq!(form.config(&limits).unwrap()["all_models"], true);
        for count in ["0", "17"] {
            form.max = count.into();
            assert!(form.config(&limits).is_err());
        }
    }
}

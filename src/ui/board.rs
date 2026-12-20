use super::*;
use std::collections::HashMap;

pub fn dashboard() -> Result<()> {
    board(View::Inbox, false)
}

pub fn jobs(archive: bool, all: bool) -> Result<()> {
    if interactive() {
        return board(if archive { View::Archive } else { View::Jobs }, all);
    }
    let mut out = io::BufWriter::new(io::stdout().lock());
    writeln!(
        out,
        "{:<20}  {:<13}  {:<19}  {}PROMPT",
        "ID",
        "STATUS",
        "CREATED",
        if all { "WORKSPACE  " } else { "" }
    )?;
    api::each_job(archive, all, true, |raw| {
        let job = &serde_json::from_str::<Value>(raw)?;
        let folder = field(job, "folder");
        let date = chrono::DateTime::parse_from_rfc3339(field(job, "created_at"))
            .map(|t| {
                t.with_timezone(&chrono::Local)
                    .format("%B %-d %-I:%M%P")
                    .to_string()
            })
            .unwrap_or_else(|_| clean(field(job, "created_at")));
        write!(
            out,
            "{:<20}  {:<13}  {:<19}  ",
            clean(field(job, "id")),
            clean(field(job, "status")),
            date
        )?;
        if all {
            write!(out, "{}  ", clean(field(job, "workspace_root")))?;
        }
        if !folder.is_empty() {
            write!(out, "[{}] ", clean(folder))?;
        }
        writeln!(out, "{}", clip(field(job, "prompt"), 60))?;
        Ok(())
    })?;
    out.flush()?;
    Ok(())
}

#[derive(Clone, Copy, Eq, PartialEq)]
enum View {
    Inbox,
    Jobs,
    Archive,
}

fn priority(job: &Value) -> u8 {
    match field(job, "status") {
        "waiting_input" => 0,
        "running" => 1,
        "queued" => 2,
        _ => 3,
    }
}

pub(super) fn row_label(job: &Value, all: bool, width: usize) -> String {
    let status = match field(job, "status") {
        "waiting_input" => "? Waiting",
        "running" => "● Running",
        "queued" => "○ Queued",
        "completed" => "✓ Completed",
        "failed" => "× Failed",
        other => other,
    };
    let mut row = format!("{:<13} {:<20}", status, field(job, "id"));
    if job["verification"] == "failed" {
        row.push_str("  Tests failed");
    }
    if all {
        row.push_str(&format!("  {}", field(job, "workspace_root")));
    }
    let prompt = if job["status"] == "waiting_input" {
        "question"
    } else {
        "prompt"
    };
    row.push_str("  ");
    row.push_str(&clip(field(job, prompt), width));
    row
}

#[derive(Clone, Copy)]
enum Row<'a> {
    Folder(&'a Value, usize),
    Job(&'a Value),
}

impl<'a> Row<'a> {
    fn key(self) -> (bool, &'a str) {
        match self {
            Self::Folder(folder, _) => (true, field(folder, "name")),
            Self::Job(job) => (false, field(job, "id")),
        }
    }

    fn label(self, all: bool, width: usize) -> String {
        match self {
            Self::Folder(folder, count) => format!(
                "▸ {:<22} {:>3} jobs   {}",
                field(folder, "name"),
                count,
                field(folder, "workspace_root")
            ),
            Self::Job(job) => row_label(job, all, width),
        }
    }
}

fn rows<'a>(
    jobs: &'a [Value],
    folders: &'a [Value],
    open: &str,
    filter: &str,
    view: View,
) -> Vec<Row<'a>> {
    if view == View::Inbox {
        let mut active: Vec<_> = jobs.iter().filter(|j| priority(j) < 3).collect();
        active.sort_by_key(|j| priority(j));
        return active.into_iter().map(Row::Job).collect();
    }
    let terms = filter.to_lowercase();
    let matches = |item: &Value| {
        terms.split_whitespace().all(|token| {
            [
                "id",
                "name",
                "folder",
                "workspace_root",
                "status",
                "verification",
                "prompt",
            ]
            .iter()
            .any(|key| field(item, key).to_lowercase().contains(token))
        })
    };
    let mut result = Vec::new();
    let mut counts = HashMap::new();
    if open.is_empty() {
        for f in folders {
            counts.insert(field(f, "name"), 0);
        }
        for j in jobs {
            if let Some(n) = counts.get_mut(field(j, "folder")) {
                *n += 1;
            }
        }
        for f in folders.iter().filter(|f| matches(f)) {
            result.push(Row::Folder(f, counts[field(f, "name")]));
        }
    }
    for j in jobs {
        let folder = field(j, "folder");
        let visible = if !open.is_empty() {
            folder == open
        } else {
            !filter.is_empty() || !counts.contains_key(folder)
        };
        if visible && matches(j) {
            result.push(Row::Job(j));
        }
    }
    result
}

// The inbox can contain a handful of active jobs and thousands of completed
// jobs. Keep completion candidates compact and avoid materializing old prompts.
#[derive(serde::Deserialize)]
#[serde(rename_all = "snake_case")]
enum Status {
    Running,
    Queued,
    WaitingInput,
    Pending,
    #[serde(other)]
    Finished,
}

#[derive(serde::Deserialize)]
struct Candidate {
    id: String,
    status: Status,
}

#[derive(Default)]
struct Catalog {
    jobs: Vec<Value>,
    folders: Vec<Value>,
    candidates: Vec<Candidate>,
}

impl Catalog {
    fn add(&mut self, raw: &str, view: View) -> Result<()> {
        let hint: Candidate = serde_json::from_str(raw)?;
        if view != View::Inbox
            || matches!(
                hint.status,
                Status::Running | Status::Queued | Status::WaitingInput
            )
        {
            self.jobs.push(serde_json::from_str(raw)?);
        }
        self.candidates.push(hint);
        Ok(())
    }

    fn fetch(view: View, all: bool) -> Result<Self> {
        let mut data = Self::default();
        api::each_job(view == View::Archive, all, true, |raw| data.add(raw, view))?;
        if view == View::Jobs {
            let root = env::current_dir()?;
            if let Value::Array(mut list) = api::get("/v1/folders")? {
                list.retain(|f| {
                    let path = std::path::Path::new(field(f, "workspace_root"));
                    all || path.starts_with(&root)
                        || path.canonicalize().is_ok_and(|p| p.starts_with(&root))
                });
                data.folders = list;
            }
        }
        Ok(data)
    }
}

fn board(view: View, all: bool) -> Result<()> {
    let mut screen = Screen::enter()?;
    let inbox = view == View::Inbox;
    let mut data = Catalog::fetch(view, all)?;
    let mut open = String::new();
    let mut filter = String::new();
    let mut filtering = false;
    let mut selected: usize = 0;
    let mut command: Option<Prompt> = None;
    let mut history = Vec::new();
    let mut notice = String::new();
    let mut refresh = Instant::now() + Duration::from_secs(1);
    loop {
        let mut frame = Frame::new()?;
        let title = match view {
            View::Inbox => "Inbox",
            View::Jobs => "Jobs",
            View::Archive => "Archive",
        };
        let mut heading = title.to_owned();
        if all {
            heading.push_str(" · all workspaces");
        }
        if !open.is_empty() {
            heading.push_str(&format!(" / {open}"));
        }
        if !filter.is_empty() && !filtering {
            heading.push_str(&format!(" · /{filter}"));
        }
        frame.heading(&heading);
        let items = rows(&data.jobs, &data.folders, &open, &filter, view);
        let last = items.len().saturating_sub(1);
        selected = selected.min(last);
        let current = items.get(selected).copied();
        let mut hint = match view {
            View::Inbox => ": command   ↑↓ select   r reply   Enter transcript   Esc exit",
            View::Jobs => {
                "Enter view   Space action   / filter   d archive   f folder   r refresh   Esc back"
            }
            View::Archive => "Enter view   / filter   r refresh   Esc back",
        }
        .to_owned();
        if inbox {
            let count = |p| data.jobs.iter().filter(|j| priority(j) == p).count();
            frame.text(format!(
                "{} waiting   {} running   {} queued",
                count(0),
                count(1),
                count(2)
            ));
            if let Some(Row::Job(j)) = current {
                let waiting = j["status"] == "waiting_input";
                let text = field(j, if waiting { "question" } else { "prompt" });
                frame.line(
                    format!("{}  ·  {}", field(j, "id"), field(j, "workspace_root")),
                    Color::Cyan,
                );
                for line in wrapped(text, frame.width).take(3) {
                    frame.line(
                        line,
                        if waiting {
                            Color::Magenta
                        } else {
                            Color::Reset
                        },
                    );
                }
                frame.text("");
            }
        } else if matches!(current, Some(Row::Folder(..))) {
            hint = "Enter open   Space new job   e directory   / filter   Esc back".to_owned();
        } else if !open.is_empty() {
            hint = "Enter view   n new job   Space action   d archive   e directory   Esc back"
                .to_owned();
        }
        let reserve = if command.is_some() {
            6
        } else if inbox {
            4
        } else {
            2
        };
        let count = frame.remaining().saturating_sub(reserve).max(1);
        let start = (selected + 1).saturating_sub(count);
        if items.is_empty() {
            frame.text(if inbox {
                "No active jobs. Type jobs to browse saved work or job to create a task."
            } else if !filter.is_empty() {
                "No matching jobs or folders."
            } else {
                "No jobs here."
            });
        }
        for (i, row) in items.iter().enumerate().skip(start).take(count) {
            frame.selected(&row.label(all, frame.width), i == selected);
        }
        if !notice.is_empty() {
            frame.line(&notice, Color::Yellow);
        }
        if filtering {
            hint = format!("/{filter}▏   Enter lock   Esc clear");
        }
        if let Some(prompt) = &command {
            let height = frame.remaining().saturating_sub(2).clamp(1, 3);
            prompt.draft.draw(&mut frame, ": ", height);
            let options = suggestions(&prompt.draft.text, &data.candidates);
            if !options.is_empty() {
                frame.line(options.join("   "), Color::DarkGrey);
            }
            hint = "Enter run   Tab complete   ↑↓ history   Esc cancel".into();
        } else if inbox {
            frame.text("");
            frame.line("│ › Type a Pearl command", Color::Cyan);
        }
        frame.draw(&hint)?;

        let event = input(inbox.then_some(refresh))?;
        let mut run = None;
        if matches!(event, Input::Resize) {
            continue;
        }
        if matches!(event, Input::Interrupt) {
            break;
        }
        if matches!(event, Input::Refresh) {
            // Keep the open editor and the selected job stable while polling.
        } else if let Some(prompt) = &mut command {
            notice.clear();
            match event {
                Input::Key(Key::Esc) => command = None,
                Input::Key(Key::Enter) => {
                    let text = prompt.draft.text.trim();
                    match parse(text) {
                        Ok(args) if args.is_empty() => command = None,
                        Ok(args) if matches!(args[0].as_str(), "quit" | "exit") => break,
                        Ok(args) if args[0] == "dashboard" => {
                            notice = "The dashboard is already open".into()
                        }
                        Ok(args) if args[0] == "clear" => command = None,
                        Ok(args) => {
                            if history.last().map(String::as_str) != Some(text) {
                                if history.len() >= 100 {
                                    history.remove(0);
                                }
                                history.push(text.to_owned());
                            }
                            command = None;
                            run = Some(args);
                        }
                        Err(err) => {
                            notice = err.to_string();
                            continue;
                        }
                    }
                    if run.is_none() {
                        continue;
                    }
                }
                Input::Key(Key::Tab) => {
                    if let Some(text) = suggestions(&prompt.draft.text, &data.candidates)
                        .into_iter()
                        .next()
                    {
                        prompt.draft.set(text);
                    }
                    continue;
                }
                Input::Key(k @ (Key::Up | Key::Down)) => {
                    prompt.recall(&history, k == Key::Up);
                    continue;
                }
                other => {
                    prompt.history_index = None;
                    if !prompt.draft.edit(other) {
                        notice = "Command exceeds 1 MiB".into();
                    }
                    continue;
                }
            }
        } else if filtering {
            match event {
                Input::Key(Key::Esc) => {
                    filtering = false;
                    filter.clear();
                }
                Input::Key(Key::Enter) => filtering = false,
                Input::Key(Key::Backspace) => {
                    filter.pop();
                    selected = 0;
                }
                Input::Key(Key::Char('\x15')) => {
                    filter.clear();
                    selected = 0;
                }
                Input::Key(Key::Char(ch)) => {
                    filter.push(ch);
                    selected = 0;
                }
                Input::Paste(s) => {
                    filter.push_str(&clean(&s));
                    selected = 0;
                }
                Input::Key(k) => navigate(&mut selected, last, count, k),
                _ => {}
            }
            continue;
        } else {
            notice.clear();
            let folder = match current {
                Some(Row::Folder(f, _)) => field(f, "name"),
                _ => &open,
            };
            match event {
                Input::Key(Key::Esc) if !filter.is_empty() => {
                    filter.clear();
                    selected = 0;
                    continue;
                }
                Input::Key(Key::Esc) if !open.is_empty() => {
                    open.clear();
                    selected = 0;
                    continue;
                }
                Input::Key(Key::Esc) => break,
                Input::Key(Key::Char('/')) if !inbox => {
                    filtering = true;
                    continue;
                }
                Input::Key(Key::Char(':')) => {
                    command = Some(Prompt::new(""));
                    continue;
                }
                Input::Key(Key::Char('r'))
                    if inbox
                        && matches!(current,Some(Row::Job(j)) if j["status"]=="waiting_input") =>
                {
                    if let Some(Row::Job(job)) = current
                        && let Err(err) = editor::reply(field(job, "id"))
                    {
                        notice = err.to_string();
                    }
                }
                Input::Key(Key::Enter) => match current {
                    Some(Row::Folder(f, _)) => {
                        open = field(f, "name").to_owned();
                        filter.clear();
                        selected = 0;
                        continue;
                    }
                    Some(Row::Job(job)) => {
                        if let Err(err) = report::open(field(job, "id"), inbox) {
                            notice = err.to_string();
                        }
                    }
                    None => continue,
                },
                Input::Key(Key::Char(ch)) if inbox && !ch.is_control() => {
                    command = Some(Prompt::new(&ch.to_string()));
                    continue;
                }
                Input::Paste(text) if inbox => {
                    let mut prompt = Prompt::new("");
                    prompt.draft.edit(Input::Paste(text));
                    command = Some(prompt);
                    continue;
                }
                Input::Key(Key::Char('d')) if view == View::Jobs => {
                    if let Some(Row::Job(j)) = current {
                        let id = field(j, "id");
                        let mut dialog = Frame::new()?;
                        dialog.heading("Archive job");
                        dialog.text(format!("Archive {id}? Its history will be preserved."));
                        dialog.draw("y archive   Any other key cancels")?;
                        if matches!(input(None)?, Input::Key(Key::Char('y' | 'Y')))
                            && let Err(err) = api::delete(&format!("/v1/jobs/{}", api::encode(id)))
                        {
                            notice = err.to_string();
                        }
                    }
                }
                Input::Key(Key::Char('e')) if !folder.is_empty() => {
                    run = Some(vec!["folder".into(), "edit".into(), folder.to_owned()])
                }
                Input::Key(Key::Char(' ' | 'n' | 'f')) if view == View::Jobs => {
                    let line = match (event, current) {
                        (Input::Key(Key::Char('f')), _) => "folder create ".into(),
                        (Input::Key(Key::Char(' ')), Some(Row::Job(j))) => {
                            let action = match field(j, "status") {
                                "waiting_input" => "respond",
                                "running" | "queued" => "attach",
                                "pending" => "run",
                                _ => "retry",
                            };
                            format!("{action} {}", shell_words::quote(field(j, "id")))
                        }
                        _ if !folder.is_empty() => {
                            format!("job --folder {} ", shell_words::quote(folder))
                        }
                        _ => "job ".into(),
                    };
                    command = Some(Prompt::new(&line));
                    continue;
                }
                Input::Key(Key::Char('r')) => {}
                Input::Key(k) => {
                    navigate(&mut selected, last, count, k);
                    continue;
                }
                _ => continue,
            }
        }
        if let Some(args) = run {
            // Run an argv vector through Pearl itself. No shell interpretation.
            drop(screen);
            let result = execute_command(&args);
            screen = Screen::enter()?;
            if let Err(err) = result {
                notice = err.to_string();
            }
        }
        let keep = current.map(|row| {
            let (folder, key) = row.key();
            (folder, key.to_owned())
        });
        match Catalog::fetch(view, all) {
            Ok(next) => {
                data = next;
                if let Some((folder, key)) = keep
                    && let Some(i) = rows(&data.jobs, &data.folders, &open, &filter, view)
                        .iter()
                        .position(|r| r.key() == (folder, &key))
                {
                    selected = i;
                }
            }
            Err(error) => notice = error.to_string(),
        }
        refresh = Instant::now() + Duration::from_secs(1);
    }
    Ok(())
}

fn execute_command(args: &[String]) -> Result<()> {
    let status = Command::new(env::current_exe()?).args(args).status()?;
    if !status.success()
        || !matches!(args[0].as_str(), "jobs" | "archive" | "autonomous")
        || args
            .iter()
            .any(|s| s == "--json" || s == "--status" || s == "--help")
    {
        print!("\nPress Enter to return to Pearl…");
        io::stdout().flush()?;
        io::stdin().read_line(&mut String::new())?;
    }
    Ok(())
}

fn parse(text: &str) -> Result<Vec<String>> {
    let mut args = shell_words::split(text.trim_start_matches('/'))?;
    if args.first().is_some_and(|s| s == "pearl") {
        args.remove(0);
    }
    Ok(args)
}

fn suggestions(text: &str, jobs: &[Candidate]) -> Vec<String> {
    const OPTIONS: &[&str] = &[
        "job ",
        "jobs",
        "jobs view ",
        "jobs --all",
        "archive",
        "run ",
        "retry ",
        "respond ",
        "attach ",
        "cancel ",
        "folder ",
        "skills",
        "auth ",
        "model",
        "accounts",
        "usage",
        "status",
        "daemon ",
        "autonomous ",
        "update",
        "help",
        "quit",
    ];
    for prefix in [
        "run ",
        "retry ",
        "respond ",
        "cancel ",
        "attach ",
        "jobs view ",
    ] {
        if let Some(query) = text.strip_prefix(prefix) {
            return jobs
                .iter()
                .filter(|j| match prefix {
                    "respond " => matches!(j.status, Status::WaitingInput | Status::Finished),
                    "run " => matches!(j.status, Status::Pending | Status::Finished),
                    "retry " => matches!(j.status, Status::Finished),
                    "cancel " => !matches!(j.status, Status::Finished),
                    _ => true,
                })
                .map(|j| shell_words::quote(&j.id))
                .filter(|name| {
                    name.starts_with(query) || name.trim_start_matches('\'').starts_with(query)
                })
                .take(4)
                .map(|name| format!("{prefix}{name}"))
                .collect();
        }
    }
    OPTIONS
        .iter()
        .filter(|s| s.starts_with(text) && **s != text)
        .take(5)
        .map(|s| s.to_string())
        .collect()
}

struct Prompt {
    draft: Draft,
    history_index: Option<usize>,
    saved: String,
}

impl Prompt {
    fn new(text: &str) -> Self {
        let mut draft = Draft::default();
        draft.set(text.to_owned());
        Self {
            draft,
            history_index: None,
            saved: String::new(),
        }
    }
    fn recall(&mut self, history: &[String], previous: bool) {
        if previous && !history.is_empty() {
            if self.history_index.is_none() {
                self.saved = self.draft.text.clone();
            }
            let i = self
                .history_index
                .unwrap_or(history.len())
                .saturating_sub(1);
            self.history_index = Some(i);
            self.draft.set(history[i].clone());
        } else if !previous && let Some(i) = self.history_index {
            if i + 1 < history.len() {
                self.history_index = Some(i + 1);
                self.draft.set(history[i + 1].clone());
            } else {
                self.history_index = None;
                self.draft.set(std::mem::take(&mut self.saved));
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn inbox_prioritizes_input_and_excludes_finished_or_pending_jobs() {
        let jobs = [
            json!({"id":"a","status":"queued"}),
            json!({"id":"b","status":"running"}),
            json!({"id":"c","status":"pending"}),
            json!({"id":"d","status":"waiting_input"}),
        ];
        let keys: Vec<_> = rows(&jobs, &[], "", "", View::Inbox)
            .iter()
            .map(|r| r.key().1)
            .collect();
        assert_eq!(keys, ["d", "b", "a"]);
    }

    #[test]
    fn filter_finds_nested_jobs_without_duplicate_rows() {
        let jobs = [json!({"id":"docs","folder":"project","prompt":"Fix typos"})];
        let folders = [json!({"name":"project"})];
        assert!(matches!(
            rows(&jobs, &folders, "", "", View::Jobs)[0],
            Row::Folder(_, 1)
        ));
        assert_eq!(
            rows(&jobs, &folders, "", "FIX docs", View::Jobs)[0].key(),
            (false, "docs")
        );
        assert_eq!(rows(&jobs, &folders, "project", "", View::Jobs).len(), 1);
    }

    #[test]
    fn inbox_keeps_inactive_jobs_only_for_completion() {
        let mut catalog = Catalog::default();
        catalog
            .add(
                r#"{"id":"done","status":"completed","prompt":"already finished"}"#,
                View::Inbox,
            )
            .unwrap();
        catalog
            .add(
                r#"{"id":"question","status":"waiting_input","question":"When?"}"#,
                View::Inbox,
            )
            .unwrap();
        assert_eq!(catalog.jobs.len(), 1);
        assert_eq!(catalog.jobs[0]["question"], "When?");
        assert_eq!(suggestions("retry ", &catalog.candidates), ["retry done"]);
    }

    #[test]
    fn history_restores_the_unsent_draft() {
        let history = ["first".into(), "second".into()];
        let mut p = Prompt::new("draft");
        p.recall(&history, true);
        p.recall(&history, true);
        assert_eq!(p.draft.text, "first");
        p.recall(&history, false);
        p.recall(&history, false);
        assert_eq!(p.draft.text, "draft");
    }

    #[test]
    fn commands_parse_quoted_ids_without_shell_expansion() {
        assert_eq!(
            parse("/pearl job '$(date)' -n \"two words\"").unwrap(),
            ["job", "$(date)", "-n", "two words"]
        );
        assert!(parse("job 'unterminated").is_err());
        let jobs = [Candidate {
            id: "quoted name".into(),
            status: Status::Pending,
        }];
        assert_eq!(
            parse(&suggestions("run quo", &jobs)[0]).unwrap(),
            ["run", "quoted name"]
        );
    }
}

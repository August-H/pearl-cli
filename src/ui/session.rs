use super::{report::Section, *};

pub fn autonomous(id: &str) -> Result<()> {
    let _screen = Screen::enter()?;
    let path = format!("/v1/autonomous/{}", api::encode(id));
    let mut data = api::get(&path)?;
    let mut deadline = Instant::now() + Duration::from_secs(1);
    let mut selected: usize = 0;
    let mut stopping = false;
    let mut notice = String::new();
    loop {
        let session = &data["session"];
        let jobs = array(&data["jobs"]);
        let status = field(session, "status");
        let terminal = matches!(status, "completed" | "failed" | "cancelled");
        let mut frame = Frame::new()?;
        frame.heading(&format!("Autonomous {id} · {status}"));
        frame.text(format!("Goal   {}", field(session, "goal")));
        let tokens = data["usage"]["tokens"].as_u64().unwrap_or_default();
        let cost = data["usage"]["cost_usd"].as_f64().unwrap_or_default();
        frame.text(format!(
            "{} jobs   {tokens} tokens   ${cost:.3}   {}",
            jobs.len(),
            field(&session["orchestrator"], "id")
        ));
        let latest = array(&data["turns"]).last();
        if let Some(turn) = latest {
            frame.line(
                format!(
                    "Latest turn {}   {}   {}",
                    turn["turn"],
                    field(turn, "trigger"),
                    field(turn, "outcome")
                ),
                Color::DarkGrey,
            );
        }
        let summary = if !field(session, "error").is_empty() {
            "error"
        } else if terminal {
            "summary"
        } else {
            "plan"
        };
        if !field(session, summary).is_empty() {
            for line in wrapped(field(session, summary), frame.width).take(3) {
                frame.line(
                    line,
                    if summary == "error" {
                        Color::Red
                    } else {
                        Color::Yellow
                    },
                );
            }
        }
        frame.text("");
        selected = selected.min(jobs.len().saturating_sub(1));
        let current = jobs.get(selected);
        let count = frame.remaining().saturating_sub(4).max(1);
        let first = (selected + 1).saturating_sub(count);
        for (index, job) in jobs.iter().enumerate().skip(first).take(count) {
            frame.selected(
                &board::row_label(job, false, frame.width),
                index == selected,
            );
        }
        if let Some(job) = current {
            let activity = if job["status"] == "waiting_input" {
                field(job, "question")
            } else {
                field(&data["job_activity"], field(job, "id"))
            };
            frame.line(activity, Color::Magenta);
        }
        if !notice.is_empty() {
            frame.line(&notice, Color::Yellow);
        }
        let hint = if stopping {
            "Press x again to cancel the session. Any other key dismisses."
        } else if terminal {
            "Esc detach   Enter job   t turns & summary   r refresh"
        } else {
            "Esc detach   Enter job   Space answer   t turns   x stop   r refresh"
        };
        frame.draw(hint)?;
        let event = input((!terminal).then_some(deadline))?;
        let confirm = stopping;
        if !matches!(event, Input::Refresh | Input::Resize) {
            stopping = false;
        }
        match event {
            Input::Interrupt | Input::Key(Key::Esc) => return Ok(()),
            Input::Key(Key::Char('x' | 'X')) if !terminal => {
                if !confirm {
                    stopping = true;
                    continue;
                }
                if let Err(err) = api::post(&format!("{path}/cancel"), json!({})) {
                    notice = err.to_string();
                }
            }
            Input::Key(Key::Char('t' | 'T')) => show_session(&data)?,
            Input::Key(Key::Enter) if current.is_some() => {
                if let Err(err) = report::open(field(&jobs[selected], "id"), false) {
                    notice = err.to_string();
                }
            }
            Input::Key(Key::Char(' '))
                if current.is_some_and(|j| j["status"] == "waiting_input") =>
            {
                if let Err(err) = editor::reply(field(&jobs[selected], "id")) {
                    notice = err.to_string();
                }
            }
            Input::Key(Key::Char('r' | 'R')) | Input::Refresh => {}
            Input::Key(key) => {
                navigate(&mut selected, jobs.len().saturating_sub(1), count, key);
                continue;
            }
            _ => continue,
        }
        match api::get(&path) {
            Ok(updated) => {
                if let Some(job) = current
                    && let Some(i) = array(&updated["jobs"])
                        .iter()
                        .position(|j| j["id"] == job["id"])
                {
                    selected = i;
                }
                data = updated;
            }
            Err(err) => notice = err.to_string(),
        }
        deadline = Instant::now() + Duration::from_secs(1);
    }
}

fn show_session(data: &Value) -> Result<()> {
    let mut context = Section::new("Session", true);
    for key in ["goal", "workspace_root", "summary", "error", "plan"] {
        context.add(field(&data["session"], key));
    }
    let mut turns = Section::new("Orchestrator turns", true);
    for turn in array(&data["turns"]) {
        turns.add(format!(
            "Turn {} · {} · {}",
            turn["turn"],
            field(turn, "started_at"),
            field(turn, "trigger")
        ));
        turns.add(field(turn, "reasoning"));
        turns.add(field(turn, "outcome"));
    }
    let mut events = Section::new("Activity", false);
    for event in array(&data["events"]) {
        events.add(format!(
            "{} · {}",
            field(event, "created_at"),
            field(event, "type")
        ));
        events.add(field(event, "data"));
    }
    report::show("Session details", vec![context, turns, events], 0)
}

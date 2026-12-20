use super::*;
use std::borrow::Cow;

pub fn details(id: &str) -> Result<()> {
    if interactive() {
        let _screen = Screen::enter()?;
        return open(id, false);
    }
    // The wire format places metadata before messages. The streaming API
    // returns that metadata only after validating the closing delimiter.
    // Spool just the rendered messages to keep the terminal order intact.
    let mut messages = tempfile::spooled_tempfile(128 << 10);
    let mut has_messages = false;
    let data = api::each_message(id, |row| {
        let message: Value = serde_json::from_str(row)?;
        let mut section = Section::new("Transcript", false);
        add_message(&mut section, &message);
        if !section.blocks.is_empty() {
            has_messages = true;
            write_blocks(&mut messages, &section)?;
        }
        Ok(())
    })?;
    let mut out = io::BufWriter::new(io::stdout().lock());
    writeln!(out, "Job: {}", clean(id))?;
    for section in sections(&data) {
        if section.title == "Result" && has_messages {
            continue;
        }
        writeln!(out, "\n{}", section.title)?;
        if section.title == "Transcript" && has_messages {
            use std::io::Seek;
            messages.rewind()?;
            io::copy(&mut messages, &mut out)?;
        } else {
            write_blocks(&mut out, &section)?;
        }
    }
    out.flush()?;
    Ok(())
}

// Large transcripts and patches borrow their text from the daemon response.
// Only labels and metadata need extra storage.
pub(super) struct Section<'a> {
    title: &'static str,
    blocks: Vec<Cow<'a, str>>,
    expanded: bool,
}

impl<'a> Section<'a> {
    pub fn new(title: &'static str, expanded: bool) -> Self {
        Self {
            title,
            blocks: vec![],
            expanded,
        }
    }
    pub fn add(&mut self, block: impl Into<Cow<'a, str>>) {
        let text = block.into();
        if !text.is_empty() {
            self.blocks.push(text);
        }
    }
    fn lines(&self, width: usize) -> impl Iterator<Item = &str> {
        self.blocks
            .iter()
            .flat_map(move |s| wrapped(s, width))
            .chain(self.blocks.is_empty().then_some("None recorded"))
    }
}

fn write_blocks(out: &mut impl Write, section: &Section) -> Result<()> {
    for block in &section.blocks {
        for line in block.split('\n') {
            writeln!(out, "  {}", clean(line))?;
        }
    }
    if section.blocks.is_empty() {
        writeln!(out, "  None recorded")?;
    }
    Ok(())
}

fn add_message<'a>(transcript: &mut Section<'a>, message: &'a Value) {
    if !field(message, "reasoning").is_empty() {
        transcript.add("[assistant reasoning]");
        transcript.add(field(message, "reasoning"));
    }
    if !field(message, "content").is_empty() {
        let role = field(message, "role");
        if role == "tool" && !field(message, "name").is_empty() {
            transcript.add(format!("[tool result: {}]", field(message, "name")));
        } else {
            transcript.add(format!("[{role}]"));
        }
        transcript.add(field(message, "content"));
    }
    for call in array(&message["tool_calls"]) {
        let func = &call["function"];
        transcript.add(format!("[tool call] {}", field(func, "name")));
        transcript.add(field(func, "arguments"));
    }
}

fn sections(data: &Value) -> Vec<Section<'_>> {
    let job = &data["job"];
    let mut overview = Section::new("Overview", true);
    for (label, key) in [
        ("Status", "status"),
        ("Created", "created_at"),
        ("Started", "started_at"),
        ("Finished", "finished_at"),
        ("Archived", "archived_at"),
        ("Folder", "folder"),
        ("Directory", "workspace_root"),
        ("Harness", "harness"),
        ("Billing", "provider"),
        ("Model", "model"),
        ("Tests", "verification"),
        ("Test command", "verification_command"),
        ("Branch", "worktree_branch"),
        ("Merge", "merge_status"),
        ("Commit", "merge_commit"),
        ("Merge error", "merge_error"),
    ] {
        let text = field(job, key);
        if !text.is_empty() {
            overview.add(format!("{label}: {text}"));
        }
    }
    let mut result = vec![overview];
    for (title, key) in [
        ("Prompt", "prompt"),
        ("Waiting for input", "question"),
        ("Error", "error"),
    ] {
        if let Some(value) = job[key].as_str().filter(|v| !v.is_empty()) {
            let mut section = Section::new(title, key != "prompt");
            section.add(value);
            result.push(section);
        }
    }
    let mut files = Section::new("Changed files", false);
    let mut diffs = Section::new("Diffs", false);
    for (n, run) in array(&data["change_runs"]).iter().enumerate() {
        let header = format!("Run {} · {}", n + 1, field(run, "started_at"));
        files.add(header.clone());
        let report = &run["report"];
        for note in array(&report["notes"]) {
            files.add(note.as_str().unwrap_or_default());
        }
        if run["finished_at"].is_null() {
            files.add("Changes will be captured when this run stops.");
        } else if array(&report["changes"]).is_empty() && array(&report["notes"]).is_empty() {
            files.add("No file changes captured.");
        }
        if !array(&report["changes"]).is_empty() {
            diffs.add(header);
        }
        for change in array(&report["changes"]) {
            let label = format!("{:<8} {}", field(change, "action"), field(change, "path"));
            files.add(label.clone());
            diffs.add(label);
            diffs.add(field(change, "diff"));
            diffs.add(field(change, "note"));
        }
    }
    result.push(files);
    if !diffs.blocks.is_empty() {
        result.push(diffs);
    }
    let mut tools = Section::new("Tool activity", false);
    for tool in array(&data["tool_executions"]) {
        tools.add(format!(
            "{} · {}",
            field(tool, "tool_name"),
            field(tool, "created_at")
        ));
        tools.add(field(tool, "arguments"));
        tools.add(field(tool, "result"));
    }
    result.push(tools);
    let mut transcript = Section::new("Transcript", false);
    for message in array(&data["transcript"]) {
        add_message(&mut transcript, message);
    }
    if transcript.blocks.is_empty() && !field(job, "result").is_empty() {
        let mut answer = Section::new("Result", true);
        answer.add(field(job, "result"));
        result.push(answer);
    }
    result.push(transcript);
    if !array(&data["models"]).is_empty() {
        let mut models = Section::new("Models used", false);
        for model in array(&data["models"]) {
            models.add(model.as_str().unwrap_or_default());
        }
        result.push(models);
    }
    result
}

pub(super) fn open(id: &str, transcript: bool) -> Result<()> {
    let data = api::details(id)?;
    let title = format!("{id} · {}", field(&data["job"], "status"));
    let mut parts = sections(&data);
    let index = if transcript {
        parts
            .iter()
            .position(|s| s.title == "Transcript")
            .unwrap_or_default()
    } else {
        0
    };
    parts[index].expanded = true;
    show(&title, parts, index)
}

struct Layout {
    headers: Vec<usize>,
    matches: Vec<usize>,
    total: usize,
    width: usize,
}

impl Layout {
    fn measure(parts: &[Section], width: usize, query: &str) -> Self {
        let mut layout = Self {
            headers: vec![],
            matches: vec![],
            total: 0,
            width,
        };
        let q = query.to_lowercase();
        for section in parts {
            layout.headers.push(layout.total);
            layout.total += 1;
            if section.expanded {
                for line in section.lines(width) {
                    if !q.is_empty() && line.to_lowercase().contains(&q) {
                        layout.matches.push(layout.total);
                    }
                    layout.total += 1;
                }
            }
        }
        layout
    }

    fn draw(
        &self,
        frame: &mut Frame,
        parts: &[Section],
        selected: usize,
        scroll: usize,
        height: usize,
    ) {
        for (i, section) in parts.iter().enumerate() {
            let row = self.headers[i];
            if row >= scroll + height {
                break;
            }
            if row >= scroll {
                let arrow = if section.expanded { "▾" } else { "▸" };
                frame.selected(&format!("{arrow} {}", section.title), i == selected);
            }
            let end = self.headers.get(i + 1).copied().unwrap_or(self.total);
            if !section.expanded || end <= scroll {
                continue;
            }
            let first = scroll.max(row + 1);
            let count = (scroll + height).saturating_sub(first);
            for (offset, line) in section
                .lines(self.width)
                .skip(first - row - 1)
                .take(count)
                .enumerate()
            {
                let tone = if self.matches.binary_search(&(first + offset)).is_ok() {
                    Color::Yellow
                } else if section.title == "Diffs" && line.starts_with('+') {
                    Color::Green
                } else if section.title == "Diffs" && line.starts_with('-') {
                    Color::Red
                } else if line.starts_with('[') && section.title == "Transcript" {
                    Color::Magenta
                } else {
                    Color::Reset
                };
                frame.line(format!("  {line}"), tone);
            }
        }
    }
}

pub(super) fn show(title: &str, mut parts: Vec<Section>, mut selected: usize) -> Result<()> {
    let mut scroll = 0;
    let mut follow = true;
    let mut searching = false;
    let mut query = String::new();
    let mut layout = Layout::measure(&[], 0, "");
    let mut jump = false;
    loop {
        let mut frame = Frame::new()?;
        frame.heading(title);
        let width = frame.width.saturating_sub(2).max(1);
        let height = frame.remaining().saturating_sub(1).max(1);
        if layout.width != width {
            layout = Layout::measure(&parts, width, &query);
        }
        if follow {
            scroll = layout.headers[selected];
            follow = false;
        }
        if jump {
            if let Some(&first) = layout.matches.first() {
                scroll = first;
            }
            jump = false;
        }
        let last = layout.total.saturating_sub(height);
        scroll = scroll.min(last);
        layout.draw(&mut frame, &parts, selected, scroll, height);
        let hint = if searching {
            format!("/{query}▏    Enter search all   Esc cancel")
        } else if !query.is_empty() {
            format!(
                "{} matches   n next   N previous   Esc clear",
                layout.matches.len()
            )
        } else {
            "↑↓ scroll   Tab section   Enter fold   a expand   c collapse   / find   Esc back"
                .to_owned()
        };
        frame.draw(&hint)?;
        let event = input(None)?;
        if matches!(event, Input::Interrupt) {
            return Ok(());
        }
        if searching {
            match event {
                Input::Key(Key::Enter) => {
                    searching = false;
                    let q = query.to_lowercase();
                    if !q.is_empty() {
                        for part in &mut parts {
                            part.expanded |= part
                                .blocks
                                .iter()
                                .any(|block| block.to_lowercase().contains(&q));
                        }
                        jump = true;
                    }
                    layout.width = 0;
                }
                Input::Key(Key::Esc) => {
                    query.clear();
                    searching = false;
                    layout.width = 0;
                }
                Input::Key(Key::Backspace) => {
                    query.pop();
                }
                Input::Key(Key::Char(c)) if !c.is_control() => query.push(c),
                Input::Paste(text) => query.push_str(&clean(&text)),
                _ => {}
            }
            continue;
        }
        match event {
            Input::Key(Key::Esc) if !query.is_empty() => {
                query.clear();
                layout.width = 0;
            }
            Input::Key(Key::Esc | Key::Char('q')) => return Ok(()),
            Input::Key(Key::Tab | Key::BackTab) => {
                selected = if matches!(event, Input::Key(Key::Tab)) {
                    (selected + 1) % parts.len()
                } else {
                    (selected + parts.len() - 1) % parts.len()
                };
                follow = true;
            }
            Input::Key(Key::Enter | Key::Char(' ') | Key::Left | Key::Right) => {
                parts[selected].expanded = match event {
                    Input::Key(Key::Right) => true,
                    Input::Key(Key::Left) => false,
                    _ => !parts[selected].expanded,
                };
                layout.width = 0;
                follow = true;
            }
            Input::Key(Key::Char(ch @ ('a' | 'c'))) => {
                for part in &mut parts {
                    part.expanded = ch == 'a';
                }
                layout.width = 0;
                follow = true;
            }
            Input::Key(Key::Char('/')) => {
                searching = true;
                query.clear();
            }
            Input::Key(Key::Char(ch @ ('n' | 'N'))) if !layout.matches.is_empty() => {
                let matches = &layout.matches;
                let i = if ch == 'n' {
                    matches.partition_point(|&row| row <= scroll) % matches.len()
                } else {
                    (matches.partition_point(|&row| row < scroll) + matches.len() - 1)
                        % matches.len()
                };
                scroll = matches[i];
            }
            Input::Key(k) => {
                navigate(&mut scroll, last, height, k);
                selected = layout
                    .headers
                    .partition_point(|&row| row <= scroll)
                    .saturating_sub(1);
            }
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn report_preserves_tool_calls_and_changes_while_borrowing_large_blocks() {
        let data = json!({"job":{"status":"completed"},
            "change_runs":[{"finished_at":"today","report":{"changes":[{"path":"hello","action":"edited","diff":"-old\n+new"}]}}],
            "transcript":[{"role":"assistant","content":"completed","tool_calls":[{"function":{"name":"patch","arguments":"{}"}}]}]});
        let sections = sections(&data);
        let diff = sections.iter().find(|s| s.title == "Diffs").unwrap();
        assert!(matches!(
            diff.blocks.last(),
            Some(Cow::Borrowed("-old\n+new"))
        ));
        let transcript = sections.iter().find(|s| s.title == "Transcript").unwrap();
        assert!(transcript.blocks.iter().any(|s| s == "[tool call] patch"));
    }

    #[test]
    fn layout_uses_display_width_and_expansion_state() {
        let mut a = Section::new("Transcript", true);
        a.add("▶界a\n\nnext");
        let mut b = Section::new("Overview", false);
        b.add("next");
        let layout = Layout::measure(&[a, b], 3, "NEX");
        assert_eq!(layout.headers, [0, 6]);
        assert_eq!(layout.matches, [4]);
        assert_eq!(layout.total, 7);
    }
}

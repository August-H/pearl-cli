use super::*;

const LIMIT: usize = 1 << 20;

#[derive(Default)]
pub(crate) struct Draft {
    pub text: String,
    cursor: usize,
}

impl Draft {
    pub fn set(&mut self, text: String) {
        self.cursor = text.len();
        self.text = text;
    }

    fn insert(&mut self, text: &str) -> bool {
        if self.text.len().saturating_add(text.len()) > LIMIT {
            return false;
        }
        self.text.insert_str(self.cursor, text);
        self.cursor += text.len();
        true
    }

    pub fn edit(&mut self, event: Input) -> bool {
        let prev = self.text[..self.cursor]
            .char_indices()
            .next_back()
            .map_or(0, |(i, _)| i);
        let next = self.cursor
            + self.text[self.cursor..]
                .chars()
                .next()
                .map_or(0, char::len_utf8);
        match event {
            Input::Key(Key::Left) => self.cursor = prev,
            Input::Key(Key::Right) => self.cursor = next,
            Input::Key(Key::Home) => self.cursor = 0,
            Input::Key(Key::End) => self.cursor = self.text.len(),
            Input::Key(Key::Backspace) => {
                self.text.drain(prev..self.cursor);
                self.cursor = prev;
            }
            Input::Key(Key::Delete) => {
                self.text.drain(self.cursor..next);
            }
            Input::Key(Key::Char('\x15')) => self.set(String::new()),
            Input::Key(Key::Char('\x17')) => {
                let prefix = self.text[..self.cursor].trim_end();
                let start = prefix
                    .rfind(char::is_whitespace)
                    .map_or(0, |i| i + prefix[i..].chars().next().unwrap().len_utf8());
                self.text.drain(start..self.cursor);
                self.cursor = start;
            }
            Input::Key(Key::Tab) => return self.insert("    "),
            Input::Key(Key::Char(ch)) if !ch.is_control() => {
                return self.insert(ch.encode_utf8(&mut [0; 4]));
            }
            Input::Paste(s) => {
                let mut pasted = s
                    .replace("\r\n", "\n")
                    .replace('\r', "\n")
                    .replace('\t', " ");
                pasted.retain(|ch| ch == '\n' || !ch.is_control());
                return self.insert(&pasted);
            }
            _ => {}
        }
        true
    }

    pub fn draw(&self, frame: &mut Frame, prefix: &str, height: usize) {
        let width = frame.width.saturating_sub(prefix.width()).max(1);
        let mut rendered = self.text.clone();
        rendered.insert(self.cursor, '▏');
        // Don't build a second complete copy of a pasted report as individual lines.
        let current = wrapped(&rendered[..self.cursor + '▏'.len_utf8()], width).count();
        let start = current.saturating_sub(height);
        for (i, line) in wrapped(&rendered, width)
            .skip(start)
            .take(height)
            .enumerate()
        {
            let marker = if i == 0 { prefix } else { "  " };
            frame.line(format!("{marker}{line}"), Color::Cyan);
        }
    }
}

pub fn response(job: &Value) -> Result<Option<String>> {
    let _screen = Screen::enter()?;
    edit_response(job)
}

fn edit_response(job: &Value) -> Result<Option<String>> {
    let mut draft = Draft::default();
    let mut scroll: usize = 0;
    let mut discard = false;
    let mut notice = "";
    let waiting = job["status"] == "waiting_input";
    let context = if waiting {
        field(job, "question").to_owned()
    } else {
        format!(
            "{}\n\n{}{}",
            field(job, "prompt"),
            field(job, "result"),
            field(job, "error")
        )
    };
    loop {
        let mut frame = Frame::new()?;
        frame.heading(&format!(
            "Respond to {} · {}",
            field(job, "id"),
            field(job, "status")
        ));
        let count = (frame.remaining().saturating_sub(4) / 2).max(1);
        let last = wrapped(&context, frame.width).count().saturating_sub(count);
        scroll = scroll.min(last);
        for row in wrapped(&context, frame.width).skip(scroll).take(count) {
            frame.text(row);
        }
        frame.line("─".repeat(frame.width), Color::DarkGrey);
        frame.text(if waiting { "Answer" } else { "Follow-up" });
        let height = frame.remaining().saturating_sub(2).max(1);
        draft.draw(&mut frame, "› ", height);
        if !notice.is_empty() {
            frame.line(notice, Color::Yellow);
        }
        frame.draw("Enter send   Ctrl-J newline   PgUp/PgDn context   Esc cancel")?;
        let event = input(None)?;
        if !matches!(event, Input::Key(Key::Esc) | Input::Resize) {
            discard = false;
            notice = "";
        }
        match event {
            Input::Interrupt => return Ok(None),
            Input::Key(Key::Esc) if discard || draft.text.trim().is_empty() => return Ok(None),
            Input::Key(Key::Esc) => {
                discard = true;
                notice = "Press Esc again to discard your draft";
            }
            Input::Key(Key::Enter) if draft.text[..draft.cursor].ends_with('\\') => {
                draft.edit(Input::Key(Key::Backspace));
                draft.insert("\n");
            }
            Input::Key(Key::Enter) if draft.text.trim().is_empty() => {
                notice = "An answer is required"
            }
            Input::Key(Key::Enter) => return Ok(Some(draft.text.trim().to_owned())),
            Input::Key(k @ (Key::PageUp | Key::PageDown | Key::Up | Key::Down)) => {
                navigate(&mut scroll, last, count, k)
            }
            other => {
                if !draft.edit(other) {
                    notice = "Answer exceeds 1 MiB. Text was not added.";
                }
            }
        }
    }
}

pub(super) fn reply(id: &str) -> Result<()> {
    let path = format!("/v1/jobs/{}", api::encode(id));
    let job = api::get(&path)?;
    if let Some(answer) = edit_response(&job)? {
        api::post(&format!("{path}/respond"), json!({"response":answer}))?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn edit_moves_at_unicode_boundaries_and_preserves_pasted_lines() {
        let mut d = Draft::default();
        d.edit(Input::Paste("α\r\nβ\x1b!".into()));
        d.edit(Input::Key(Key::Left));
        d.edit(Input::Key(Key::Backspace));
        d.edit(Input::Key(Key::Char('✨')));
        assert_eq!(d.text, "α\n✨!");
        d.edit(Input::Key(Key::Char('\x17')));
        assert_eq!(d.text, "α\n!");
        d.edit(Input::Key(Key::Delete));
        assert_eq!(d.text, "α\n");
    }

    #[test]
    fn oversized_insert_is_atomic() {
        let mut d = Draft::default();
        d.set("keep".into());
        assert!(!d.insert(&"x".repeat(LIMIT)));
        assert_eq!(d.text, "keep");
    }
}

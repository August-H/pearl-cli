//! Terminal front end. A screen owns the terminal for its entire event loop.
//! Everything received from the daemon is rendered as text, never as ANSI.
mod board;
mod editor;
mod report;
mod session;

pub use board::{dashboard, jobs};
pub(crate) use editor::Draft;
pub use editor::response;
pub use report::details;
pub use session::autonomous;

use crate::api;
use anyhow::{Result, ensure};
use crossterm::{
    cursor::{Hide, MoveTo, Show},
    event::{
        self, DisableBracketedPaste, DisableMouseCapture, EnableBracketedPaste, EnableMouseCapture,
        Event, KeyCode as Key, KeyEventKind, KeyModifiers, MouseEventKind,
    },
    execute, queue,
    style::{Attribute, Color, Print, ResetColor, SetAttribute, SetForegroundColor},
    terminal::{self, Clear, ClearType, EnterAlternateScreen, LeaveAlternateScreen},
};
use serde_json::{Value, json};
use std::{
    env,
    io::{self, IsTerminal, Write},
    path::PathBuf,
    process::Command,
    time::{Duration, Instant},
};
use unicode_width::{UnicodeWidthChar, UnicodeWidthStr};

fn field<'a>(data: &'a Value, key: &str) -> &'a str {
    data[key].as_str().unwrap_or_default()
}

fn array(value: &Value) -> &[Value] {
    value.as_array().map(Vec::as_slice).unwrap_or_default()
}

pub(crate) fn interactive() -> bool {
    io::stdin().is_terminal() && io::stdout().is_terminal()
}

pub(crate) struct Screen;

impl Screen {
    pub(crate) fn enter() -> Result<Self> {
        ensure!(interactive(), "Pearl requires an interactive terminal");
        terminal::enable_raw_mode()?;
        // Establish the guard before switching modes so a partial write is recoverable.
        let screen = Self;
        execute!(
            io::stdout(),
            EnterAlternateScreen,
            Hide,
            EnableMouseCapture,
            EnableBracketedPaste
        )?;
        Ok(screen)
    }
}

impl Drop for Screen {
    fn drop(&mut self) {
        let _ = execute!(
            io::stdout(),
            ResetColor,
            DisableBracketedPaste,
            DisableMouseCapture,
            Show,
            LeaveAlternateScreen
        );
        let _ = terminal::disable_raw_mode();
    }
}

pub(crate) enum Input {
    Key(Key),
    Paste(String),
    Resize,
    Refresh,
    Interrupt,
}

pub(crate) fn input(deadline: Option<Instant>) -> Result<Input> {
    loop {
        if let Some(end) = deadline {
            let remaining = end.saturating_duration_since(Instant::now());
            if remaining.is_zero() || !event::poll(remaining)? {
                return Ok(Input::Refresh);
            }
        }
        let key = match event::read()? {
            Event::Key(k) if k.kind != KeyEventKind::Release => k,
            Event::Resize(..) => return Ok(Input::Resize),
            Event::Paste(s) => return Ok(Input::Paste(s)),
            Event::Mouse(m) => match m.kind {
                MouseEventKind::ScrollUp => return Ok(Input::Key(Key::Up)),
                MouseEventKind::ScrollDown => return Ok(Input::Key(Key::Down)),
                _ => continue,
            },
            _ => continue,
        };
        if key.modifiers.contains(KeyModifiers::CONTROL) {
            return Ok(match key.code {
                Key::Char('c' | 'd') => Input::Interrupt,
                Key::Char('j' | ' ') => Input::Paste("\n".into()),
                Key::Char('a') => Input::Key(Key::Home),
                Key::Char('e') => Input::Key(Key::End),
                Key::Char('s') => Input::Key(Key::Char('\x13')),
                Key::Char('o') => Input::Key(Key::Char('\x0f')),
                Key::Char('f') => Input::Key(Key::Char('\x06')),
                Key::Char('u') => Input::Key(Key::Char('\x15')),
                Key::Char('w') => Input::Key(Key::Char('\x17')),
                _ => continue,
            });
        }
        if key.code == Key::Enter
            && key
                .modifiers
                .intersects(KeyModifiers::SHIFT | KeyModifiers::ALT)
        {
            return Ok(Input::Paste("\n".into()));
        }
        return Ok(Input::Key(key.code));
    }
}

fn clean(text: &str) -> String {
    text.chars()
        .map(|ch| if ch.is_control() { ' ' } else { ch })
        .collect()
}

/// Clip by display cells, including wide characters. Only copy the visible prefix.
pub(crate) fn clip(text: &str, width: usize) -> String {
    let mut result = String::new();
    let mut used = 0;
    for mut ch in text.chars() {
        if ch.is_control() {
            ch = ' ';
        }
        used += ch.width().unwrap_or_default();
        if used > width {
            if width > 0 {
                while result.width() >= width {
                    result.pop();
                }
                result.push('…');
            }
            break;
        }
        result.push(ch);
    }
    result
}

pub(crate) struct Frame {
    pub(crate) width: usize,
    pub(crate) height: usize,
    lines: Vec<(String, Color)>,
}

impl Frame {
    pub(crate) fn new() -> Result<Self> {
        let (width, height) = terminal::size()?;
        Ok(Self {
            width: usize::from(width.saturating_sub(1)).max(1),
            height: usize::from(height).max(1),
            lines: vec![],
        })
    }

    pub(crate) fn line(&mut self, text: impl AsRef<str>, color: Color) {
        if self.lines.len() < self.height {
            self.lines.push((clip(text.as_ref(), self.width), color));
        }
    }

    pub(crate) fn text(&mut self, text: impl AsRef<str>) {
        self.line(text, Color::Reset)
    }

    pub(crate) fn heading(&mut self, title: &str) {
        self.line(format!("◇ Pearl / {title}"), Color::Cyan);
        self.line("─".repeat(self.width), Color::DarkGrey);
    }

    pub(crate) fn remaining(&self) -> usize {
        self.height.saturating_sub(self.lines.len())
    }

    pub(crate) fn selected(&mut self, row: &str, selected: bool) {
        if selected {
            self.line(format!("› {row}"), Color::Cyan);
        } else {
            self.text(format!("  {row}"));
        }
    }

    pub(crate) fn draw(mut self, hint: &str) -> Result<()> {
        while self.remaining() > 1 {
            self.text("");
        }
        self.line(hint, Color::DarkGrey);
        let color = env::var_os("NO_COLOR").is_none() && env::var("TERM").as_deref() != Ok("dumb");
        let mut out = io::BufWriter::new(io::stdout().lock());
        for (y, (line, tone)) in self.lines.iter().enumerate() {
            queue!(out, MoveTo(0, y as u16), Clear(ClearType::CurrentLine))?;
            if color {
                queue!(out, SetForegroundColor(*tone))?;
            }
            if y == 0 {
                queue!(out, SetAttribute(Attribute::Bold))?;
            }
            queue!(out, Print(line), SetAttribute(Attribute::Reset))?;
        }
        out.flush()?;
        Ok(())
    }
}

pub(crate) fn navigate(position: &mut usize, last: usize, page: usize, key: Key) {
    *position = match key {
        Key::Up | Key::Char('k') | Key::BackTab => position.saturating_sub(1),
        Key::Down | Key::Char('j') | Key::Tab => position.saturating_add(1),
        Key::PageUp => position.saturating_sub(page),
        Key::PageDown => position.saturating_add(page),
        Key::Home | Key::Char('g') => 0,
        Key::End | Key::Char('G') => last,
        _ => *position,
    }
    .min(last);
}

/// Browse folders in the terminal, including over SSH or without a desktop.
pub fn pick_dir() -> Result<PathBuf> {
    let _screen = Screen::enter()?;
    let mut path = env::current_dir()?;
    loop {
        let mut dirs = std::fs::read_dir(&path)?
            .filter_map(Result::ok)
            .map(|e| e.path())
            .filter(|p| p.is_dir())
            .collect::<Vec<_>>();
        dirs.sort();
        let mut selected = 0;
        loop {
            let mut frame = Frame::new()?;
            frame.heading("Choose a workspace");
            frame.line(path.display().to_string(), Color::Yellow);
            let count = frame.remaining().saturating_sub(1).max(1);
            let start = (selected + 1usize).saturating_sub(count);
            for index in (start..=dirs.len()).take(count) {
                let name = if index == 0 {
                    "Use this directory".into()
                } else {
                    dirs[index - 1]
                        .file_name()
                        .unwrap_or_default()
                        .to_string_lossy()
                };
                frame.selected(&name, index == selected);
            }
            frame.draw("↑↓ select   Enter open   ← parent   Space use current   Esc cancel")?;
            match input(None)? {
                Input::Interrupt | Input::Key(Key::Esc) => {
                    anyhow::bail!("directory selection cancelled")
                }
                Input::Key(Key::Char(' ')) => return Ok(path),
                Input::Key(Key::Enter) if selected == 0 => return Ok(path),
                Input::Key(Key::Enter | Key::Right) if selected > 0 => {
                    path = dirs.swap_remove(selected - 1);
                    break;
                }
                Input::Key(Key::Left | Key::Backspace) => {
                    path.pop();
                    break;
                }
                Input::Key(k) => navigate(&mut selected, dirs.len(), count, k),
                _ => {}
            }
        }
    }
}

/// Split lazily at cell boundaries so a large diff only needs a viewport of
/// output strings. Every physical line, even a blank one, occupies a row.
pub(crate) fn wrapped(text: &str, width: usize) -> impl Iterator<Item = &str> {
    text.split('\n').flat_map(move |line| {
        let mut rest = Some(line);
        std::iter::from_fn(move || {
            let line = rest.take()?;
            let mut cells = 0;
            for (index, ch) in line.char_indices() {
                cells += ch.width().unwrap_or(1);
                if cells > width && index > 0 {
                    rest = Some(&line[index..]);
                    return Some(&line[..index]);
                }
            }
            Some(line)
        })
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn clips_by_terminal_cells_and_never_emits_escapes() {
        assert_eq!(clip("µ界abc", 4), "µ界…");
        assert_eq!(clip("界", 1), "…");
        assert_eq!(clip("\x1b[2J\nabc", 20), " [2J abc");
        assert_eq!(clip("x", 0), "");
    }

    #[test]
    fn navigation_clamps_including_empty_lists() {
        let mut selected = 30;
        navigate(&mut selected, 0, 8, Key::PageUp);
        assert_eq!(selected, 0);
        navigate(&mut selected, 4, 10, Key::PageDown);
        assert_eq!(selected, 4);
    }
}

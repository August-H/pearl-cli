use super::{Catalog, Model, Provider};
use crate::ui::{Frame, Input, Screen, input, navigate};
use anyhow::Result;
use crossterm::event::KeyCode as Key;

#[derive(Clone, Copy)]
struct Row<'a> {
    catalog: &'a Catalog,
    model: Option<&'a Model>,
}

fn rows<'a>(catalogs: &'a [Catalog], lab: Option<Provider>, query: &str) -> Vec<Row<'a>> {
    let mut rows = Vec::new();
    for c in catalogs.iter().filter(|c| !c.models.is_empty()) {
        if lab.is_none() && query.trim().is_empty() {
            rows.push(Row {
                catalog: c,
                model: None,
            });
        } else if lab.is_none_or(|p| c.provider == p) {
            rows.extend(c.models.iter().filter(|m| m.matches(query)).map(|m| Row {
                catalog: c,
                model: Some(m),
            }));
        }
    }
    rows
}

pub(super) fn pick<'a>(
    catalogs: &'a [Catalog],
    provider: Provider,
    current: &str,
    note: &str,
) -> Result<Option<(Provider, &'a Model)>> {
    let _screen = Screen::enter()?;
    let mut lab = None;
    let mut query = String::new();
    let mut filtering = false;
    let mut selection = None;
    loop {
        let visible = rows(catalogs, lab, &query);
        let last = visible.len().saturating_sub(1);
        let active = |row: &Row<'a>| {
            row.catalog.provider == provider && row.model.is_none_or(|m| m.id == current)
        };
        let mut pos = selection
            .unwrap_or_else(|| visible.iter().position(active).unwrap_or_default())
            .min(last);
        let mut frame = Frame::new()?;
        frame.heading(lab.map_or("Choose a model", Provider::label));
        frame.text(format!(
            "Search  {query}{}",
            if filtering { "_" } else { "" }
        ));
        let count = frame
            .remaining()
            .saturating_sub(1 + usize::from(!note.is_empty()))
            .max(1);
        let start = pos
            .saturating_sub(count / 2)
            .min(visible.len().saturating_sub(count));
        if visible.is_empty() {
            frame.text("No matching models");
        }
        for (index, row) in visible.iter().enumerate().skip(start).take(count) {
            let c = row.catalog;
            let label = match row.model {
                None => format!("{}   {} models  ›", c.title(), c.models.len()),
                Some(m) if lab.is_none() => format!("{}  ·  {}", c.title(), m.display()),
                Some(m) if !m.name.is_empty() && m.name != m.id => {
                    format!("{}   {}", m.display(), m.id)
                }
                Some(m) => m.display(),
            };
            frame.selected(
                &format!("{} {label}", if active(row) { "●" } else { " " }),
                pos == index,
            );
        }
        if !note.is_empty() {
            frame.text(note);
        }
        frame.draw("↑↓ navigate   / search   Enter select   Esc back")?;
        match input(None)? {
            Input::Interrupt => return Ok(None),
            Input::Key(Key::Esc | Key::Char('\x15')) if filtering || !query.is_empty() => {
                query.clear();
                filtering = false;
                selection = None;
            }
            Input::Key(Key::Backspace) if filtering => {
                filtering = query.pop().is_some();
                selection = Some(0);
            }
            Input::Key(Key::Esc | Key::Left | Key::Backspace) if lab.is_some() => {
                selection = catalogs
                    .iter()
                    .filter(|c| !c.models.is_empty())
                    .position(|c| Some(c.provider) == lab);
                lab = None;
                query.clear();
                filtering = false;
            }
            Input::Key(Key::Esc) => return Ok(None),
            Input::Key(key @ (Key::Enter | Key::Right)) => {
                if let Some(row) = visible.get(pos) {
                    if let Some(model) = row.model {
                        if key == Key::Enter {
                            return Ok(Some((row.catalog.provider, model)));
                        }
                        continue;
                    }
                    lab = Some(row.catalog.provider);
                    selection = None;
                    filtering = false;
                    query.clear();
                }
            }
            Input::Key(Key::Char('/')) if !filtering => filtering = true,
            Input::Key(Key::Char(c))
                if !c.is_control() && (filtering || !matches!(c, 'j' | 'k')) =>
            {
                filtering = true;
                query.push(c);
                selection = Some(0);
            }
            Input::Paste(s) => {
                filtering = true;
                query.extend(s.chars().filter(|c| !c.is_control()));
                selection = Some(0);
            }
            Input::Key(k) => {
                navigate(&mut pos, last, count, k);
                selection = Some(pos);
            }
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn search_across_labs_or_only_inside_selected_lab() {
        let catalogs: Vec<Catalog> = serde_json::from_value(json!([
            {"lab":"openai","provider":"chatgpt","login":"chatgpt","connected":true,"models":[{"id":"a-fast"}]},
            {"lab":"anthropic","provider":"claude","login":"claude","connected":true,"models":[{"id":"b-fast"},{"id":"b-max"}]},
            {"lab":"google","provider":"antigravity","login":"antigravity","connected":false}
        ])).unwrap();
        let labs = rows(&catalogs, None, "");
        assert_eq!(labs.len(), 2);
        assert!(labs.iter().all(|row| row.model.is_none()));
        assert_eq!(rows(&catalogs, None, "fast").len(), 2);
        let picked = rows(&catalogs, Some(Provider::Claude), "FAST");
        assert_eq!(picked.len(), 1);
        assert_eq!(picked[0].model.unwrap().id, "b-fast");
    }
}

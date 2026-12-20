use super::{Provider, bridge, models, text};
use anyhow::{Context, Result, ensure};
use chrono::{DateTime, Utc};
use serde::Deserialize;
use std::env;

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Account {
    email: String,
    active: bool,
    connected: bool,
    plan_usage: bool,
    refresh: bool,
    error: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Window {
    label: String,
    used_percent: f64,
    resets_at: String,
    unreported: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Usage {
    status: String,
    account: String,
    plan: String,
    windows: Option<Vec<Window>>,
    error: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Report {
    accounts: Option<Vec<Account>>,
    accounts_error: String,
    #[serde(rename = "ChatGPT")]
    chatgpt: Usage,
    claude: Usage,
    antigravity: Usage,
}

impl Report {
    fn accounts(&self) -> &[Account] {
        self.accounts.as_deref().unwrap_or_default()
    }

    fn usage(&self, provider: Provider) -> &Usage {
        match provider {
            Provider::ChatGpt => &self.chatgpt,
            Provider::Claude => &self.claude,
            Provider::Antigravity => &self.antigravity,
        }
    }
}

fn reset_at(value: &str, now: DateTime<Utc>) -> String {
    let Ok(reset) = DateTime::parse_from_rfc3339(value) else {
        return String::new();
    };
    if reset.timestamp() == -62135596800 {
        return String::new();
    } // Go time.Time{}.
    let ms = reset.signed_duration_since(now).num_milliseconds();
    if ms <= 0 {
        return "  resetting now".into();
    }
    let minutes = (ms + 59999) / 60000;
    match minutes {
        0..60 => format!("  resets in {minutes}m"),
        60..1440 => format!("  resets in {}h {}m", minutes / 60, minutes % 60),
        _ => format!("  resets in {}d {}h", minutes / 1440, minutes / 60 % 24),
    }
}

impl Usage {
    fn title(&self, provider: Provider) -> String {
        if self.status == "api" {
            return format!("API ({})", provider.label());
        }
        let mut title = provider.billing().to_string();
        let mut plan = text(self.plan.trim());
        if let Some(letter) = plan.get_mut(..1) {
            letter.make_ascii_uppercase();
        }
        if !plan.is_empty() {
            title.push_str(&format!(" ({plan})"));
        }
        title
    }

    fn print_limits(&self) {
        if self.status == "api" {
            println!("  Billed per token, so there are no plan limits to show.");
            return;
        }
        if self.status != "ok" {
            println!("  Limits unavailable: {}", text(&self.error));
            return;
        }
        let windows = self.windows.as_deref().unwrap_or_default();
        if windows.is_empty() {
            println!("  No limits reported.");
        }
        let width = windows
            .iter()
            .map(|w| w.label.chars().count())
            .max()
            .unwrap_or_default();
        let now = Utc::now();
        for window in windows {
            let label = text(&window.label);
            if window.unreported {
                println!("  {label:width$}  Not reported");
                continue;
            }
            let left = (100. - window.used_percent).clamp(0., 100.);
            let filled = (left / 5.).round() as usize;
            println!(
                "  {label:width$}  {}{}  {left:3.0}% left{}",
                "█".repeat(filled),
                "░".repeat(20 - filled),
                reset_at(&window.resets_at, now)
            );
        }
    }

    // Codex can be signed into a different account from the one Pearl uses.
    fn chatgpt_note(&self, email: &str) -> Option<String> {
        match self.status.as_str() {
            "api" => {
                Some("Pearl reads ChatGPT limits from Codex, which is using an API key.".into())
            }
            "ok" if self.account.is_empty() => {
                Some("Codex didn't report which account is signed in.".into())
            }
            "ok" if !self.account.eq_ignore_ascii_case(email) => Some(format!(
                "Pearl reads ChatGPT limits from Codex, which is signed in to {}.",
                text(&self.account)
            )),
            "ok" => None,
            _ => Some(text(&self.error)),
        }
    }
}

pub(super) fn show(name: Option<&String>) -> Result<()> {
    let provider = match name {
        Some(name) => Provider::parse(name)?,
        None => models::current()?
            .0
            .context("No model is selected yet. Run `pearl model` or specify a provider.")?,
    };
    let report: Report = bridge(&["usage", provider.id()])?;
    let usage = report.usage(provider);
    ensure!(
        matches!(usage.status.as_str(), "ok" | "api"),
        "{}",
        text(&usage.error)
    );
    if usage.status == "api" {
        println!("API");
    } else {
        println!("{}", usage.title(provider));
    }
    usage.print_limits();
    if provider == Provider::ChatGpt
        && !usage.account.is_empty()
        && let Some(active) = report
            .accounts()
            .iter()
            .find(|a| a.active && !a.email.is_empty())
        && !active.email.eq_ignore_ascii_case(&usage.account)
    {
        println!(
            "These limits are for {}. Pearl's jobs use {}.",
            text(&usage.account),
            text(&active.email)
        );
    }
    Ok(())
}

fn account_header(title: &str, email: &str, active: bool) {
    print!("{title}");
    if !email.is_empty() {
        print!(" · {}", text(email));
    }
    if active {
        print!(" · in use");
    }
    println!();
}

pub(super) fn accounts() -> Result<()> {
    let report: Report = bridge(&["accounts"])?;
    let selected = models::current()?.0.unwrap_or_default();
    let codex = &report.chatgpt;
    let mut shown = false;
    let mut matched = false;
    for a in report.accounts().iter().filter(|a| a.connected) {
        shown = true;
        let active = a.active && selected == Provider::ChatGpt;
        if let Some(note) = codex.chatgpt_note(&a.email) {
            account_header(Provider::ChatGpt.billing(), &a.email, active);
            println!("  Limits unavailable: {note}");
        } else {
            account_header(&codex.title(Provider::ChatGpt), &codex.account, active);
            codex.print_limits();
            matched = true;
        }
    }
    if !report.accounts_error.is_empty() {
        println!(
            "Couldn't read Pearl's sign-ins: {}",
            text(&report.accounts_error)
        );
        shown = true;
    }
    for p in [Provider::ChatGpt, Provider::Claude, Provider::Antigravity] {
        let u = report.usage(p);
        if u.status == "signed_out"
            || p == Provider::ChatGpt && (matched || shown && u.status != "ok")
        {
            continue;
        }
        shown = true;
        account_header(
            &u.title(p),
            &u.account,
            p != Provider::ChatGpt && p == selected,
        );
        if p == Provider::ChatGpt && u.status == "ok" {
            println!("  Codex sign-in only");
        }
        u.print_limits();
    }
    if !shown {
        println!(
            "No accounts are signed in. Run `pearl auth login chatgpt`, `claude` or `antigravity`."
        );
    }
    Ok(())
}

fn selection() -> Result<()> {
    let (provider, model) = models::current()?;
    let provider = provider.unwrap_or_default();
    let api = provider == Provider::Claude
        && env::var("ANTHROPIC_API_KEY").is_ok_and(|s| !s.trim().is_empty());
    println!("Billing: {}", if api { "API" } else { provider.billing() });
    if !model.is_empty() {
        println!("Model: {}", models::label(provider, &model));
    }
    Ok(())
}

pub(super) fn auth_accounts() -> Result<()> {
    let report: Report = bridge(&["auth-accounts"])?;
    ensure!(
        report.accounts_error.is_empty(),
        "{}",
        text(&report.accounts_error)
    );
    for (idx, a) in report.accounts().iter().enumerate() {
        let number = idx + 1;
        let state = if a.refresh {
            "refresh required"
        } else if !a.connected {
            "signed out"
        } else if !a.error.is_empty() {
            "could not check"
        } else {
            "connected"
        };
        println!(
            "{} {number}  {}  {state}",
            if a.active { "*" } else { " " },
            text(&a.email)
        );
        if a.refresh || !a.connected {
            println!("  To refresh this account, run `pearl auth login {number}`.");
        } else if !a.error.is_empty() {
            println!("  {}", text(&a.error));
        } else if a.plan_usage {
            println!("  ChatGPT plan usage is enabled.");
        }
    }
    if report.accounts().is_empty() {
        println!("ChatGPT is not connected. Run `pearl auth login chatgpt`.");
    }
    for p in [Provider::Claude, Provider::Antigravity] {
        if report.usage(p).status == "ok" {
            println!("{}: signed in", p.label());
        } else {
            println!(
                "{}: not signed in. Run `pearl auth login {}`.",
                p.label(),
                p.id()
            );
        }
    }
    selection()?;
    if !report.accounts().is_empty() {
        println!("Manage usage: https://chatgpt.com/#settings/Usage");
    }
    Ok(())
}

fn auth_row(provider: Provider, state: &str, detail: &str) {
    let marker = match state {
        "Signed in" => "●",
        "Signed out" => "○",
        _ => "!",
    };
    print!("\n{marker} {:14}{state}", provider.label());
    if !detail.is_empty() {
        print!("  {}", text(detail));
    }
    println!();
}

pub(super) fn status() -> Result<()> {
    let report: Report = bridge(&["auth-status"])?;
    let chat = Provider::ChatGpt;
    if !report.accounts_error.is_empty() {
        auth_row(chat, "Could not check", &report.accounts_error);
    } else if let Some((idx, a)) = report.accounts().iter().enumerate().find(|(_, a)| a.active) {
        let detail = format!("#{} · {}", idx + 1, a.email);
        if a.refresh || !a.connected {
            auth_row(
                chat,
                if a.refresh {
                    "Refresh required"
                } else {
                    "Signed out"
                },
                &detail,
            );
            println!("  pearl auth login {}", idx + 1);
        } else if !a.error.is_empty() {
            auth_row(chat, "Could not check", &detail);
            println!("  {}", text(&a.error));
        } else {
            auth_row(chat, "Signed in", &detail);
            if let Some(note) = report.chatgpt.chatgpt_note(&a.email) {
                println!("  Limits unavailable: {note}");
            } else {
                report.chatgpt.print_limits();
            }
        }
    } else if report.accounts().is_empty() {
        auth_row(chat, "Signed out", "pearl auth login chatgpt");
    } else {
        auth_row(
            chat,
            "None selected",
            "pearl auth accounts  ·  pearl auth use <number>",
        );
    }
    for p in [Provider::Claude, Provider::Antigravity] {
        let u = report.usage(p);
        let state = match u.status.as_str() {
            "signed_out" => "Signed out",
            "refresh" => "Refresh required",
            _ => "Signed in",
        };
        auth_row(p, state, &u.account);
        if state == "Signed in" {
            u.print_limits();
        } else {
            println!("  pearl auth login {}", p.id());
        }
    }
    println!();
    selection()?;
    ensure!(
        report.accounts_error.is_empty(),
        "could not read ChatGPT sign-ins"
    );
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reset_times_and_missing_windows() {
        let now = DateTime::parse_from_rfc3339("2026-01-01T00:00:00Z")
            .unwrap()
            .to_utc();
        assert_eq!(reset_at("2026-01-01T01:30:01Z", now), "  resets in 1h 31m");
        assert_eq!(reset_at("0001-01-01T00:00:00Z", now), "");
        assert_eq!(reset_at("2026-01-03T01:00:00Z", now), "  resets in 2d 1h");
    }

    #[test]
    fn never_attribute_codex_quota_to_another_account() {
        let u: Usage = serde_json::from_str(r#"{"Status":"ok","Account":"test@example.com","Windows":null,"Error":"","Plan":"pro"}"#).unwrap();
        assert_eq!(u.chatgpt_note("Test@example.com"), None);
        assert!(
            u.chatgpt_note("other@example.com")
                .unwrap()
                .contains("test@example.com")
        );
        assert_eq!(u.title(Provider::ChatGpt), "ChatGPT subscription (Pro)");
    }
}

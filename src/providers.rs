//! Provider commands. Interactive authentication and live account probes use
//! the worker's provider clients. Cached model operations run entirely here.
mod models;
mod usage;

use anyhow::{Context, Result, bail, ensure};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use std::process::Stdio;

pub use models::catalogs;

pub fn selected() -> Result<(String, String)> {
    let (provider, id) = models::current()?;
    Ok((provider.unwrap_or_default().id().into(), id))
}

#[derive(Debug, Default, Deserialize, Serialize, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
enum Provider {
    #[default]
    ChatGpt,
    Claude,
    Antigravity,
}

impl Provider {
    fn parse(name: &str) -> Result<Self> {
        match name.trim().to_ascii_lowercase().as_str() {
            "chatgpt" | "openai" | "codex" => Ok(Self::ChatGpt),
            "claude" | "anthropic" => Ok(Self::Claude),
            "antigravity" | "gemini" => Ok(Self::Antigravity),
            _ => bail!("Usage: specify chatgpt, claude or antigravity. Unknown provider {name:?}"),
        }
    }

    fn id(self) -> &'static str {
        match self {
            Self::ChatGpt => "chatgpt",
            Self::Claude => "claude",
            Self::Antigravity => "antigravity",
        }
    }

    fn label(self) -> &'static str {
        match self {
            Self::ChatGpt => "ChatGPT",
            Self::Claude => "Claude Code",
            Self::Antigravity => "Antigravity",
        }
    }

    fn billing(self) -> &'static str {
        match self {
            Self::ChatGpt => "ChatGPT subscription",
            Self::Claude => "Claude subscription",
            Self::Antigravity => "Gemini subscription",
        }
    }
}

fn bridge<T: DeserializeOwned>(request: &[&str]) -> Result<T> {
    let output = crate::compat_command()?
        .arg("provider-bridge")
        .args(request)
        .stdin(Stdio::null())
        .stderr(Stdio::inherit())
        .output()
        .context("could not start the provider client")?;
    ensure!(
        output.status.success(),
        "provider request failed ({})",
        output.status
    );
    serde_json::from_slice(&output.stdout).context("invalid provider response")
}

pub fn run(args: &[String]) -> Result<()> {
    let tail = &args[1..];
    if tail == ["help"] || (args[0] == "auth" && tail.is_empty()) {
        return crate::help(&args[..1]);
    }
    match args[0].as_str() {
        "model" => models::run(tail),
        "usage" if tail.len() <= 1 => usage::show(tail.first()),
        "accounts" if tail.is_empty() => usage::accounts(),
        "auth" => {
            let action = tail
                .first()
                .map(|s| s.trim().to_ascii_lowercase())
                .unwrap_or_default();
            match (action.as_str(), tail.get(1..).unwrap_or_default()) {
                ("accounts", []) => usage::auth_accounts(),
                ("status", []) => usage::status(),
                ("status", [target]) => {
                    let provider = Provider::parse(target)?;
                    if provider == Provider::ChatGpt && !target.trim().eq_ignore_ascii_case("codex")
                    {
                        usage::status()
                    } else {
                        crate::compat(args)
                    }
                }
                // Keep browser callbacks, account selection, and credential
                // rotation inside the same locked store as the worker.
                ("login" | "logout" | "use", [_, ..]) => crate::compat(args),
                _ => bail!(
                    "Usage: pearl auth <login|logout|status|accounts|use> [provider or account]"
                ),
            }
        }
        "usage" => bail!("Usage: pearl usage [chatgpt|claude|antigravity]"),
        _ => bail!("Usage: pearl accounts"),
    }
}

// Provider-controlled strings must stay on one terminal line.
fn text(s: &str) -> String {
    crate::clean(s).replace(['\n', '\t'], " ")
}

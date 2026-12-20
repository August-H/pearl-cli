use super::{Provider, bridge, text};
use anyhow::{Context, Result, bail, ensure};
use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use serde_json::{
    Value, json,
    value::{RawValue, to_raw_value},
};
use std::collections::BTreeMap;
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use tempfile::NamedTempFile;

mod picker;

const CACHE: &str = "model_catalogs.json";
const SETTINGS: &str = "settings.json";

#[derive(Deserialize, Serialize, Clone)]
struct Model {
    #[serde(alias = "ID")]
    id: String,
    #[serde(default, alias = "Name")]
    name: String,
}

impl Model {
    fn display(&self) -> String {
        text(if self.name.trim().is_empty() {
            &self.id
        } else {
            &self.name
        })
    }
    fn matches(&self, query: &str) -> bool {
        if query.is_empty() {
            return true;
        }
        // A lab prefix like "anthropic/" should not match the entire lab.
        let slug = self.id.split_once('/').map_or(self.id.as_str(), |(_, s)| s);
        let name = self
            .name
            .split_once(": ")
            .map_or(self.name.as_str(), |(_, s)| s);
        let search = format!("{slug} {name}").to_lowercase();
        query
            .to_lowercase()
            .split_whitespace()
            .all(|word| search.contains(word))
    }
}

#[derive(Deserialize, Serialize)]
struct Catalog {
    lab: String,
    provider: Provider,
    login: String,
    connected: bool,
    #[serde(default)]
    models: Vec<Model>,
    #[serde(default)]
    stale: bool,
    #[serde(default)]
    error: String,
    #[serde(default, skip_serializing)]
    retryable: bool,
}

impl Catalog {
    fn title(&self) -> &'static str {
        match self.provider {
            Provider::ChatGpt => "OpenAI",
            Provider::Claude => "Anthropic",
            Provider::Antigravity => "Google",
        }
    }

    fn recover(&mut self, previous: &[Self]) {
        if self.retryable
            && !self.error.is_empty()
            && let Some(old) = previous
                .iter()
                .find(|c| c.provider == self.provider && !c.models.is_empty())
        {
            self.models.clone_from(&old.models);
            self.stale = true;
        }
    }
}

#[derive(Deserialize, Serialize)]
struct Saved {
    fetched_at: String,
    catalogs: Vec<Catalog>,
}

impl Saved {
    fn needs_refresh(&self) -> bool {
        self.catalogs.iter().any(|c| c.stale || !c.error.is_empty())
            || DateTime::parse_from_rfc3339(&self.fetched_at).map_or(true, |dt| {
                Utc::now().signed_duration_since(dt).num_minutes() >= 5
            })
    }
}

fn read_file(path: &Path) -> Result<Option<Vec<u8>>> {
    let mut opts = OpenOptions::new();
    opts.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
    }
    let file = match opts.open(path) {
        Ok(file) => file,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(e).with_context(|| format!("open {}", path.display())),
    };
    ensure!(
        file.metadata()?.is_file(),
        "expected a regular file at {}",
        path.display()
    );
    const LIMIT: u64 = 16 << 20;
    let mut data = Vec::new();
    file.take(LIMIT + 1).read_to_end(&mut data)?;
    ensure!(
        data.len() as u64 <= LIMIT,
        "{} exceeds 16 MiB",
        path.display()
    );
    Ok(Some(data))
}

fn write_file(path: &Path, data: &impl Serialize) -> Result<()> {
    let mut file = NamedTempFile::new_in(path.parent().context("invalid configuration path")?)?;
    serde_json::to_writer_pretty(&mut file, data)?;
    file.write_all(b"\n")?;
    file.as_file().sync_all()?;
    file.persist(path)?;
    Ok(())
}

fn lock_file(dir: &Path, name: &str) -> Result<File> {
    let mut opts = OpenOptions::new();
    opts.read(true).write(true).create(true).truncate(false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600)
            .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
    }
    let file = opts.open(dir.join(format!("{name}.lock")))?;
    ensure!(file.metadata()?.is_file(), "invalid {name} lock");
    Ok(file)
}

fn cached() -> Option<Saved> {
    let path = crate::config_dir().ok()?.join(CACHE);
    let data = read_file(&path).ok()??;
    let saved: Saved = serde_json::from_slice(&data).ok()?;
    saved
        .catalogs
        .iter()
        .any(|c| !c.models.is_empty())
        .then_some(saved)
}

fn refresh() -> Result<Vec<Catalog>> {
    let mut fresh: Vec<Catalog> = bridge(&["models"])?;
    if let Some(previous) = cached() {
        for c in &mut fresh {
            c.recover(&previous.catalogs);
        }
    }
    let saved = Saved {
        fetched_at: Utc::now().to_rfc3339(),
        catalogs: fresh,
    };
    if let Ok(dir) = crate::ensure_config() {
        let _ = write_file(&dir.join(CACHE), &saved);
    }
    Ok(saved.catalogs)
}

fn update_cache() -> Result<()> {
    let lock = lock_file(&crate::ensure_config()?, CACHE)?;
    match lock.try_lock() {
        Ok(()) => {
            refresh()?;
            Ok(())
        }
        Err(fs::TryLockError::WouldBlock) => Ok(()),
        Err(e) => Err(e.into()),
    }
}

fn check_in_background() -> Result<()> {
    let mut cmd = Command::new(std::env::current_exe()?);
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        cmd.process_group(0);
    }
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x00000008 | 0x00000200);
    }
    let mut child = cmd
        .args(["model", "--update-cache"])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()?;
    std::thread::spawn(move || {
        let _ = child.wait();
    });
    Ok(())
}

fn load(force: bool, requested: Option<&str>) -> Result<Vec<Catalog>> {
    if !force && let Some(saved) = cached() {
        if let Some(id) = requested {
            if !saved
                .catalogs
                .iter()
                .any(|c| c.models.iter().any(|m| m.id == id))
            {
                return refresh();
            }
        } else if saved.needs_refresh() {
            let _ = check_in_background();
        }
        return Ok(saved.catalogs);
    }
    refresh()
}

pub fn catalogs() -> Result<Vec<Value>> {
    load(false, None)?
        .into_iter()
        .map(|c| Ok(serde_json::to_value(c)?))
        .collect()
}

pub(super) fn label(provider: Provider, id: &str) -> String {
    if let Some(saved) = cached()
        && let Some(c) = saved.catalogs.iter().find(|c| c.provider == provider)
        && let Some(m) = c.models.iter().find(|m| m.id == id)
    {
        return m.display();
    }
    text(id)
}

pub(super) fn current() -> Result<(Option<Provider>, String)> {
    let Some(data) = read_file(&crate::config_dir()?.join(SETTINGS))? else {
        return Ok((None, String::new()));
    };
    let settings: Value = serde_json::from_slice(&data).context("invalid settings.json")?;
    let selected = settings["provider"].as_str().unwrap_or_default();
    let provider = if selected.is_empty() {
        Provider::default()
    } else {
        Provider::parse(selected)?
    };
    let model = settings[format!("{}_model", provider.id())]
        .as_str()
        .unwrap_or_default()
        .trim();
    Ok((
        (!selected.is_empty() || !model.is_empty()).then_some(provider),
        model.into(),
    ))
}

fn save(dir: &Path, provider: Provider, id: &str) -> Result<PathBuf> {
    ensure!(
        !id.trim().is_empty() && !id.contains(char::is_control),
        "invalid model ID"
    );
    let lock = lock_file(dir, SETTINGS)?;
    lock.lock()?;
    let path = dir.join(SETTINGS);
    // Preserve policy fields verbatim, including numeric values and keys this
    // version doesn't recognize. Set the provider and its model atomically.
    let data = match read_file(&path)? {
        Some(data) => data,
        None => serde_json::to_vec(&json!({
            "username":"","provider":"chatgpt","max_concurrency":1,
            "max_depth":30,"max_job_seconds":1800,"max_file_bytes":4194304,
            "context_compaction_tokens":12000,"context_keep_tokens":4000,
            "approved_workspace_roots":[],"mode":"default"
        }))?,
    };
    let mut settings: BTreeMap<String, Box<RawValue>> =
        serde_json::from_slice(&data).context("invalid settings.json")?;
    if let Some(value) = settings.get("provider") {
        let provider: String =
            serde_json::from_str(value.get()).context("invalid provider in settings.json")?;
        ensure!(
            matches!(provider.as_str(), "" | "chatgpt" | "claude" | "antigravity"),
            "invalid provider in settings.json"
        );
    }
    settings.insert("provider".into(), to_raw_value(&provider)?);
    settings.insert(format!("{}_model", provider.id()), to_raw_value(id.trim())?);
    write_file(&path, &settings)?;
    Ok(path)
}

fn notice(catalogs: &[Catalog]) -> String {
    let mut notes = Vec::new();
    let mut logins = Vec::new();
    for c in catalogs {
        if !c.error.is_empty() {
            notes.push(format!(
                "Couldn't load {} models: {}",
                c.title(),
                text(&c.error)
            ));
        } else if !c.connected {
            logins.push(c.provider.id());
        }
    }
    if !logins.is_empty() {
        notes.push(format!(
            "Sign in for more models: pearl auth login {}",
            logins.join("|")
        ));
    }
    notes.join(" · ")
}

fn list(catalogs: &[Catalog], selected: Provider, current: &str, query: &str) -> Result<()> {
    if !current.is_empty()
        && (query.is_empty()
            || catalogs
                .iter()
                .any(|c| c.models.iter().any(|m| m.id == current && m.matches(query))))
    {
        println!("Current: {}", text(current));
    }
    let mut shown = false;
    for c in catalogs {
        let rows: Vec<_> = c.models.iter().filter(|m| m.matches(query)).collect();
        let Some(width) = rows.iter().map(|m| m.id.chars().count()).max() else {
            continue;
        };
        shown = true;
        println!("\n★ {}", c.title());
        for m in rows {
            let marker = if m.id == current && c.provider == selected {
                "* "
            } else {
                "  "
            };
            let id = text(&m.id);
            let name = m.display();
            if name.eq_ignore_ascii_case(&id) {
                println!("{marker}{id}");
            } else {
                println!("{marker}{id:width$}  {name}");
            }
        }
    }
    ensure!(
        shown,
        "no models match {query:?}. Run `pearl model --list` to see all models"
    );
    Ok(())
}

pub(super) fn run(args: &[String]) -> Result<()> {
    if args == ["--update-cache"] {
        return update_cache();
    }
    let options = crate::Flags::parse(args, &["--refresh", "--list"], &["--search", "--set"])?;
    ensure!(
        options.positionals.is_empty(),
        "Usage: pearl model [--list] [--search <query> | --set <model-id>] [--refresh]"
    );
    let force = options.has("--refresh");
    let query = options.get("--search").unwrap_or_default().trim();
    let show = options.has("--list") || !query.is_empty();
    let set = options.get("--set").map(str::trim);
    ensure!(
        !query.starts_with('-') && !set.is_some_and(|id| id.starts_with('-')),
        "Usage: --search and --set require a value"
    );
    ensure!(
        query.is_empty() || set.is_none(),
        "Usage: --search cannot be used with --set"
    );
    let catalogs = load(force, set)?;
    let note = notice(&catalogs);
    if !catalogs.iter().any(|c| !c.models.is_empty()) {
        if !note.is_empty() {
            bail!("{note}");
        }
        bail!("No models are available from your signed-in accounts.");
    }
    let (selected, current) = current()?;
    let provider = selected.unwrap_or_default();
    let (provider, model) = if let Some(id) = set {
        let choice = catalogs.iter().find_map(|c| {
            c.models
                .iter()
                .find(|m| m.id == id)
                .map(|m| (c.provider, m))
        });
        choice.with_context(|| {
            format!("model {id:?} isn't offered by your signed-in accounts. Run `pearl model --list`. {note}")
        })?
    } else if show || !crate::ui::interactive() {
        if !note.is_empty() {
            eprintln!("{note}");
        }
        return list(&catalogs, provider, &current, query);
    } else {
        let Some(choice) = picker::pick(&catalogs, provider, &current, &note)? else {
            println!(
                "Model unchanged: {}",
                if current.is_empty() {
                    "(unset)".into()
                } else {
                    text(&current)
                }
            );
            return Ok(());
        };
        choice
    };
    let path = save(&crate::ensure_config()?, provider, &model.id)?;
    println!("Model: {}\nSaved to {}", model.display(), path.display());
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cache_interoperability_and_search() {
        let legacy: Saved = serde_json::from_value(json!({
            "fetched_at":"2099-01-01T00:00:00Z",
            "catalogs":[{"provider":"chatgpt","lab":"openai","login":"chatgpt","connected":true,
                "models":[{"ID":"openai/fast-7","Name":"OpenAI: Fast Seven"}]}]
        }))
        .unwrap();
        assert!(!legacy.needs_refresh());
        let m = &legacy.catalogs[0].models[0];
        assert!(m.matches("seven FAST-7"));
        assert!(!m.matches("openai"));
        assert_eq!(serde_json::to_value(m).unwrap()["id"], "openai/fast-7");
    }

    #[test]
    fn stale_catalog_only_survives_transient_failures() {
        let old: Catalog = serde_json::from_value(json!({"provider":"claude","lab":"anthropic","login":"claude","connected":true,"models":[{"id":"opus"}]})).unwrap();
        let mut failed: Catalog = serde_json::from_value(json!({"provider":"claude","lab":"anthropic","login":"claude","connected":false,"error":"expired"})).unwrap();
        failed.recover(std::slice::from_ref(&old));
        assert!(failed.models.is_empty());
        failed.retryable = true;
        failed.recover(&[old]);
        assert!(failed.stale);
        assert_eq!(failed.models[0].id, "opus");
    }

    #[test]
    fn save_preserves_unknown_policy_and_invalid_input() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join(SETTINGS);
        fs::write(
            &path,
            r#"{"provider":"chatgpt","max_tokens":1234567890123456789,"outside_access":"deny"}"#,
        )
        .unwrap();
        save(temp.path(), Provider::Claude, "opus").unwrap();
        save(temp.path(), Provider::ChatGpt, "fast").unwrap();
        let result: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(result["max_tokens"], 1234567890123456789i64);
        assert_eq!(result["outside_access"], "deny");
        assert_eq!(result["claude_model"], "opus");
        assert_eq!(result["provider"], "chatgpt");
        assert_eq!(result["chatgpt_model"], "fast");
        fs::write(&path, b"{").unwrap();
        assert!(save(temp.path(), Provider::Claude, "opus").is_err());
        assert_eq!(fs::read(&path).unwrap(), b"{");
    }

    #[cfg(unix)]
    #[test]
    fn refuse_settings_symlink() {
        let temp = tempfile::tempdir().unwrap();
        let source = temp.path().join("elsewhere");
        fs::write(&source, b"{}").unwrap();
        std::os::unix::fs::symlink(&source, temp.path().join(SETTINGS)).unwrap();
        assert!(save(temp.path(), Provider::Claude, "opus").is_err());
        assert_eq!(fs::read(&source).unwrap(), b"{}");
    }
}

//! Lifecycle of the bundled Pearl worker. CLI-only invocations do not start
//! the Go runtime or touch the embedded executable.
use crate::{api, clean};
use anyhow::{Context, Result, bail, ensure};
#[cfg(feature = "bundled-engine")]
use sha2::{Digest, Sha256};
#[cfg(feature = "bundled-engine")]
use std::io;
#[cfg(unix)]
use std::os::unix::{
    fs::{DirBuilderExt, MetadataExt, OpenOptionsExt, PermissionsExt},
    process::CommandExt,
};
use std::{
    env, fs,
    path::{Path, PathBuf},
    process::{Command, Stdio},
    thread,
    time::{Duration, Instant},
};

fn override_path(key: &str) -> Result<Option<PathBuf>> {
    let Some(raw) = env::var_os(key) else {
        return Ok(None);
    };
    let value = raw.to_str().context("invalid path encoding")?;
    ensure!(
        !value.contains(char::is_control),
        "{key} contains invalid control characters"
    );
    Ok(if value.trim().is_empty() {
        None
    } else {
        Some(std::path::absolute(value.trim())?)
    })
}

pub fn config_dir() -> Result<PathBuf> {
    let dir = if let Some(dir) = override_path("PEARL_CONFIG_DIR")? {
        dir
    } else {
        #[cfg(target_os = "macos")]
        let parent = env::home_dir().map(|home| home.join("Library/Application Support"));
        #[cfg(windows)]
        let parent = env::var_os("APPDATA").map(PathBuf::from);
        #[cfg(not(any(target_os = "macos", windows)))]
        let parent = override_path("XDG_CONFIG_HOME")?
            .or_else(|| env::home_dir().map(|p| p.join(".config")));
        parent
            .context("set PEARL_CONFIG_DIR to your private config directory")?
            .join("pearl")
    };
    ensure!(dir.file_name().is_some(), "invalid Pearl config directory");
    Ok(dir)
}

pub fn socket_path() -> Result<PathBuf> {
    let config = config_dir()?;
    Ok(override_path("PEARL_SOCKET")?.unwrap_or_else(|| config.join("pearl.sock")))
}

fn private_dir(dir: &Path) -> Result<()> {
    let mut builder = fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    builder.mode(0o700);
    builder.create(dir)?;
    let info = fs::symlink_metadata(dir)?;
    ensure!(
        info.is_dir() && !info.is_symlink(),
        "expected a directory without links at {}",
        dir.display()
    );
    #[cfg(windows)]
    {
        use std::os::windows::fs::MetadataExt;
        ensure!(
            info.file_attributes() & 0x400 == 0,
            "unexpected directory reparse point"
        );
    }
    let real = dir.canonicalize()?;
    ensure!(
        real.parent().is_some()
            && !env::home_dir()
                .and_then(|p| p.canonicalize().ok())
                .is_some_and(|home| home == real),
        "refusing to use the home or root directory for Pearl config"
    );
    #[cfg(unix)]
    {
        let file = fs::File::options()
            .read(true)
            .custom_flags(libc::O_DIRECTORY | libc::O_NOFOLLOW)
            .open(dir)?;
        ensure!(
            file.metadata()?.uid() == rustix::process::getuid().as_raw(),
            "Pearl config directory is owned by another user"
        );
        if info.mode() & 0o7777 != 0o700 {
            file.set_permissions(fs::Permissions::from_mode(0o700))?;
        }
    }
    #[cfg(windows)]
    crate::windows_acl::restrict(dir)?;
    Ok(())
}

pub fn ensure_config() -> Result<PathBuf> {
    let dir = config_dir()?;
    private_dir(&dir)?;
    Ok(dir)
}

#[cfg(feature = "bundled-engine")]
const ENGINE: &[u8] = include_bytes!(concat!(env!("OUT_DIR"), "/pearl-engine.bin"));
#[cfg(feature = "bundled-engine")]
const HASH: &str = env!("PEARL_ENGINE_HASH");

#[cfg(feature = "bundled-engine")]
fn valid_engine(path: &Path) -> Result<bool> {
    let info = match fs::symlink_metadata(path) {
        Ok(info) => info,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(false),
        Err(e) => return Err(e.into()),
    };
    ensure!(
        info.is_file() && !info.is_symlink(),
        "unexpected engine file type"
    );
    #[cfg(unix)]
    ensure!(
        info.nlink() == 1
            && info.uid() == rustix::process::getuid().as_raw()
            && info.mode() & 0o077 == 0,
        "unsafe engine permissions"
    );
    if info.len() != ENGINE.len() as u64 {
        return Ok(false);
    }
    let mut hash = Sha256::new();
    io::copy(&mut fs::File::open(path)?, &mut hash)?;
    Ok(format!("{:x}", hash.finalize()) == HASH)
}

#[cfg(feature = "bundled-engine")]
fn materialize(dir: &Path) -> Result<PathBuf> {
    use std::io::Write;
    private_dir(dir)?;
    let path = dir.join(format!("engine-{}{}", &HASH[..16], env::consts::EXE_SUFFIX));
    if !valid_engine(&path)? {
        let mut tmp = tempfile::NamedTempFile::new_in(dir)?;
        tmp.write_all(ENGINE)?;
        #[cfg(unix)]
        tmp.as_file()
            .set_permissions(fs::Permissions::from_mode(0o700))?;
        // Publish a complete executable in a single rename. Concurrent
        // launches of this version all install identical verified bytes.
        if let Err(err) = tmp.persist(&path)
            && !valid_engine(&path)?
        {
            return Err(err.into());
        }
    }
    Ok(path)
}

pub fn compat_command() -> Result<Command> {
    #[cfg(feature = "bundled-engine")]
    let path = materialize(&ensure_config()?.join("runtime"))?;
    #[cfg(not(feature = "bundled-engine"))]
    let path = {
        let helper =
            env::current_exe()?.with_file_name(format!("pearl-engine{}", env::consts::EXE_SUFFIX));
        ensure!(
            helper.is_file(),
            "this operation requires pearl-engine next to the client or a build with the bundled-engine feature"
        );
        helper
    };
    let mut cmd = Command::new(path);
    cmd.arg(env::current_exe()?);
    Ok(cmd)
}

pub fn compat(args: &[String]) -> Result<()> {
    let mut cmd = compat_command()?;
    cmd.args(args);
    #[cfg(unix)]
    return Err(cmd.exec().into());
    #[cfg(windows)]
    std::process::exit(cmd.status()?.code().unwrap_or(1));
}

// Only tagged interactive builds check for startup updates. Exit code 10
// means the worker finished an update and the old UI must not be opened.
pub fn startup_update() -> Result<bool> {
    let version = env!("PEARL_VERSION").trim_start_matches('v');
    if env::var_os("PEARL_NO_UPDATE_CHECK").is_some()
        || !version.split('.').all(|s| s.parse::<u64>().is_ok())
    {
        return Ok(false);
    }
    let Ok(mut cmd) = compat_command() else {
        return Ok(false);
    };
    let result = cmd.arg("startup-update").status()?;
    if result.code() == Some(10) {
        return Ok(true);
    }
    ensure!(result.success(), "startup update failed");
    Ok(false)
}

pub fn open_log() -> Result<fs::File> {
    let path = ensure_config()?.join("pearl.log");
    let mut options = fs::OpenOptions::new();
    options.create(true).append(true);
    #[cfg(unix)]
    options
        .mode(0o600)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
    #[cfg(windows)]
    if let Ok(info) = path.symlink_metadata() {
        ensure!(info.is_file() && !info.is_symlink(), "unsafe daemon log");
    }
    let log = options.open(&path)?;
    ensure!(log.metadata()?.is_file(), "invalid daemon log");
    #[cfg(unix)]
    {
        ensure!(
            log.metadata()?.nlink() == 1,
            "daemon log must not have hard links"
        );
        log.set_permissions(fs::Permissions::from_mode(0o600))?;
    }
    Ok(log)
}

pub fn ensure_running() -> Result<()> {
    if api::running() {
        return Ok(());
    }
    let log = open_log()?;
    let path = config_dir()?.join("pearl.log");
    let mut cmd = compat_command()?;
    cmd.args(["daemon", "run"])
        .stdin(Stdio::null())
        .stdout(log.try_clone()?)
        .stderr(log);
    #[cfg(unix)]
    // SAFETY: setsid is async-signal-safe and accesses no parent memory.
    unsafe {
        cmd.pre_exec(|| rustix::process::setsid().map(drop).map_err(Into::into));
    }
    #[cfg(windows)]
    std::os::windows::process::CommandExt::creation_flags(&mut cmd, 0x208);
    let mut child = cmd.spawn()?;
    let deadline = Instant::now() + Duration::from_secs(20);
    while Instant::now() < deadline {
        if api::running() {
            return Ok(());
        }
        if child.try_wait()?.is_some() && !api::running() {
            break;
        }
        thread::sleep(Duration::from_millis(40));
    }
    bail!("daemon failed to start, inspect {}", path.display())
}

pub fn stop() -> Result<()> {
    if !api::running() {
        println!("Pearl daemon is already stopped");
        return Ok(());
    }
    api::post("/v1/shutdown", serde_json::json!({}))?;
    let deadline = Instant::now() + Duration::from_secs(5);
    while api::running() {
        ensure!(Instant::now() < deadline, "Pearl daemon did not stop");
        thread::sleep(Duration::from_millis(50));
    }
    println!("Pearl daemon stopped");
    Ok(())
}

pub fn status(json: bool) -> Result<()> {
    let s = api::get("/v1/status").context("cannot reach Pearl, try `pearl daemon start`")?;
    if json {
        return crate::print_json(&s);
    }
    let res = &s["resources"];
    println!(
        "Pearl daemon is running\nConcurrency limit: {}\nQueued jobs: {}",
        res["limits"]["max_concurrency"], s["queued_jobs"]
    );
    let usage = &res["usage"];
    println!(
        "Recorded usage: {} tokens, ${:.4}",
        usage["tokens"],
        usage["cost_usd"].as_f64().unwrap_or_default()
    );
    for (label, value) in [
        ("Dispatch paused", &res["exhausted"]),
        ("Current job", &s["current_job_id"]),
    ] {
        if let Some(v) = value.as_str().filter(|v| !v.is_empty()) {
            println!("{label}: {}", clean(v));
        }
    }
    if s["waiting_input_jobs"].as_u64().unwrap_or_default() > 0 {
        let ids = api::waiting_ids(true)?;
        println!(
            "Waiting for input: {}\nRun `pearl respond <job-id>` to answer.",
            clean(&ids.join(", "))
        );
    }
    Ok(())
}

pub fn daemon(args: &[String]) -> Result<()> {
    ensure!(
        args.len() == 2,
        "Usage: pearl daemon <run|start|stop|restart|status|install|uninstall>"
    );
    match args[1].as_str() {
        "run" => compat(args),
        "install" | "uninstall" => crate::service::run(args[1] == "install"),
        "start" | "restart" => {
            if args[1] == "restart" {
                stop()?;
            }
            ensure_running()?;
            println!("Pearl daemon is running");
            Ok(())
        }
        "stop" => stop(),
        "status" => status(false),
        _ => bail!("Usage: pearl daemon <run|start|stop|restart|status|install|uninstall>"),
    }
}

#[cfg(all(test, any(unix, feature = "bundled-engine")))]
mod tests {
    use super::*;
    #[cfg(feature = "bundled-engine")]
    #[test]
    fn engine_cache_repairs_tampering() {
        let dir = tempfile::tempdir().unwrap();
        let path = materialize(dir.path()).unwrap();
        fs::write(&path, "bad").unwrap();
        materialize(dir.path()).unwrap();
        assert!(valid_engine(&path).unwrap());
    }
    #[cfg(unix)]
    #[test]
    fn refuses_symlinked_directories() {
        let root = tempfile::tempdir().unwrap();
        let link = root.path().join("link");
        std::os::unix::fs::symlink(root.path(), &link).unwrap();
        assert!(private_dir(&link).is_err());
    }
}

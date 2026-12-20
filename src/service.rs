//! User-level login services always launch the installed Pearl frontend.
//! Never persist the path of a version-specific worker in a service file.
#[cfg(not(any(target_os = "macos", target_os = "linux")))]
pub fn run(_: bool) -> anyhow::Result<()> {
    anyhow::bail!("service installation is supported on macOS and Linux")
}

#[cfg(any(target_os = "macos", target_os = "linux"))]
pub use supported::run;

#[cfg(any(target_os = "macos", target_os = "linux"))]
mod supported {
    use anyhow::{Context, Result, ensure};
    use std::{
        env, fs,
        io::{self, Write},
        path::{Path, PathBuf},
        process::Command,
    };
    use tempfile::NamedTempFile;

    #[cfg(any(target_os = "macos", test))]
    const LABEL: &str = "com.august.pearl";

    fn path_text(path: &Path) -> Result<&str> {
        let value = path.to_str().context("service paths must be UTF-8")?;
        ensure!(
            path.is_absolute() && !value.contains(char::is_control),
            "expected an absolute service path without control characters"
        );
        Ok(value)
    }

    #[cfg(any(target_os = "macos", test))]
    fn launchd(exe: &str, cwd: &str, config: &str, socket: &str) -> String {
        let xml = |s: &str| {
            s.replace('&', "&amp;")
                .replace('<', "&lt;")
                .replace('>', "&gt;")
                .replace('"', "&quot;")
                .replace('\'', "&apos;")
        };
        let (exe, cwd, config, socket) = (xml(exe), xml(cwd), xml(config), xml(socket));
        format!(
            r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>{LABEL}</string>
<key>ProgramArguments</key><array><string>{exe}</string><string>daemon</string><string>run</string></array>
<key>WorkingDirectory</key><string>{cwd}</string>
<key>EnvironmentVariables</key><dict>
<key>PEARL_CONFIG_DIR</key><string>{config}</string>
<key>PEARL_SOCKET</key><string>{socket}</string>
</dict>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>StandardOutPath</key><string>{config}/pearl.log</string>
<key>StandardErrorPath</key><string>{config}/pearl.log</string>
</dict></plist>
"#
        )
    }

    #[cfg(any(target_os = "linux", test))]
    fn systemd(exe: &str, cwd: &str, config: &str, socket: &str) -> Result<String> {
        // WorkingDirectory takes a single literal path. ExecStart and
        // Environment parse quoted words and expand % specifiers. Use the
        // ':' executable prefix to disable $ variable substitution.
        ensure!(
            !cwd.ends_with([' ', '\\']),
            "systemd cannot represent this working directory"
        );
        let quoted = |s: &str| {
            s.replace('%', "%%")
                .replace('\\', "\\\\")
                .replace('"', "\\\"")
        };
        let (exe, config, socket) = (quoted(exe), quoted(config), quoted(socket));
        let cwd = cwd.replace('%', "%%");
        Ok(format!(
            r#"[Unit]
Description=Pearl background agent daemon

[Service]
ExecStart=":{exe}" daemon run
WorkingDirectory={cwd}
Environment="PEARL_CONFIG_DIR={config}"
Environment="PEARL_SOCKET={socket}"
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
"#
        ))
    }

    fn service_path() -> Result<PathBuf> {
        let home = env::home_dir().context("cannot determine home directory")?;
        #[cfg(target_os = "macos")]
        let path = home
            .join("Library/LaunchAgents")
            .join(format!("{LABEL}.plist"));
        #[cfg(target_os = "linux")]
        let path = env::var_os("XDG_CONFIG_HOME")
            .filter(|v| !v.is_empty())
            .map(PathBuf::from)
            .unwrap_or_else(|| home.join(".config"))
            .join("systemd/user/pearl.service");
        path_text(&path)?;
        Ok(path)
    }

    fn command(program: &str, args: &[&str]) -> Result<()> {
        let output = Command::new(program)
            .args(args)
            .output()
            .with_context(|| format!("start {program}"))?;
        ensure!(
            output.status.success(),
            "{} {} failed ({}): {} {}",
            program,
            args[0],
            output.status,
            crate::clean(&String::from_utf8_lossy(&output.stderr)).trim(),
            crate::clean(&String::from_utf8_lossy(&output.stdout)).trim()
        );
        Ok(())
    }

    #[cfg(target_os = "macos")]
    fn activate(path: &Path, install: bool) -> Result<()> {
        let domain = format!("gui/{}", rustix::process::getuid().as_raw());
        let service = format!("{domain}/{LABEL}");
        let launchctl = "/bin/launchctl";
        // A fresh installation has nothing to unload.
        if Command::new(launchctl)
            .args(["print", &service])
            .output()?
            .status
            .success()
        {
            command(launchctl, &["bootout", &service])?;
        }
        if install {
            command(launchctl, &["bootstrap", &domain, path_text(path)?])?;
        }
        Ok(())
    }

    #[cfg(target_os = "linux")]
    fn activate(_: &Path, install: bool) -> Result<()> {
        if install {
            command("systemctl", &["--user", "daemon-reload"])?;
            command("systemctl", &["--user", "enable", "--now", "pearl.service"])
        } else {
            command(
                "systemctl",
                &["--user", "disable", "--now", "pearl.service"],
            )
        }
    }

    fn idle(status: &serde_json::Value) -> Result<()> {
        let id = status["current_job_id"]
            .as_str()
            .context("invalid daemon status")?;
        ensure!(
            id.is_empty(),
            "job {id:?} is running. Wait for it or cancel it before installing the service"
        );
        Ok(())
    }

    fn stop_idle_daemon() -> Result<()> {
        match crate::api::get("/v1/status") {
            Ok(status) => {
                idle(&status)?;
                crate::engine::stop()
            }
            Err(e)
                if e.downcast_ref::<io::Error>().is_some_and(|err| {
                    matches!(
                        err.kind(),
                        io::ErrorKind::NotFound | io::ErrorKind::ConnectionRefused
                    )
                }) =>
            {
                Ok(())
            }
            Err(e) => Err(e.context("check existing daemon before installation")),
        }
    }

    pub fn run(install: bool) -> Result<()> {
        let path = service_path()?;
        match path.symlink_metadata() {
            Ok(info) => ensure!(
                info.is_file(),
                "unexpected service file type at {}",
                path.display()
            ),
            Err(e) if e.kind() == io::ErrorKind::NotFound => {
                if !install {
                    println!("No service installed at {}", path.display());
                    return Ok(());
                }
            }
            Err(e) => return Err(e.into()),
        }
        if !install {
            activate(&path, false)?;
            fs::remove_file(&path)?;
            #[cfg(target_os = "linux")]
            command("systemctl", &["--user", "daemon-reload"])?;
            println!("Uninstalled {}", path.display());
            return Ok(());
        }
        let (exe, cwd, config, socket) = (
            env::current_exe()?,
            env::current_dir()?,
            crate::config_dir()?,
            crate::socket_path()?,
        );
        let (exe, cwd, config, socket) = (
            path_text(&exe)?,
            path_text(&cwd)?,
            path_text(&config)?,
            path_text(&socket)?,
        );
        #[cfg(target_os = "macos")]
        let content = launchd(exe, cwd, config, socket);
        #[cfg(target_os = "linux")]
        let content = systemd(exe, cwd, config, socket)?;

        drop(crate::engine::open_log()?);
        let directory = path.parent().context("invalid service directory")?;
        fs::create_dir_all(directory)?;
        let mut staged = NamedTempFile::new_in(directory)?;
        staged.write_all(content.as_bytes())?;
        staged.as_file().sync_all()?;
        stop_idle_daemon()?;
        staged.persist(&path)?;
        activate(&path, true)?;
        println!("Installed and started {}", path.display());
        Ok(())
    }

    #[cfg(test)]
    mod tests {
        use super::*;
        use serde_json::json;

        #[test]
        fn service_paths_cannot_inject_directives() {
            assert!(path_text(Path::new("/tmp/pearl\nRestart=no")).is_err());
            assert!(path_text(Path::new("relative")).is_err());
            assert!(systemd("/bin/pearl", "/cwd\\", "/config", "/socket").is_err());
        }

        #[test]
        fn unit_escapes_specifiers_quotes_and_variable_expansion() {
            let unit = systemd(
                r#"/bin/${X} %n "pearl""#,
                "/work space/%h",
                "/config=private dir",
                r"/tmp/one\two",
            )
            .unwrap();
            assert!(unit.contains(r#"ExecStart=":/bin/${X} %%n \"pearl\"" daemon run"#));
            assert!(unit.contains("WorkingDirectory=/work space/%%h\n"));
            assert!(unit.contains(r#"Environment="PEARL_CONFIG_DIR=/config=private dir""#));
            assert!(unit.contains(r#"Environment="PEARL_SOCKET=/tmp/one\\two""#));
        }

        #[test]
        fn launch_agent_uses_separate_escaped_arguments() {
            let plist = launchd("/some & dir/pearl", "/a<b>", "/config", "/a\"b'c");
            assert!(plist.contains(
                "<string>/some &amp; dir/pearl</string><string>daemon</string><string>run</string>"
            ));
            assert!(plist.contains("<string>/a&lt;b&gt;</string>"));
            assert!(plist.contains("<string>/a&quot;b&apos;c</string>"));
            assert_eq!(plist.matches("/config/pearl.log").count(), 2);
            #[cfg(target_os = "macos")]
            {
                let mut temp = NamedTempFile::new().unwrap();
                temp.write_all(plist.as_bytes()).unwrap();
                command("/usr/bin/plutil", &["-lint", temp.path().to_str().unwrap()]).unwrap();
            }
        }

        #[test]
        fn refuses_to_replace_a_busy_daemon() {
            assert!(idle(&json!({"current_job_id":"job-3"})).is_err());
            assert!(idle(&json!({})).is_err());
            assert!(idle(&json!({"current_job_id":""})).is_ok());
        }
    }
}

//! Discover skills from the private config directory. User-supplied skill names
//! are lookup keys only. They never become paths passed to the filesystem.
use crate::{clean, ensure_config};
use anyhow::{Result, bail, ensure};
use directory::Directory;
use std::collections::BTreeMap;
use std::io::{self, IsTerminal, Read};
use std::process::Command;
use unicode_width::UnicodeWidthStr;

const LIMIT: u64 = 256 * 1024;
const USAGE: &str = "Usage: pearl skills [open | list | show <name> | path]";

#[cfg(unix)]
mod directory {
    use rustix::fs::{self, AtFlags, FileType, Mode, OFlags};
    use std::fs::File;
    use std::io;
    use std::os::unix::fs::MetadataExt;
    use std::path::Path;

    pub(super) struct Directory(File);

    impl Directory {
        pub fn open(config: &Path) -> io::Result<Self> {
            let flags = OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC;
            Ok(Self(fs::open(config, flags, Mode::empty())?.into()))
        }

        pub fn create_skills(&self) -> io::Result<()> {
            match fs::mkdirat(&self.0, "skills", Mode::RWXU) {
                Ok(()) | Err(rustix::io::Errno::EXIST) => Ok(()),
                Err(e) => Err(e.into()),
            }
        }

        // Anchor each component to its opened parent to prevent link swaps.
        pub fn child(&self, name: &str) -> io::Result<Self> {
            let flags = OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC;
            Ok(Self(
                fs::openat(&self.0, name, flags, Mode::empty())?.into(),
            ))
        }

        pub fn entries(&self) -> io::Result<Vec<(String, bool)>> {
            let mut entries = vec![];
            for entry in fs::Dir::read_from(&self.0)? {
                let entry = entry?;
                let Ok(name) = entry.file_name().to_str() else {
                    continue;
                };
                if name.starts_with('.') {
                    continue;
                }
                let mut kind = entry.file_type();
                if kind == FileType::Unknown {
                    let Ok(info) = fs::statat(&self.0, name, AtFlags::SYMLINK_NOFOLLOW) else {
                        continue;
                    };
                    kind = FileType::from_raw_mode(info.st_mode);
                }
                if matches!(kind, FileType::RegularFile | FileType::Directory) {
                    entries.push((name.to_owned(), kind == FileType::Directory));
                }
            }
            entries.sort_unstable();
            Ok(entries)
        }

        pub fn file(&self, name: &str) -> io::Result<File> {
            let flags = OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC;
            let file = File::from(fs::openat(&self.0, name, flags, Mode::empty())?);
            let info = file.metadata()?;
            if !info.is_file() || info.nlink() != 1 {
                return Err(io::ErrorKind::InvalidData.into());
            }
            Ok(file)
        }
    }
}

#[cfg(windows)]
mod directory {
    use std::fs::{self, File};
    use std::io;
    use std::os::windows::{fs::OpenOptionsExt, io::AsRawHandle};
    use std::path::{Path, PathBuf};
    use windows_sys::Win32::Storage::FileSystem::*;

    // Keep the directory handle open without FILE_SHARE_DELETE while reading
    // children. Refuse junctions and all other reparse points on the handle.
    pub(super) struct Directory {
        path: PathBuf,
        _handle: File,
    }

    fn open_checked(path: &Path, dir: bool) -> io::Result<File> {
        let file = File::options()
            .read(true)
            .share_mode(FILE_SHARE_READ | FILE_SHARE_WRITE)
            .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS)
            .open(path)?;
        let mut info = BY_HANDLE_FILE_INFORMATION::default();
        // SAFETY: the owned handle remains live and the struct is writable.
        if unsafe { GetFileInformationByHandle(file.as_raw_handle(), &mut info) } == 0 {
            return Err(io::Error::last_os_error());
        }
        let meta = file.metadata()?;
        if info.dwFileAttributes & FILE_ATTRIBUTE_REPARSE_POINT != 0
            || dir != meta.is_dir()
            || (!dir && (!meta.is_file() || info.nNumberOfLinks != 1))
        {
            return Err(io::ErrorKind::InvalidData.into());
        }
        Ok(file)
    }

    impl Directory {
        pub fn open(path: &Path) -> io::Result<Self> {
            Ok(Self {
                path: path.to_owned(),
                _handle: open_checked(path, true)?,
            })
        }

        pub fn create_skills(&self) -> io::Result<()> {
            match fs::create_dir(self.path.join("skills")) {
                Err(e) if e.kind() == io::ErrorKind::AlreadyExists => Ok(()),
                other => other,
            }
        }

        pub fn child(&self, name: &str) -> io::Result<Self> {
            Self::open(&self.path.join(name))
        }

        pub fn entries(&self) -> io::Result<Vec<(String, bool)>> {
            let mut entries = vec![];
            for entry in fs::read_dir(&self.path)? {
                let entry = entry?;
                let Ok(name) = entry.file_name().into_string() else {
                    continue;
                };
                if name.starts_with('.') || name.contains(':') || name.ends_with([' ', '.']) {
                    continue;
                }
                entries.push((name, entry.file_type()?.is_dir()));
            }
            entries.sort_unstable();
            Ok(entries)
        }

        pub fn file(&self, name: &str) -> io::Result<File> {
            open_checked(&self.path.join(name), false)
        }
    }
}

struct Skill {
    name: String,
    description: String,
    // Only retain a body for 'show'. Listing many skills stays bounded by
    // one file plus the name and description of each skill.
    body: Option<String>,
}

fn parse(fallback: &str, text: String, show: Option<&str>) -> Option<Skill> {
    let mut name = fallback;
    let mut description = "";
    let mut body = text.as_str();
    if let Some((header, rest)) = text
        .strip_prefix("---\n")
        .and_then(|s| s.split_once("\n---"))
    {
        body = rest;
        for line in header.lines() {
            let Some((key, value)) = line.split_once(':') else {
                continue;
            };
            let value = value.trim().trim_matches(['"', '\'']);
            if key.trim().eq_ignore_ascii_case("name") && !value.is_empty() {
                name = value;
            } else if key.trim().eq_ignore_ascii_case("description") {
                description = value;
            }
        }
    }
    if name.chars().count() > 128 || name.chars().any(char::is_control) {
        return None;
    }
    if description.is_empty() {
        description = body
            .lines()
            .map(str::trim)
            .find(|s| !s.is_empty() && !s.starts_with('#'))
            .unwrap_or("");
    }
    let mut description = clean(description).replace(['\t', '\n'], " ");
    if description.chars().count() > 200 {
        description = description.chars().take(197).collect();
        description.push_str("...");
    }
    let selected = show.is_some_and(|s| s == name.to_lowercase());
    Some(Skill {
        name: name.to_owned(),
        description,
        body: selected.then_some(text),
    })
}

fn read(dir: &Directory, name: &str) -> Result<String> {
    let file = dir.file(name)?;
    let size = file.metadata()?.len();
    ensure!(size <= LIMIT, "Skill exceeds 256 KiB");
    let mut text = String::with_capacity(size as usize);
    file.take(LIMIT + 1).read_to_string(&mut text)?;
    ensure!(text.len() as u64 <= LIMIT, "Skill exceeds 256 KiB");
    Ok(text.replace("\r\n", "\n"))
}

fn load(dir: &Directory, show: Option<&str>) -> Result<BTreeMap<String, Skill>> {
    let mut skills = BTreeMap::new();
    for (name, is_dir) in dir.entries()? {
        let (fallback, contents) = if is_dir {
            let Ok(folder) = dir.child(&name) else {
                continue;
            };
            let Ok(files) = folder.entries() else {
                continue;
            };
            let Some((file, _)) = files
                .into_iter()
                .find(|(n, d)| !d && n.eq_ignore_ascii_case("skill.md"))
            else {
                continue;
            };
            (name.as_str(), read(&folder, &file))
        } else {
            let Some((stem, ext)) = name.rsplit_once('.') else {
                continue;
            };
            if !ext.eq_ignore_ascii_case("md") || stem.eq_ignore_ascii_case("README") {
                continue;
            }
            (stem, read(dir, &name))
        };
        let Some(skill) = contents.ok().and_then(|text| parse(fallback, text, show)) else {
            continue;
        };
        skills.entry(skill.name.to_lowercase()).or_insert(skill);
    }
    Ok(skills)
}

fn show_name(args: &[String]) -> Result<Option<String>> {
    match args {
        [] => Ok(None),
        [action] if matches!(action.as_str(), "open" | "path" | "list" | "ls") => Ok(None),
        [action, rest @ ..] if action == "show" => {
            let value = match rest {
                [name] if !name.starts_with('-') => name,
                [separator, name] if separator == "--" => name,
                _ => bail!("Usage: pearl skills show <name>"),
            };
            ensure!(!value.trim().is_empty(), "Usage: pearl skills show <name>");
            Ok(Some(value.trim().to_lowercase()))
        }
        _ => bail!("{USAGE}"),
    }
}

pub fn run(args: &[String]) -> Result<()> {
    let show = show_name(args)?;
    let action = args.first().map(String::as_str).unwrap_or("open");
    let config = ensure_config()?;
    let root = Directory::open(&config)?;
    if show.is_none() {
        root.create_skills()?;
    }
    let dir = match root.child("skills") {
        Err(e) if e.kind() == io::ErrorKind::NotFound => {
            bail!("No skills saved. Run pearl skills open to add one.")
        }
        other => other?,
    };
    let path = config.join("skills");
    if action == "path" {
        println!("{}", path.display());
        return Ok(());
    }
    let skills = load(&dir, show.as_deref())?;
    if let Some(name) = show {
        ensure!(
            !skills.is_empty(),
            "No skills saved. Run pearl skills open to add one."
        );
        let Some(text) = skills.get(&name).and_then(|s| s.body.as_ref()) else {
            bail!(
                "No skill named {:?}. Run pearl skills list to see saved names.",
                name
            );
        };
        print!("{}", clean(text));
        return Ok(());
    }
    println!("Skills folder: {}", clean(&path.to_string_lossy()));
    if action == "open" {
        let opener = match std::env::consts::OS {
            "macos" => "open",
            "windows" => "explorer",
            _ => "xdg-open",
        };
        if let Err(error) = Command::new(opener).arg(path).spawn() {
            eprintln!("Could not open the folder: {error}");
        }
    }
    if skills.is_empty() {
        println!("\nNo skills yet. Add <name>.md or <name>/SKILL.md in the skills folder.");
        return Ok(());
    }
    let width = skills
        .values()
        .map(|s| s.name.width())
        .max()
        .unwrap_or(0)
        .max(5);
    let interactive = io::stdout().is_terminal();
    let color = interactive
        && std::env::var_os("NO_COLOR").is_none()
        && std::env::var("TERM").as_deref() != Ok("dumb");
    let header = format!("SKILL{}DESCRIPTION", " ".repeat(width - 3));
    if color {
        println!("\n\x1b[1;36m{header}\x1b[0m");
    } else {
        println!("\n{header}");
    }
    for skill in skills.values() {
        let gap = " ".repeat(width + 2 - skill.name.width());
        println!("{}{gap}{}", skill.name, skill.description);
    }
    if interactive {
        println!("\nRead a skill with pearl skills show <name>.");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;

    fn setup() -> (tempfile::TempDir, Directory) {
        let config = tempfile::tempdir().unwrap();
        let root = Directory::open(config.path()).unwrap();
        root.create_skills().unwrap();
        (config, root.child("skills").unwrap())
    }

    #[test]
    fn discover_markdown_and_folders_without_retaining_all_bodies() {
        let (config, dir) = setup();
        let path = config.path().join("skills");
        let release =
            "---\nname: Release notes\ndescription: 'List changes'\n---\n# Steps\nRead the diff.";
        fs::write(path.join("publish.md"), release.replace('\n', "\r\n")).unwrap();
        fs::create_dir(path.join("review")).unwrap();
        fs::write(path.join("review/Skill.MD"), "# Title\n\nFind bugs.").unwrap();
        fs::write(path.join("zz.md"), "---\nname: REVIEW\n---\nDuplicate").unwrap();
        for ignored in ["README.md", ".hidden.md", "notes.txt", "review/other.md"] {
            fs::write(path.join(ignored), "Ignore").unwrap();
        }
        let skills = load(&dir, Some("release notes")).unwrap();
        assert_eq!(skills.len(), 2);
        assert_eq!(skills["release notes"].body.as_deref(), Some(release));
        assert_eq!(skills["release notes"].description, "List changes");
        assert_eq!(skills["review"].description, "Find bugs.");
        assert!(skills["review"].body.is_none());
        assert!(load(&dir, None).unwrap().values().all(|s| s.body.is_none()));
    }

    #[test]
    fn enforce_limits_and_reject_invalid_names_and_linked_files() {
        let (config, dir) = setup();
        let path = config.path().join("skills");
        fs::write(path.join("large.md"), vec![b'x'; LIMIT as usize + 1]).unwrap();
        fs::write(
            path.join("long.md"),
            format!("---\nname: {}\n---", "x".repeat(129)),
        )
        .unwrap();
        fs::write(path.join("bad.md"), "---\nname: a\x1bb\n---").unwrap();
        let outside = config.path().join("elsewhere.md");
        fs::write(&outside, "private").unwrap();
        fs::hard_link(&outside, path.join("link.md")).unwrap();
        fs::write(path.join("keep.md"), "é".repeat(201)).unwrap();
        let skills = load(&dir, None).unwrap();
        assert_eq!(skills.len(), 1);
        assert_eq!(skills["keep"].description, "é".repeat(197) + "...");
    }

    #[cfg(unix)]
    #[test]
    fn reject_symlinked_skills_and_directories() {
        use std::os::unix::fs::{PermissionsExt, symlink};
        let (config, dir) = setup();
        let path = config.path().join("skills");
        assert_eq!(path.metadata().unwrap().permissions().mode() & 0o077, 0);
        let outside = config.path().join("SKILL.md");
        fs::write(&outside, "private").unwrap();
        symlink(&outside, path.join("linked.md")).unwrap();
        symlink(config.path(), path.join("linked")).unwrap();
        fs::create_dir(path.join("folder")).unwrap();
        symlink(&outside, path.join("folder/SKILL.md")).unwrap();
        assert!(load(&dir, None).unwrap().is_empty());
        fs::rename(&path, config.path().join("moved")).unwrap();
        symlink(config.path(), &path).unwrap();
        assert!(
            Directory::open(config.path())
                .unwrap()
                .child("skills")
                .is_err()
        );
    }

    #[test]
    fn validate_show_before_creating_the_directory() {
        for args in ["show", "show --", "show --bogus", "show a b", "unknown"] {
            let args: Vec<String> = args.split_whitespace().map(str::to_string).collect();
            assert!(show_name(&args).is_err());
        }
        assert_eq!(
            show_name(&["show".into(), "--".into(), "-Draft".into()]).unwrap(),
            Some("-draft".into())
        );
    }
}

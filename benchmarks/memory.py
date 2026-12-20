#!/usr/bin/env python3
"""Measure client peak RSS against the same isolated Pearl daemon. Python 3.9+."""

import argparse
from contextlib import closing, contextmanager
from datetime import datetime, timezone
import fcntl
from hashlib import sha256
import json
import os
from pathlib import Path
import platform
import pty
import re
import select
import shutil
import signal
import sqlite3
from statistics import median
import struct
import subprocess
from tempfile import TemporaryDirectory
import termios
import time


TIMESTAMP = "2026-01-01T00:00:00Z"
FOLDERS = [f"{'docs' if i % 10 == 0 else 'code'}-{i:02}" for i in range(100)]
SKILLS = 500
MESSAGES = 1024
MESSAGE_SIZE = 4096
PROMPT_SIZE = 1024
WAITING = [f"task-{i:05}" for i in (9999, 8000, 6000, 4000, 2000, 1)]
QUESTION = "Confirm review scope?"
MAC = platform.system() == "Darwin"


def command(*args):
    return subprocess.check_output(args, text=True).strip()


def machine():
    rustc = shutil.which("rustc") or Path.home() / ".cargo/bin/rustc"
    data = {
        "os": f"macOS {platform.mac_ver()[0]}" if MAC else platform.system(),
        "kernel": platform.release(),
        "arch": platform.machine(),
        "go": command("go", "version"),
        "rustc": command(rustc, "--version"),
        "python": platform.python_version(),
    }
    if MAC:
        data["cpu"] = command("sysctl", "-n", "machdep.cpu.brand_string")
        data["ram_bytes"] = int(command("sysctl", "-n", "hw.memsize"))
    return data


@contextmanager
def daemon(binary, options):
    """Use a foreground child so cleanup can only stop the test daemon."""
    with subprocess.Popen([binary, "daemon", "run"], **options) as proc:
        try:
            deadline = time.monotonic() + 10
            while True:
                if proc.poll() is not None or time.monotonic() >= deadline:
                    raise RuntimeError("test daemon failed to start")
                probe = subprocess.run([binary, "status", "--json"], capture_output=True,
                                       timeout=3, **options)
                if probe.returncode == 0:
                    break
                time.sleep(0.025)
            yield
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
                    raise


def fixture(index, size):
    text = f"Review change {index:05} and explain any regressions.\n"
    return (text * (size // len(text) + 1))[:size]


def seed(config, workspace, count):
    # The baseline daemon created this schema on its first run. It is stopped
    # while we update the private database. No jobs are scheduled for execution.
    with closing(sqlite3.connect(config / "pearl.db")) as db, db:
        db.execute("PRAGMA foreign_keys=ON")
        db.executemany("INSERT OR IGNORE INTO folders(name, workspace_root, created_at) VALUES(?,?,?)",
                       ((name, str(workspace), TIMESTAMP) for name in FOLDERS))
        start = db.execute("SELECT COUNT(*) FROM jobs").fetchone()[0]
        db.executemany(
            """INSERT INTO jobs(id, prompt, workspace_root, status, folder, created_at, finished_at)
               VALUES(?,?,?,'completed',?,?,?)""",
            ((f"task-{i:05}", fixture(i, PROMPT_SIZE), str(workspace),
              FOLDERS[i % len(FOLDERS)], TIMESTAMP, TIMESTAMP) for i in range(start, count)),
        )
        if start == 0:
            messages = [{"role": "assistant" if i % 2 else "user", "content": fixture(i, MESSAGE_SIZE)}
                        for i in range(MESSAGES)]
            db.execute("INSERT INTO job_payloads(job_id,transcript) VALUES('task-00000',?)",
                       (json.dumps(messages).encode(),))
            db.execute("""INSERT INTO events(job_id,type,data,created_at)
                          VALUES('task-00000','status','completed',?)""", (TIMESTAMP,))
        if count == 10000:
            db.executemany("""UPDATE jobs SET status='waiting_input', finished_at=NULL,
                              input_question=? WHERE id=?""", ((QUESTION, job) for job in WAITING))


def dashboard(command_line, options):
    """Measure opening the inbox through its first populated frame and Ctrl-D."""
    markers = [s.encode() for s in ("Pearl / Inbox", "6 waiting", QUESTION, *WAITING)]
    master, slave = pty.openpty()
    try:
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 120, 0, 0))
        settings = dict(options, stdin=slave, stdout=slave, stderr=subprocess.PIPE,
                        start_new_session=True)
        with subprocess.Popen(command_line, **settings) as proc:
            try:
                deadline = time.monotonic() + 10
                frame = bytearray()
                sent = False
                while time.monotonic() < deadline:
                    if select.select([master], [], [], 0.1)[0]:
                        frame.extend(os.read(master, 16384))
                    elif proc.poll() is not None:
                        break
                    if not sent and all(marker in frame for marker in markers):
                        os.write(master, b"\x04")
                        sent = True
                    if sent and b"\x1b[?1049l" in frame:
                        break
                if not sent or b"\x1b[?1049l" not in frame:
                    raise RuntimeError(f"dashboard did not display and close as expected: {frame[:2048]!r}")
                _, stderr = proc.communicate(timeout=3)
                if proc.returncode:
                    raise RuntimeError(f"dashboard exited with {proc.returncode}: {stderr!r}")
                return stderr
            finally:
                if proc.poll() is None:
                    os.killpg(proc.pid, signal.SIGKILL)
    finally:
        os.close(master)
        os.close(slave)


def checked_output(binary, args, task, options):
    if task == "dashboard":
        dashboard([binary, *args], options)
        return
    result = subprocess.run([binary, *args], capture_output=True, timeout=30, **options)
    if result.returncode:
        raise RuntimeError(f"{binary} {args} failed: {result.stderr.decode()}")
    if task == "skills":
        rows = re.findall(rb"skill-\d{3}\s+Review project \d{3}", result.stdout)
        output = [row.split() for row in rows]
        valid = output == [f"skill-{i:03} Review project {i:03}".encode().split()
                           for i in range(SKILLS)]
    else:
        output = json.loads(result.stdout)
        if task == "version":
            # Different builds can carry different versions, commits and dates.
            valid = all(output.get(k) for k in ("version", "commit", "date"))
            output = sorted(output)
        elif task == "status":
            valid = output["running"] and "resources" in output
        elif task == "folders":
            valid = (len(output) == 10 and all(row["name"].startswith("docs-")
                                               and row["job_count"] == 100 for row in output))
        elif task == "transcript":
            messages = output["transcript"]
            valid = len(messages) == MESSAGES and all(len(m["content"]) == MESSAGE_SIZE
                                                      for m in messages)
        else:
            count = int(task.removeprefix("jobs_"))
            valid = (len(output) == count and len({row["id"] for row in output}) == count
                     and all(len(row["prompt"]) == PROMPT_SIZE for row in output))
    if not valid:
        raise RuntimeError(f"{binary} {args} returned unexpected fixture data")
    return output


def measure(binary, args, options):
    # BSD time reports maximum RSS in bytes. GNU time reports KiB. Running a
    # native timer avoids inheriting a large Python process's peak after fork.
    timer = ["/usr/bin/time", "-l"] if MAC else ["/usr/bin/time", "-f", "%M maximum resident set size"]
    if args == ("dashboard",):
        stderr = dashboard([*timer, binary, *args], options)
    else:
        result = subprocess.run([*timer, binary, *args], stdout=subprocess.DEVNULL,
                                stderr=subprocess.PIPE, timeout=30, **options)
        result.check_returncode()
        stderr = result.stderr
    match = re.search(rb"^\s*(\d+)\s+maximum resident set size$", stderr, re.MULTILINE)
    if not match or not int(match[1]):
        raise RuntimeError(f"timing {binary} {args} failed: {stderr.decode()}")
    return int(match[1]) * (1 if MAC else 1024)


def run(args, root):
    config, workspace = root / "config", root / "workspace"
    config.mkdir(mode=0o700)
    workspace.mkdir(mode=0o700)
    # A fresh synthetic catalog suppresses background provider discovery.
    (config / "model_catalogs.json").write_text(json.dumps({
        "fetched_at": "2099-01-01T00:00:00Z",
        "catalogs": [{"lab": "openai", "provider": "chatgpt", "login": "chatgpt",
                      "connected": False, "models": [{"id": "fixture", "name": "Fixture"}]}],
    }))
    skills = config / "skills"
    skills.mkdir(mode=0o700)
    for i in range(SKILLS):
        (skills / f"skill-{i:03}.md").write_text(f"Review project {i:03}\n" + fixture(i, 4096))
    options = dict(cwd=workspace, stdin=subprocess.DEVNULL, env={
        "PATH": "/usr/bin:/bin", "HOME": str(root), "XDG_CONFIG_HOME": str(root),
        "PEARL_CLAUDE_PATH": str(root / "missing-cli"),
        "PEARL_CONFIG_DIR": str(config), "PEARL_SOCKET": str(root / "p.sock"),
        "PEARL_NO_UPDATE_CHECK": "1", "NO_COLOR": "1", "TERM": "dumb", "LC_ALL": "C",
    })
    clients = {"go": args.go.resolve(strict=True), "rust": args.rust.resolve(strict=True)}
    metadata = {
        "utc": datetime.now(timezone.utc).isoformat(), "machine": machine(),
        "sha256": {key: sha256(path.read_bytes()).hexdigest() for key, path in clients.items()},
        "metric": "CLI process maximum resident set size in bytes",
        "timer": "/usr/bin/time -l" if MAC else "GNU time %M × 1024",
        "scope": "Separate client processes using one shared Go daemon per fixture size. Daemon excluded.",
        "warmups": 1, "samples": args.samples, "order": "Alternating Go/Rust, then Rust/Go",
        "stdout": "/dev/null except dashboard (120 × 40 PTY)",
        "validation": "Warmup checks parsed output parity or dashboard markers and graceful exit",
    }
    workloads = []

    def compare(task, label, description, *argv):
        # The output checks double as a cache warmup. Each measured run starts
        # a fresh CLI. Both executables see precisely the same database.
        baseline = checked_output(clients["go"], argv, task, options)
        if checked_output(clients["rust"], argv, task, options) != baseline:
            raise RuntimeError(f"Go and Rust outputs differ for {task}")
        del baseline
        samples = {"go": [], "rust": []}
        for i in range(args.samples):
            for key in (reversed(clients) if i % 2 else clients):
                samples[key].append(measure(clients[key], argv, options))
        row = {"id": task, "label": label, "description": description, "args": argv}
        for key, values in samples.items():
            row[key] = {"median_bytes": median(values), "samples_bytes": values}
        before, after = row["go"]["median_bytes"], row["rust"]["median_bytes"]
        row["reduction_pct"] = 100 * (1 - after / before)
        workloads.append(row)
        print(f"{label}: Go {before / 2**20:.2f} MiB, Rust {after / 2**20:.2f} MiB", flush=True)

    compare("version", "Version", "Fresh process with no daemon", "version", "--json")
    compare("skills", "List 500 skills", "500 Markdown files with 4 KiB bodies", "skills", "list")
    with daemon(clients["go"], options):
        compare("status", "Daemon status", "Empty job queue", "status", "--json")
    for count in (100, 1000, 10000):
        seed(config, workspace, count)
        with daemon(clients["go"], options):
            compare(f"jobs_{count}", f"List {count:,} jobs", "1 KiB prompt per job, JSON output",
                    "jobs", "--all", "--json")
            if count == 10000:
                compare("folders", "Folder search", "10 matches in 100 folders, counts across 10,000 jobs",
                        "folder", "list", "--search", "docs", "--json")
                compare("transcript", "View transcript", "1,024 messages with 4 MiB total content",
                        "jobs", "view", "task-00000", "--json")
                compare("dashboard", "Open inbox", "6 waiting jobs among 10,000, first frame through exit",
                        "dashboard")
    return {"metadata": metadata, "workloads": workloads}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", type=Path, required=True, help="Original Go client and daemon")
    parser.add_argument("--rust", type=Path, required=True, help="Release build of Rust client")
    parser.add_argument("--samples", type=int, default=10, help="Timed runs per client per workload")
    parser.add_argument("--html", type=Path, help="Optional standalone HTML chart output")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    with TemporaryDirectory(prefix="pearl-rss-", dir="/tmp") as directory:
        results = run(args, Path(directory).resolve())
    args.output.write_text(json.dumps(results, indent=2) + "\n")
    if args.html:
        template = Path(__file__).with_name("ram.html").read_text(encoding="utf-8")
        start = template.index('id="data">') + len('id="data">')
        end = template.index("</script>", start)
        data = json.dumps(results, separators=(",", ":")).replace("<", r"\u003c")
        args.html.write_text(template[:start] + data + template[end:], encoding="utf-8")

#!/usr/bin/env python3
"""Measure Pearl while real jobs consume a deterministic local provider stream."""

import argparse
from contextlib import closing, contextmanager, ExitStack
from datetime import datetime, timezone
from hashlib import sha256
import http.client
import json
import os
from pathlib import Path
import socket
import sqlite3
from statistics import median
import subprocess
import sys
from tempfile import TemporaryDirectory
import time

sys.dont_write_bytecode = True
from memory import MAC, machine

MIB = 1024 * 1024
CASES = [
    ("small", 1, 8192, False),
    ("single", 1, 16 * MIB, False),
    ("three", 3, 16 * MIB, False),
    ("six", 6, 16 * MIB, False),
    ("attached", 1, 16 * MIB, True),
]

# This program runs in a separate process. Marker files live outside the
# workspaces so they cannot alter Pearl's file snapshots or change reports.
PROVIDER = r'''
import json, os, sys, time
from pathlib import Path

root = Path(__file__).parent

def send(kind, **fields):
    print(json.dumps(dict(type=kind, **fields)), flush=True)

def message(text):
    send("assistant", message={"content": [{"type": "text", "text": text}]})

def gate(name):
    deadline = time.monotonic() + 20
    while not (root / name).exists():
        if time.monotonic() >= deadline:
            raise TimeoutError(name)
        time.sleep(0.01)

if "--input-format" not in sys.argv:
    prompt = sys.stdin.read()
    decision = {"finish": "Reviewed"}
    if "; 0 have been created." in prompt:
        decision = {"plan": "Read and edit", "jobs": [{"model": "fixture", "prompt": "Read and edit"}]}
    send("result", subtype="success", result=json.dumps(decision))
else:
    json.loads(sys.stdin.readline())
    send("system", subtype="init", session_id="test-" + Path.cwd().name, model="fixture")
    for path in sorted(Path.cwd().glob("*.txt")):
        send("assistant", message={"content": [{"type": "tool_use", "id": path.name,
             "name": "Read", "input": {"file_path": str(path)}}]})
        with path.open() as f:
            sample = f.read(8192)
        send("user", message={"content": [{"type": "tool_result", "tool_use_id": path.name,
             "content": sample}]})
    Path("result.txt").write_text("Made a change.\n")
    (root / ("pid-" + Path.cwd().name)).write_text(str(os.getpid()))
    message("Files inspected")
    gate("continue")
    message("Live update")
    gate("finish")
    send("result", subtype="success", result="Done")
'''


class Pearl(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(5)
        self.sock.connect(self.host)


def request(root, route, body=None):
    with closing(Pearl(str(root / "p.sock"))) as client:
        client.request("GET" if body is None else "POST", "/v1/" + route,
                       None if body is None else json.dumps(body),
                       {"Host": "pearl", "Content-Type": "application/json"})
        response = client.getresponse()
        data = response.read()
        if response.status >= 300:
            raise RuntimeError((route, response.status, data))
        return json.loads(data)


def until(condition, label):
    deadline = time.monotonic() + 15
    while True:
        result = condition()
        if result:
            return result
        if time.monotonic() > deadline:
            raise TimeoutError(label)
        time.sleep(0.01)


def rss(*pids):
    output = subprocess.check_output(["ps", "-o", "pid=,rss=", "-p", ",".join(map(str, pids))],
                                     text=True)
    readings = {int(pid): int(kib) * 1024 for pid, kib in map(str.split, output.splitlines())}
    if any(readings[pid] <= 0 for pid in pids):
        raise RuntimeError("Missing RSS reading")
    return [readings[pid] for pid in pids]


@contextmanager
def process(root, binary, *args):
    env = {
        "PATH": "/usr/bin:/bin", "HOME": str(root), "XDG_CONFIG_HOME": str(root),
        "PEARL_CLAUDE_PATH": str(root / "fixture"), "PEARL_SOCKET": str(root / "p.sock"),
        "PEARL_CONFIG_DIR": str(root / "config"), "PEARL_NO_UPDATE_CHECK": "1",
        "NO_COLOR": "1", "TERM": "dumb", "LC_ALL": "C",
    }
    out = root / args[0]
    with out.open("wb") as log, subprocess.Popen(
        [binary, *args], env=env, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
        close_fds=False,
    ) as child:
        try:
            yield child
        except BaseException:
            print(out.read_text()[-1500:], file=sys.stderr)
            raise
        finally:
            if child.poll() is None:
                child.kill()


def daemon_peak(child):
    # wait4 reports the daemon's own high-water mark, excluding its children.
    def exited():
        pid, status, usage = os.wait4(child.pid, os.WNOHANG)
        if not pid:
            return False
        child.returncode = os.waitstatus_to_exitcode(status)
        if child.returncode:
            raise RuntimeError(f"daemon exited with {child.returncode}")
        return usage.ru_maxrss * (1 if MAC else 1024)

    return until(exited, "daemon shutdown")


def start(root, workspace, count):
    if count == 1:
        request(root, "jobs", {"name": "edit", "prompt": "Read and edit",
                               "workspace_root": str(workspace)})
        request(root, "jobs/edit/run", {})
    else:
        model = {"provider": "claude", "id": "fixture"}
        request(root, "autonomous", {"goal": "Read and edit", "workspace_root": str(workspace),
                                     "orchestrator": model, "allowed_models": [model],
                                     "max_subagents": 1, "max_jobs": 1})


def trial(binary, root, count, size, attach):
    config = root / "config"
    config.mkdir()
    (config / "settings.json").write_text(json.dumps({
        "provider": "claude", "claude_model": "fixture", "max_concurrency": 6, "max_job_seconds": 45,
    }))
    (config / "model_catalogs.json").write_text(json.dumps({
        "fetched_at": "2099-01-01T00:00:00Z",
        "catalogs": [{"lab": "anthropic", "provider": "claude", "login": "claude",
                      "connected": True, "models": [{"id": "fixture", "name": "Fixture"}]}],
    }))
    mock = root / "fixture"
    mock.write_text(f"#!{sys.executable}\n" + PROVIDER)
    mock.chmod(0o700)
    workspaces = [root / f"work-{i}" for i in range(count)]
    block = b"some file contents for snapshot\n" * 16384
    for workspace in workspaces:
        workspace.mkdir()
        for offset in range(0, size, len(block)):
            (workspace / f"{offset // len(block)}.txt").write_bytes(block[:size - offset])

    with ExitStack() as stack:
        daemon = stack.enter_context(process(root, binary, "daemon", "run"))
        until(lambda: (root / "p.sock").exists(), "daemon startup")
        if request(root, "status")["worker_count"] != 6:
            raise RuntimeError("wrong concurrency")
        db = stack.enter_context(closing(sqlite3.connect(f"file:{config}/pearl.db?mode=ro", uri=True)))

        def rows(sql, *args):
            return db.execute(sql, args).fetchall()

        def barrier(marker):
            until(lambda: rows("""SELECT COUNT(DISTINCT job_id) FROM events
                                  WHERE type='answer' AND data LIKE ?""", "%" + marker + "%")
                  == [(count,)], marker)
            if rows("SELECT status FROM jobs") != [("running",)] * count:
                raise RuntimeError("jobs did not run concurrently")

        sample = {"idle": rss(daemon.pid)[0]}
        for workspace in workspaces:
            start(root, workspace, count)
        try:
            barrier("Files inspected")
            if rows("SELECT COUNT(*) FROM events WHERE type='tool' AND data='Read'") != [
                (count * ((size + len(block) - 1) // len(block)),)
            ]:
                raise RuntimeError("unexpected number of tool events")
            pids = [int((root / ("pid-" + w.name)).read_text()) for w in workspaces]
            live, *children = rss(daemon.pid, *pids)
            sample.update(live=live, mock_sum=sum(children))
            if attach:
                viewer = stack.enter_context(process(root, binary, "attach", "edit"))
                output = root / "attach"
                until(lambda: "Files inspected" in output.read_text(), "attach history")
            (root / "continue").touch()
            barrier("Live update")
            if attach:
                until(lambda: "Live update" in output.read_text(), "live attach stream")
                active, watching = rss(daemon.pid, viewer.pid)
                sample.update(watching=active, viewer=watching, combined=active + watching)
            (root / "finish").touch()
            if attach and viewer.wait(timeout=10):
                raise RuntimeError("attach failed")
            until(lambda: rows("SELECT status FROM jobs") == [("completed",)] * count,
                  "job completion")
            if count > 1:
                until(lambda: rows("SELECT status FROM autonomous_sessions") ==
                      [("completed",)] * count, "session completion")
            if rows("""SELECT COUNT(DISTINCT job_id) FROM job_change_runs
                       WHERE finished_at IS NOT NULL AND instr(report, 'result.txt')>0""") != [(count,)]:
                raise RuntimeError("missing change report")
        except BaseException:
            print(rows("SELECT id,status,error FROM jobs"), file=sys.stderr)
            print(rows("SELECT id,status,error FROM autonomous_sessions"), file=sys.stderr)
            raise
        request(root, "shutdown", {})
        sample["peak"] = daemon_peak(daemon)
        return sample


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", required=True, type=Path)
    parser.add_argument("--rust", required=True, type=Path)
    parser.add_argument("--samples", type=int, default=10)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--html", type=Path)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("samples must be positive")
    binaries = {k: v.resolve(strict=True) for k, v in (("go", args.go), ("rust", args.rust))}
    result = {
        "utc": datetime.now(timezone.utc).isoformat(), "machine": machine(),
        "sha256": {k: sha256(v.read_bytes()).hexdigest() for k, v in binaries.items()},
        "samples": args.samples, "warmups": 1, "order": "Alternating Go/Rust, then Rust/Go",
        "unit": "bytes", "live": "ps RSS after all jobs edited a file and emitted an answer",
        "peak": "wait4 daemon maximum RSS from startup through shutdown",
        "provider": "Local Python Claude stream fixture. Child RSS reported separately.",
        "workloads": [],
    }
    for name, count, size, attach in CASES:
        workload = dict(name=name, jobs=count, workspace_bytes=size, attach=attach)
        trials = workload["trials"] = {k: [] for k in binaries}
        for i in range(-1, args.samples):
            for key in list(binaries)[::(-1 if i % 2 else 1)]:
                with TemporaryDirectory(prefix="pr-", dir="/tmp") as tmp:
                    sample = trial(binaries[key], Path(tmp).resolve(), count, size, attach)
                if sample["peak"] < max(sample["idle"], sample["live"], sample.get("watching", 0)):
                    raise RuntimeError("Inconsistent RSS readings")
                if i >= 0:
                    trials[key].append(sample)
        workload["median"] = {k: {m: median(s[m] for s in runs) for m in runs[0]}
                              for k, runs in trials.items()}
        print(name, {k: {m: round(v / MIB, 2) for m, v in ms.items()}
                     for k, ms in workload["median"].items()}, flush=True)
        result["workloads"].append(workload)
    args.output.write_text(json.dumps(result, indent=2) + "\n")
    if args.html:
        write_chart(result, args.html)


def write_chart(result, output):
    template = Path(__file__).with_name("running.html").read_text()
    before, rest = template.split('<script type="application/json" id="samples">')
    _, after = rest.split("</script>", 1)
    data = json.dumps(result, separators=(",", ":")).replace("<", "\\u003c")
    output.write_text(before + '<script type="application/json" id="samples">' +
                      data + "</script>" + after)


if __name__ == "__main__":
    main()

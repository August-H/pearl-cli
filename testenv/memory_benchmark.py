#!/usr/bin/env python3
"""Compare peak resident MiB of compiled Pearl binaries on macOS or Linux.

Run `python3 testenv/memory_benchmark.py /path/to/before /path/to/after`.
Every workload starts a fresh foreground daemon with no accounts or providers.
The CLI and daemon peaks are independent, not a simultaneous total.
"""

import argparse
import fcntl
import json
import os
from pathlib import Path
import platform
import pty
import select
import sqlite3
import statistics
import struct
import subprocess
import tempfile
import termios
import time


def peak(process, terminal=None):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        pid, status, usage = os.wait4(process.pid, os.WNOHANG)
        if pid:
            process.returncode = os.waitstatus_to_exitcode(status)
            if process.returncode:
                raise subprocess.CalledProcessError(process.returncode, process.args)
            return usage.ru_maxrss / (2**20 if platform.system() == "Darwin" else 1024)
        if terminal is None:
            time.sleep(0.005)
        elif select.select([terminal], [], [], 0.005)[0]:
            os.read(terminal, 65536)
    process.kill()
    process.wait()
    raise TimeoutError(process.args)


def dashboard_peak(binary, env, root):
    master, slave = pty.openpty()
    try:
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 120, 0, 0))
        with subprocess.Popen([binary], env=env, cwd=root, start_new_session=True,
                              stdin=slave, stdout=slave, stderr=slave) as client:
            try:
                output = b""
                deadline = time.monotonic() + 10
                while b"job-0" not in output:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0 or not select.select([master], [], [], remaining)[0]:
                        raise RuntimeError("dashboard did not display the waiting job")
                    output += os.read(master, 65536)
                os.write(master, b"\x03")
                return peak(client, master)
            finally:
                if client.poll() is None:
                    client.kill()
    finally:
        os.close(master)
        os.close(slave)


def seed(config, root, count, result_size, messages, dashboard):
    with sqlite3.connect(config / "pearl.db") as database:
        database.executemany(
            """INSERT INTO jobs(id, prompt, workspace_root, status, result, created_at)
               VALUES (?, 'Review the change and tests', ?, 'completed', ?, '2026-01-01T00:00:00Z')""",
            ((f"job-{index}", root, "result. " * (result_size // 8)) for index in range(count)),
        )
        if messages:
            message = {"role": "assistant", "content": ("message " * 15 + "\n") * 68}
            database.execute("UPDATE jobs SET transcript = ? WHERE id = 'job-0'",
                             (json.dumps([message] * messages).encode(),))
        if dashboard:
            database.execute("UPDATE jobs SET status = 'waiting_input', result = '' WHERE id = 'job-0'")
    database.close()


def sample(binary, command, count=0, result_size=0, messages=0):
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="pearl-ram-") as root:
        config = Path(root, "config")
        socket = config / "p.sock"
        env = {"HOME": root, "PATH": "/usr/bin:/bin", "NO_COLOR": "1", "TERM": "xterm-256color",
               "PEARL_NO_UPDATE_CHECK": "1",
               "PEARL_CONFIG_DIR": str(config), "PEARL_SOCKET": str(socket)}
        with subprocess.Popen([binary, "daemon", "run"], env=env, cwd=root,
                              stdout=subprocess.DEVNULL) as daemon:
            try:
                deadline = time.monotonic() + 10
                while not socket.exists():
                    if daemon.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError("daemon did not start")
                    time.sleep(0.005)
                if count:
                    subprocess.run([binary, "--json", "status"], cwd=root, env=env,
                                   stdout=subprocess.DEVNULL, check=True, timeout=10)
                    seed(config, root, count, result_size, messages, not command)
                if not command:
                    cli_peak = dashboard_peak(binary, env, root)
                else:
                    with tempfile.TemporaryFile() as output:
                        with subprocess.Popen([binary, *command], env=env, cwd=root,
                                              stdout=output) as client:
                            cli_peak = peak(client)
                        output.seek(0)
                        if messages:
                            if sum(line.count(b"message") for line in output) != messages * 68 * 15:
                                raise RuntimeError("incomplete transcript")
                        elif count and sum(b"Review the change" in line for line in output) != count:
                            raise RuntimeError("incomplete job list")
            finally:
                if daemon.poll() is None:
                    daemon.terminate()
                    daemon_peak = peak(daemon)
                else:
                    raise RuntimeError("daemon exited unexpectedly")
            return cli_peak, daemon_peak


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binaries", nargs="+", type=lambda path: str(Path(path).resolve()))
    parser.add_argument("--samples", type=int, default=5)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    workloads = {
        "status": (["--json", "status"],),
        "jobs_20_1KiB": (["jobs", "--all"], 20, 1024),
        "jobs_500_16KiB": (["jobs", "--all"], 500, 16384),
        "dashboard_500_16KiB": ([], 500, 16384),
        "view_1024_messages": (["jobs", "view", "job-0"], 1, 1024, 1024),
    }
    report = {"platform": platform.platform(), "samples": args.samples, "median_peak_MiB": {}}
    for name, workload in workloads.items():
        samples = {binary: [] for binary in args.binaries}
        for index in range(args.samples):
            for binary in args.binaries[::1 if index % 2 == 0 else -1]:
                samples[binary].append(sample(binary, *workload))
        report["median_peak_MiB"][name] = {
            binary: {role: round(statistics.median(values), 3)
                     for role, values in zip(("cli", "daemon"), zip(*runs))}
            for binary, runs in samples.items()
        }
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()

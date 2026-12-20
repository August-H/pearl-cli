# Pearl RAM benchmarks

## Running jobs

[Compare running jobs](running.html) or inspect the [raw RSS measurements](running.json). Both releases run the same Go daemon code. The Rust client replaces its process with the Go engine for `daemon run` on macOS. A detached job has no resident Rust client. The separate `pearl attach` case measures the effect of keeping one viewer open.

Build the two binaries using the commands below, then run the following from the repository root in the same shell.

```sh
python3 benchmarks/running.py --go "$baseline/pearl-go" --rust target/release/pearl \
    --samples 10 --output target/running.json --html target/running.html
```

The driver creates a fresh home, configuration, SQLite store, socket and daemon for every trial. Each workload has one warmup and ten measured runs per build, alternating which runs first. Single jobs use the ordinary queue. Parallel runs use one autonomous session per separate non-Git workspace because ordinary jobs run serially. The worker limit is six in all cases.

One small workspace contains an 8 KiB file. Each larger workspace contains 32 files of 512 KiB each, using repeated text like Pearl’s parallel-job test. A local Python program supplies deterministic Claude-compatible planning and job events. Each worker reads the first 8 KiB of every file, streams tool results, writes `result.txt`, emits a reply and waits. Before sampling, the driver verifies the tool event count, a saved answer for every job and simultaneous `running` states. It releases the workers in two steps so an attached client must receive both replayed and new output. Each trial requires successful job and session completion and a recorded change report for every edit.

- **While running** uses `ps` resident set size (RSS) at the first barrier. **Above idle** subtracts that daemon’s initial RSS before taking the median.
- **Peak** uses the daemon’s `wait4` maximum RSS from launch through shutdown, including both file capture and final comparison. It may occur outside the live sampling interval.
- **Viewer** is the attached client after a new streamed message. **Combined** is the median of the simultaneous daemon and viewer RSS sums, which can double-count shared pages.
- **Provider** memory is excluded from the charts. The raw `mock_sum` field records the sum of the Python fixture processes at the first barrier. Real provider binaries, model inference, build tools and long sessions can have very different memory costs.

The charts show medians and observed ranges. Signed changes use `100 × (new median / old median − 1)`. A negative change means lower RSS. The daemon ranges overlapped in every workload. The three-job median peak was 9.5% higher with the Rust CLI build, while six-job peaks were within 1%. These runs show no consistent reduction for detached jobs. The Rust viewer used less memory in every pair.

## Client commands

Each measurement starts a fresh Pearl client and records its maximum resident set size (RSS). The JSON report includes the raw samples, medians, executable hashes and host details. One MiB equals 1,048,576 bytes. A positive reduction means the Rust client used less memory. The calculation is `100 × (Go median − Rust median) / Go median`.

Open the [interactive comparison](ram.html) or inspect the [recorded samples](results.json). The checked-in results use the default release build with its bundled engine. Each job export and transcript request stages the completed output, using an anonymous temporary file above 128 KiB. The comparison covers client memory. It does not measure disk I/O or time to completion.

### Reproduce

From the repository root, use Python 3.9 or newer, Go, Rust and the system timer at `/usr/bin/time` (BSD on macOS, GNU on Linux). The original Go revision must be available locally. Build both binaries on the same host.

```sh
make release
baseline="$(mktemp -d)"
git archive ed29c24 | tar -x -C "$baseline"
(cd "$baseline" && go build -trimpath -ldflags='-s -w' -o pearl-go ./cmd/pearl)
python3 benchmarks/memory.py --go "$baseline/pearl-go" --rust target/release/pearl \
    --samples 10 --output target/ram.json --html target/ram.html
```

The script uses an isolated temporary home, config directory, workspace and socket. It creates 500 Markdown skills and has the Go daemon initialize an empty database. While the daemon is stopped, the script loads synthetic jobs with 1 KiB prompts. The 10,000-job database has 100 folders, 9,994 completed jobs, six jobs waiting for input, and one transcript containing 1,024 messages of 4 KiB each. No job is submitted to a provider.

One warmup per client checks parsed outputs and fixture sizes before each workload. The version check compares field names and verifies nonempty build metadata. Skill output is checked by name and description. The other noninteractive commands must return matching JSON. By default the script runs ten pairs per workload, switching which client runs first each time. Measured noninteractive output goes to `/dev/null`.

The interactive dashboard runs in a 120-column, 40-row pseudo-terminal. Each run must display the Inbox, the waiting count, the question, and the six waiting job IDs drawn from across the result pages. The driver sends Ctrl-D, checks that the client left the alternate screen, and requires a successful exit. This measures opening and closing the populated dashboard, including its initial data load.

Both clients query the same running Go daemon at each database size. Its memory, any external model process, and the Python driver are excluded from the client RSS. These measurements describe one-shot commands and the first populated dashboard frame on a warm filesystem. They do not establish memory savings for a running agent, a long dashboard session, or a whole machine.

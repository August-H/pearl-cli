# Pearl client RAM benchmark

Each measurement starts a fresh Pearl client and records its maximum resident set size (RSS). The JSON report includes the raw samples, medians, executable hashes and host details. One MiB equals 1,048,576 bytes. A positive reduction means the Rust client used less memory. The calculation is `100 × (Go median − Rust median) / Go median`.

Open the [interactive comparison](ram.html) or inspect the [recorded samples](results.json). The checked-in results use the default release build with its bundled engine. Each job export and transcript request stages the completed output, using an anonymous temporary file above 128 KiB. The comparison covers client memory. It does not measure disk I/O or time to completion.

## Reproduce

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

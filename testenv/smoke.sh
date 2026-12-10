#!/usr/bin/env bash
set -euo pipefail

binary="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
if [ -n "${PEARL_SMOKE_DIR:-}" ]; then
	mkdir -p "$PEARL_SMOKE_DIR"
	smoke_root="$(cd "$PEARL_SMOKE_DIR" && pwd)"
else
	smoke_root="$(mktemp -d /tmp/pearl-smoke.XXXXXX)"
fi

workspace="$smoke_root/workspace"
mkdir -p "$smoke_root/config" "$workspace"
sock_dir="$(mktemp -d /tmp/pearl-smoke-sock.XXXXXX)"
export PEARL_CONFIG_DIR="$smoke_root/config"
export PEARL_SOCKET="$sock_dir/p.sock"
export NO_COLOR=1

cleanup() {
	"$binary" daemon stop >/dev/null 2>&1 || true
	rm -rf "$sock_dir"
}
trap cleanup EXIT

printf '%s\n' 'OPENROUTER_API_KEY=dummy-smoke-key' > "$PEARL_CONFIG_DIR/.env"
"$binary" version
"$binary" version --json | python3 -c '
import json, os, sys
v = json.load(sys.stdin)
for key in ("version", "commit", "date"):
    assert v.get(key), f"missing {key}: {v}"
expected = os.environ.get("PEARL_EXPECT_VERSION", "")
if expected:
    got = v["version"]
    assert got == expected, f"version={got} want {expected}"
'
"$binary" daemon --help
"$binary" daemon start
"$binary" job --workspace "$workspace" -n 'smoke job' 'Synthetic pending job; never execute'
"$binary" --workspace "$workspace" jobs --json | python3 -c 'import json,sys; j=json.load(sys.stdin); assert len(j)==1 and j[0]["status"]=="pending"'
"$binary" jobs view 'smoke job' --json | python3 -c 'import json,sys; assert json.load(sys.stdin)["job"]["id"]=="smoke job"'
"$binary" cancel 'smoke job'
"$binary" jobs view 'smoke job' --json | python3 -c 'import json,sys; assert json.load(sys.stdin)["job"]["status"]=="cancelled"'
printf '%s\n' 'CLI smoke test passed'

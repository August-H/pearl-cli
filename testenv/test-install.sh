#!/usr/bin/env bash
set -euo pipefail

binary="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
repo_root="$(cd "$(dirname "$0")/.." && pwd)"

case "$(uname -s)" in
	Darwin) os=darwin ;;
	Linux) os=linux ;;
	*)
		echo "Unsupported OS for install.sh test: $(uname -s)" >&2
		exit 1
		;;
esac

case "$(uname -m)" in
	arm64 | aarch64) arch=arm64 ;;
	x86_64 | amd64) arch=amd64 ;;
	*)
		echo "Unsupported architecture for install.sh test: $(uname -m)" >&2
		exit 1
		;;
esac

asset="pearl-${os}-${arch}"
work_dir="$(mktemp -d /tmp/pearl-install-test.XXXXXX)"
server_pid=""

cleanup() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" >/dev/null 2>&1 || true
		wait "$server_pid" >/dev/null 2>&1 || true
	fi
	rm -rf "$work_dir"
}
trap cleanup EXIT

serve_dir="$work_dir/serve"
mkdir -p "$serve_dir"
cp "$binary" "$serve_dir/$asset"
if command -v sha256sum >/dev/null 2>&1; then
	(cd "$serve_dir" && sha256sum "$asset" > "$asset.sha256")
else
	(cd "$serve_dir" && shasum -a 256 "$asset" > "$asset.sha256")
fi

port_file="$work_dir/port"
python3 - "$serve_dir" "$port_file" <<'PY' &
import functools
import http.server
import pathlib
import sys

directory, port_file = sys.argv[1], sys.argv[2]

class QuietHandler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, format, *args):
        pass

handler = functools.partial(QuietHandler, directory=directory)
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
pathlib.Path(port_file).write_text(str(server.server_address[1]))
server.serve_forever()
PY
server_pid=$!

for _ in $(seq 1 50); do
	if [ -s "$port_file" ]; then
		break
	fi
	sleep 0.1
done
port="$(cat "$port_file")"
download_base="http://127.0.0.1:${port}"

# 1. Valid checksum installs and runs the binary.
install_ok="$work_dir/install-ok"
PEARL_DOWNLOAD_BASE="$download_base" PEARL_INSTALL_DIR="$install_ok" sh "$repo_root/install.sh"
if [ ! -x "$install_ok/pearl" ]; then
	echo "install.sh did not produce executable binary at $install_ok/pearl" >&2
	exit 1
fi
"$install_ok/pearl" version >/dev/null

# 2. Checksum mismatch must fail and leave no installed binary.
printf '%s  %s\n' "0000000000000000000000000000000000000000000000000000000000000000" "$asset" > "$serve_dir/$asset.sha256"
install_bad="$work_dir/install-bad"
if PEARL_DOWNLOAD_BASE="$download_base" PEARL_INSTALL_DIR="$install_bad" sh "$repo_root/install.sh" >/dev/null 2>&1; then
	echo "install.sh unexpectedly succeeded with a mismatched checksum" >&2
	exit 1
fi
if [ -e "$install_bad/pearl" ]; then
	echo "install.sh left a binary behind after checksum failure" >&2
	exit 1
fi

printf '%s\n' 'Installer test passed (install.sh)'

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
trap 'rm -rf "$work_dir"' EXIT

serve_dir="$work_dir/serve"
mkdir -p "$serve_dir"
cp "$binary" "$serve_dir/$asset"
if command -v sha256sum >/dev/null 2>&1; then
	(cd "$serve_dir" && sha256sum "$asset" > "$asset.sha256")
else
	(cd "$serve_dir" && shasum -a 256 "$asset" > "$asset.sha256")
fi

mkdir "$work_dir/bin"
export PATH="$work_dir/bin:$PATH" TEST_SERVE="$serve_dir" TEST_ASSET="$asset"
export PEARL_DOWNLOAD_BASE=https://fixtures.invalid PEARL_INSTALL_DIR="$work_dir/install"
cat > "$work_dir/bin/curl" <<'SH'
#!/bin/sh
set -eu
name="${13##*/}"
case "$name" in
    "$TEST_ASSET") limit=268435456 ;;
    "$TEST_ASSET.sha256") limit=4096 ;;
    *) exit 1 ;;
esac
[ "$*" = "-q -fsSL --globoff --proto =https --proto-redir =https --tlsv1.2 --max-filesize $limit -o ${12} https://fixtures.invalid/$name" ]
cp "$TEST_SERVE/$name" "${12}"
SH
cat > "$work_dir/bin/gh" <<'SH'
#!/bin/sh
set -eu
repo=August-H/pearl-cli
if [ "$*" = "release view --repo github.com/$repo --json tagName --jq .tagName" ]; then
    echo v9.8.7
    exit 0
fi
[ "$*" = "attestation verify $3 --hostname github.com --repo $repo --signer-workflow $repo/.github/workflows/release.yml --source-ref refs/tags/v9.8.7 --deny-self-hosted-runners" ]
cmp "$3" "$TEST_SERVE/$TEST_ASSET.sha256"
touch "$TEST_SERVE/verified"
[ ! -e "$TEST_SERVE/reject" ]
SH
chmod +x "$work_dir/bin/curl" "$work_dir/bin/gh"

sh "$repo_root/install.sh"
test -e "$serve_dir/verified"
target="$PEARL_INSTALL_DIR/pearl"
cmp "$target" "$binary"
"$target" version >/dev/null

printf 'previous version\n' > "$target"
expect_rejection() {
	if sh "$repo_root/install.sh" > "$work_dir/log" 2>&1; then
		echo "install.sh accepted $1" >&2
		exit 1
	fi
	printf 'previous version\n' | cmp - "$target"
}

touch "$serve_dir/reject"
expect_rejection 'untrusted provenance with matching checksum'
grep -q 'attestation verification failed' "$work_dir/log"
rm "$serve_dir/reject"
PEARL_DOWNLOAD_BASE=http://127.0.0.1 expect_rejection 'HTTP mirror'
grep -q 'must use https' "$work_dir/log"

manifest="$serve_dir/$asset.sha256"
digest="$(cut -d' ' -f1 "$manifest")"
printf '%064d  %s\n' 0 "$asset" > "$manifest"
expect_rejection 'checksum mismatch'
printf '%s  other\n' "$digest" > "$manifest"
expect_rejection 'wrong platform'
printf '%s  %s\n\n' "$digest" "$asset" > "$manifest"
expect_rejection 'extra checksum data'
: > "$manifest"
expect_rejection 'empty checksum'

cat > "$work_dir/bin/sha256sum" <<'SH'
#!/bin/sh
cat "$TEST_SERVE/$TEST_ASSET.sha256"
exit "${HASH_STATUS:-0}"
SH
chmod +x "$work_dir/bin/sha256sum"
printf '%s  %s\n' "$digest" "$asset" > "$manifest"
HASH_STATUS=1 expect_rejection 'hash tool failure with matching output'
printf '1234  %s\n' "$asset" > "$manifest"
expect_rejection 'short digest from both sources'
printf '%064d  %s\n' 0 "$asset" | tr 0 z > "$manifest"
expect_rejection 'non-hex digest from both sources'

printf '%s\n' 'Installer test passed (install.sh)'

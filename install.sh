#!/bin/sh
# Pearl CLI installer: downloads the latest release binary for this platform,
# verifies its attested SHA-256 checksum, and installs it into a user-owned bin dir.
#
# Usage:
#   gh auth login
#   curl -q -fsSL --proto '=https' --proto-redir '=https' https://raw.githubusercontent.com/August-H/pearl-cli/main/install.sh | sh
#
# Optional environment overrides (useful for mirrors and testing):
#   PEARL_INSTALL_DIR   target directory (default: ~/.local/bin)
#   PEARL_DOWNLOAD_BASE asset base URL
set -eu

REPO="August-H/pearl-cli"
INSTALL_DIR="${PEARL_INSTALL_DIR:-$HOME/.local/bin}"
GH_HELP="Install a current GitHub CLI (gh) and run 'gh auth login' for github.com."

if ! command -v curl >/dev/null 2>&1; then
    echo "curl is required to download Pearl: https://curl.se" >&2
    exit 1
fi

if ! command -v gh >/dev/null 2>&1; then
    echo "Release verification requires gh. $GH_HELP" >&2
    exit 1
fi

case "$(uname -s)" in
    Darwin) OS=darwin ;;
    Linux) OS=linux ;;
    *)
        echo "Unsupported operating system: $(uname -s)." >&2
        echo "On Windows use install.ps1 instead:" >&2
        echo "  irm https://raw.githubusercontent.com/$REPO/main/install.ps1 | iex" >&2
        exit 1
        ;;
esac

case "$(uname -m)" in
    arm64 | aarch64) ARCH=arm64 ;;
    x86_64 | amd64) ARCH=amd64 ;;
    *)
        echo "Unsupported architecture: $(uname -m)" >&2
        exit 1
        ;;
esac

ASSET="pearl-$OS-$ARCH"
if ! TAG="$(gh release view --repo "github.com/$REPO" --json tagName --jq .tagName)"; then
    echo "Failed to look up the latest release. $GH_HELP" >&2
    exit 1
fi
case "$TAG" in
    *[!a-zA-Z0-9.+-]*) echo "Invalid release tag." >&2; exit 1 ;;
    v[0-9]*) ;;
    *) echo "Invalid release tag." >&2; exit 1 ;;
esac
DOWNLOAD_BASE="${PEARL_DOWNLOAD_BASE:-https://github.com/$REPO/releases/download/$TAG}"
case "$DOWNLOAD_BASE" in
    https://*) ;;
    *) echo "Download URL must use https://" >&2; exit 1 ;;
esac
TEMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TEMP_DIR"' EXIT INT TERM

download() {
    curl -q -fsSL --globoff --proto '=https' --proto-redir '=https' --tlsv1.2 \
        --max-filesize "$2" -o "$TEMP_DIR/$1" "$DOWNLOAD_BASE/$1"
}

MANIFEST="$TEMP_DIR/$ASSET.sha256"
download "$ASSET.sha256" 4096
if ! gh attestation verify "$MANIFEST" --hostname github.com --repo "$REPO" \
    --signer-workflow "$REPO/.github/workflows/release.yml" \
    --source-ref "refs/tags/$TAG" --deny-self-hosted-runners; then
    echo "Release attestation verification failed; refusing to install. $GH_HELP" >&2
    exit 1
fi

echo "Downloading Pearl ($ASSET)..."
download "$ASSET" 268435456 ||
    {
        echo "Could not download $DOWNLOAD_BASE/$ASSET." >&2
        echo "Check https://github.com/$REPO/releases for available releases," >&2
        echo "or build from source: go build -o pearl ./cmd/pearl" >&2
        exit 1
    }
if [ ! -s "$TEMP_DIR/$ASSET" ]; then
    echo "Empty release binary; refusing to install." >&2
    exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
    HASH_OUTPUT="$(sha256sum < "$TEMP_DIR/$ASSET")"
elif command -v shasum >/dev/null 2>&1; then
    HASH_OUTPUT="$(shasum -a 256 < "$TEMP_DIR/$ASSET")"
else
    echo "Install sha256sum or shasum to verify Pearl." >&2
    exit 1
fi
ACTUAL="${HASH_OUTPUT%% *}"
case "$ACTUAL" in
    *[!0-9a-f]*) echo "Invalid SHA-256 output; refusing to install." >&2; exit 1 ;;
esac
if [ "${#ACTUAL}" -ne 64 ] || ! printf '%s  %s\n' "$ACTUAL" "$ASSET" | cmp -s - "$MANIFEST"; then
    echo "Invalid or mismatched checksum; refusing to install." >&2
    exit 1
fi

mkdir -p "$INSTALL_DIR"
chmod 755 "$TEMP_DIR/$ASSET"
mv -f "$TEMP_DIR/$ASSET" "$INSTALL_DIR/pearl"

VERSION="$("$INSTALL_DIR/pearl" version 2>/dev/null | head -n 1 | cut -d' ' -f3 || true)"

case ":$PATH:" in
    *":$INSTALL_DIR:"*) ;;
    *)
        echo
        echo "NOTE: $INSTALL_DIR is not on your PATH."
        echo "Add this line to your ~/.zshrc or ~/.bashrc:"
        echo "  export PATH=\"$INSTALL_DIR:\$PATH\""
        echo
        ;;
esac

echo "Installed $INSTALL_DIR/pearl ${VERSION:+($VERSION)}"
echo "Next step: run \"pearl auth login chatgpt\" (or claude / antigravity), then \"pearl model\"."

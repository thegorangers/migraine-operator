#!/usr/bin/env bash
# Install the pinned Gitleaks CLI into bin/ with SHA-256 verification.
# Checksums below are the published SHA-256 digests from the official
# gitleaks/gitleaks v8.30.1 release (gitleaks_8.30.1_checksums.txt), pinned in
# the repository so a compromised checksum endpoint cannot substitute a binary.
#
# Usage: hack/install-gitleaks.sh [destination-dir]   (default: ./bin)
set -euo pipefail

GITLEAKS_VERSION="${GITLEAKS_VERSION:-8.30.1}"
DEST_DIR="${1:-bin}"
BIN_NAME="gitleaks-v${GITLEAKS_VERSION}"

if [[ "$GITLEAKS_VERSION" != "8.30.1" ]]; then
  printf 'FAIL: unsupported GITLEAKS_VERSION %s (expected 8.30.1)\n' "$GITLEAKS_VERSION" >&2
  exit 1
fi

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "${OS}/${ARCH}" in
  linux/x86_64)   ASSET="gitleaks_${GITLEAKS_VERSION}_linux_x64.tar.gz";   SHA256="551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb" ;;
  linux/aarch64|linux/arm64) ASSET="gitleaks_${GITLEAKS_VERSION}_linux_arm64.tar.gz"; SHA256="e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080" ;;
  darwin/x86_64)  ASSET="gitleaks_${GITLEAKS_VERSION}_darwin_x64.tar.gz";  SHA256="dfe101a4db2255fc85120ac7f3d25e4342c3c20cf749f2c20a18081af1952709" ;;
  darwin/arm64)   ASSET="gitleaks_${GITLEAKS_VERSION}_darwin_arm64.tar.gz"; SHA256="b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5" ;;
  *) printf 'FAIL: unsupported platform %s/%s\n' "$OS" "$ARCH" >&2; exit 1 ;;
esac

mkdir -p "$DEST_DIR"
TARGET="$DEST_DIR/$BIN_NAME"
if [[ -x "$TARGET" ]] && [[ "$("$TARGET" version 2>/dev/null || true)" == "$GITLEAKS_VERSION" ]]; then
  ln -sfn "$BIN_NAME" "$DEST_DIR/gitleaks"
  printf '%s\n' "$TARGET"
  exit 0
fi

command -v curl >/dev/null 2>&1 || { echo "FAIL: curl is required" >&2; exit 1; }
command -v tar >/dev/null 2>&1 || { echo "FAIL: tar is required" >&2; exit 1; }

TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/gitleaks-install.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT

URL="https://github.com/gitleaks/gitleaks/releases/download/v${GITLEAKS_VERSION}/${ASSET}"
curl -fsSLo "$TMP_DIR/$ASSET" "$URL"

if command -v sha256sum >/dev/null 2>&1; then
  (cd "$TMP_DIR" && printf '%s  %s\n' "$SHA256" "$ASSET" | sha256sum --strict --check - >/dev/null)
else
  ACTUAL=$(shasum -a 256 "$TMP_DIR/$ASSET" | awk '{print $1}')
  [[ "$ACTUAL" == "$SHA256" ]] || { printf 'FAIL: SHA-256 mismatch for %s\n' "$ASSET" >&2; exit 1; }
fi

tar -xzf "$TMP_DIR/$ASSET" -C "$TMP_DIR" gitleaks
chmod 0755 "$TMP_DIR/gitleaks"
mv -f "$TMP_DIR/gitleaks" "$TARGET"
ln -sfn "$BIN_NAME" "$DEST_DIR/gitleaks"
[[ "$("$TARGET" version)" == "$GITLEAKS_VERSION" ]] || { echo "FAIL: unexpected gitleaks version" >&2; exit 1; }
printf '%s\n' "$TARGET"

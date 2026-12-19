#!/usr/bin/env bash
# Fail-closed secret scanning with pinned, checksum-verified Gitleaks.
#
# Scans:
#   1. Full Git history across all refs (--log-opts="--all" by default).
#   2. The current tree of tracked + staged + non-ignored untracked files
#      (materialized into a temp dir so gitignored scratch keys/logs under
#      .superpowers/sdd are never scanned or published in reports).
#
# All output and reports use --redact=100. JSON and SARIF reports are written
# to bin/gitleaks-reports/ (gitignored) by default.
#
# Usage: hack/scan-secrets.sh [--log-opts OPTS] [--report-dir DIR]
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(git rev-parse --show-toplevel 2>/dev/null) || { echo "FAIL: not inside a git repository" >&2; exit 1; }
cd "$REPO_ROOT"

GITLEAKS_BIN="${GITLEAKS:-$REPO_ROOT/bin/gitleaks}"
if [[ ! -x "$GITLEAKS_BIN" ]]; then
  GITLEAKS_BIN=$("$SCRIPT_DIR/install-gitleaks.sh" "$REPO_ROOT/bin")
fi

LOG_OPTS="--all"
REPORT_DIR="${GITLEAKS_REPORT_DIR:-$REPO_ROOT/bin/gitleaks-reports}"
while (($# > 0)); do
  case "$1" in
    --log-opts) LOG_OPTS="${2:-}"; shift 2 ;;
    --log-opts=*) LOG_OPTS="${1#*=}"; shift ;;
    --report-dir) REPORT_DIR="${2:-}"; shift 2 ;;
    --report-dir=*) REPORT_DIR="${1#*=}"; shift ;;
    -h|--help) sed -n '1,16p' "$0"; exit 0 ;;
    *) printf 'FAIL: unknown argument: %s\n' "$1" >&2; exit 1 ;;
  esac
done

[[ -n "$LOG_OPTS" ]] || { echo "FAIL: --log-opts must not be empty" >&2; exit 1; }
mkdir -p "$REPORT_DIR"
REPORT_DIR=$(cd "$REPORT_DIR" && pwd)

TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/migraine-gitleaks.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT

# Materialize tracked + staged + non-ignored untracked files without following
# symlinks into gitignored directories or outside the repository.
mkdir -p "$TMP_DIR/tree"
git ls-files --cached --others --exclude-standard -z \
  | while IFS= read -r -d '' file; do
      # Skip unstaged deletions that remain in the index; keep regular files
      # and symlinks (gitleaks dir does not follow symlinks).
      if [[ -f "$file" || -L "$file" ]]; then printf '%s\0' "$file"; fi
    done > "$TMP_DIR/filelist"
if [[ -s "$TMP_DIR/filelist" ]]; then
  tar --null --no-recursion -T "$TMP_DIR/filelist" -cf - \
    | tar -xf - -C "$TMP_DIR/tree"
fi

status=0
run_gitleaks() {
  local label=$1; shift
  local rc=0
  "$GITLEAKS_BIN" "$@" --redact=100 --no-banner --no-color || rc=$?
  # Exit codes: 0 = clean, 1 = leaks found, >1 = execution/configuration error.
  if (( rc > 1 )); then
    printf 'FAIL: gitleaks %s scan errored (exit %d)\n' "$label" "$rc" >&2
    exit "$rc"
  fi
  if (( rc == 1 )); then
    printf 'FAIL: gitleaks %s scan found secret(s) (reports redacted in %s)\n' "$label" "$REPORT_DIR" >&2
    status=1
  fi
}

run_gitleaks "history (json)" git --log-opts="$LOG_OPTS" --report-format=json --report-path="$REPORT_DIR/history.json" "$REPO_ROOT"
run_gitleaks "history (sarif)" git --log-opts="$LOG_OPTS" --report-format=sarif --report-path="$REPORT_DIR/history.sarif" "$REPO_ROOT"
run_gitleaks "current tree (json)" dir --report-format=json --report-path="$REPORT_DIR/tree.json" "$TMP_DIR/tree"
run_gitleaks "current tree (sarif)" dir --report-format=sarif --report-path="$REPORT_DIR/tree.sarif" "$TMP_DIR/tree"

if (( status == 0 )); then
  commits=$(git rev-list --count $LOG_OPTS 2>/dev/null || echo "?")
  printf 'OK: gitleaks history (%s commits across refs) and current tree clean; redacted reports in %s\n' "$commits" "$REPORT_DIR"
fi
exit "$status"

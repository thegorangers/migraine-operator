#!/usr/bin/env bash
# Positive and negative tests for the Gitleaks secret-scanning gate.
# Dummy tokens are assembled at runtime so this test script itself never
# contains a literal token pattern for the repository's own scan to flag.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
SCANNER="$REPO_ROOT/hack/scan-secrets.sh"
GITLEAKS_BIN="${GITLEAKS:-$REPO_ROOT/bin/gitleaks}"
if [[ ! -x "$GITLEAKS_BIN" ]]; then
  GITLEAKS_BIN=$("$REPO_ROOT/hack/install-gitleaks.sh" "$REPO_ROOT/bin")
fi
export GITLEAKS="$GITLEAKS_BIN"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/migraine-gitleaks-test.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT

FIXTURE="$TMP_DIR/repo"
REPORTS="$TMP_DIR/reports"
mkdir -p "$FIXTURE" "$REPORTS"
git -C "$FIXTURE" init -q
git -C "$FIXTURE" config user.email "test@example.invalid"
git -C "$FIXTURE" config user.name "Gitleaks Test"
printf 'clean\n' > "$FIXTURE/README.txt"
git -C "$FIXTURE" add README.txt
git -C "$FIXTURE" commit -qm "clean baseline"

# 1. Clean history + clean tree must pass.
(cd "$FIXTURE" && "$SCANNER" --report-dir "$REPORTS") >/dev/null \
  || fail "clean repository was rejected"

# 2. History-only leak: commit a token, then delete it before HEAD.
#    A tree-only scanner would miss this; full-history --all must fail.
TOKEN_PREFIX="ghp_"
DUMMY_PAT="${TOKEN_PREFIX}""A7f3K9p2Q8r4""T6v1X5z0B2n4""M6c8D1e3G5h7""J9k1"
printf 'token=%s\n' "$DUMMY_PAT" > "$FIXTURE/leaked.txt"
git -C "$FIXTURE" add leaked.txt
git -C "$FIXTURE" commit -qm "add dummy token"
git -C "$FIXTURE" rm -q leaked.txt
git -C "$FIXTURE" commit -qm "remove dummy token"

set +e
history_out=$(cd "$FIXTURE" && "$SCANNER" --report-dir "$REPORTS" 2>&1)
history_rc=$?
set -e
(( history_rc == 1 )) || fail "history-only leak was not rejected (exit $history_rc): $history_out"
[[ "$history_out" != *"$DUMMY_PAT"* ]] || fail "raw dummy PAT leaked to stdout/stderr"
grep -q '"github-pat"' "$REPORTS/history.json" || fail "history.json missing github-pat finding"
grep -q 'REDACTED' "$REPORTS/history.json" || fail "history.json was not redacted"
if grep -qF "$DUMMY_PAT" "$REPORTS/history.json" "$REPORTS/history.sarif"; then
  fail "raw dummy PAT leaked into history report"
fi

# 3. Uncommitted working-tree leak must be caught even with a clean history.
FIXTURE_VALUE="xoxb-123456789012-""1234567890123-""AbCdEfGh""IjKlMnOp""QrStUvWx"
printf 'slack_token = %s\n' "$FIXTURE_VALUE" > "$FIXTURE/local.env"
set +e
tree_out=$(cd "$FIXTURE" && "$SCANNER" --log-opts="HEAD~1..HEAD" --report-dir "$REPORTS" 2>&1)
tree_rc=$?
set -e
(( tree_rc == 1 )) || fail "working-tree leak was not rejected (exit $tree_rc): $tree_out"
[[ "$tree_out" != *"$FIXTURE_VALUE"* ]] || fail "raw dummy Slack token leaked to stdout/stderr"
if grep -qF "$FIXTURE_VALUE" "$REPORTS/tree.json" "$REPORTS/tree.sarif"; then
  fail "raw dummy Slack token leaked into tree report"
fi
rm -f "$FIXTURE/local.env"

# 4. Staged new file with a private-key header must fail the gate.
{
  printf -- '-----BEGIN '"RSA PRIVATE KEY"'-----\n'
  printf 'MIItestdummykeymaterial0123456789abcdef\n'
  printf -- '-----END '"RSA PRIVATE KEY"'-----\n'
} > "$FIXTURE/dummy.key"
git -C "$FIXTURE" add dummy.key
set +e
staged_out=$(cd "$FIXTURE" && "$SCANNER" --log-opts="HEAD" --report-dir "$REPORTS" 2>&1)
staged_rc=$?
set -e
(( staged_rc == 1 )) || fail "staged private key was not rejected (exit $staged_rc): $staged_out"
if grep -qF 'MIItestdummykeymaterial0123456789abcdef' "$REPORTS/tree.json" "$REPORTS/tree.sarif"; then
  fail "raw dummy private key material leaked into tree report"
fi
git -C "$FIXTURE" reset -q -- dummy.key
rm -f "$FIXTURE/dummy.key"

# 5. Staged secret then cleaned ONLY in the worktree: the index blob still
#    contains the token and must be scanned, not the clean worktree copy.
STAGED_PAT="${TOKEN_PREFIX}""B8e4L1m6N3p9""Q2r5S8t1U4v7""W0x3Y6z9A2b5""C7d4E1"
printf 'token=%s\n' "$STAGED_PAT" > "$FIXTURE/staged-clean.txt"
git -C "$FIXTURE" add staged-clean.txt
printf 'token=cleaned-in-worktree-only\n' > "$FIXTURE/staged-clean.txt"
set +e
index_out=$(cd "$FIXTURE" && "$SCANNER" --log-opts="HEAD" --report-dir "$REPORTS" 2>&1)
index_rc=$?
set -e
(( index_rc == 1 )) || fail "staged secret cleaned only in worktree was not rejected (exit $index_rc): $index_out"
[[ "$index_out" != *"$STAGED_PAT"* ]] || fail "raw staged dummy PAT leaked to stdout/stderr"
if grep -qF "$STAGED_PAT" "$REPORTS/tree.json" "$REPORTS/tree.sarif"; then
  fail "raw staged dummy PAT leaked into tree report"
fi
grep -q 'REDACTED' "$REPORTS/tree.json" || fail "staged-divergence tree.json was not redacted"
git -C "$FIXTURE" reset -q -- staged-clean.txt
rm -f "$FIXTURE/staged-clean.txt"

# 6. Staged secret then deleted ONLY from the worktree (unstaged deletion):
#    the staged blob remains in the index and must still fail the scan.
STAGED_SLACK="xoxb-987654321098-""9876543210987-""ZyXwVuTs""RqPoNmLk""JiHgFeDc"
printf 'slack_token = %s\n' "$STAGED_SLACK" > "$FIXTURE/staged-deleted.txt"
git -C "$FIXTURE" add staged-deleted.txt
rm -f "$FIXTURE/staged-deleted.txt"
set +e
deleted_out=$(cd "$FIXTURE" && "$SCANNER" --log-opts="HEAD" --report-dir "$REPORTS" 2>&1)
deleted_rc=$?
set -e
(( deleted_rc == 1 )) || fail "unstaged deletion of staged secret was not rejected (exit $deleted_rc): $deleted_out"
[[ "$deleted_out" != *"$STAGED_SLACK"* ]] || fail "raw unstaged-deleted token leaked to stdout/stderr"
if grep -qF "$STAGED_SLACK" "$REPORTS/tree.json" "$REPORTS/tree.sarif"; then
  fail "raw unstaged-deleted token leaked into tree report"
fi
git -C "$FIXTURE" reset -q -- staged-deleted.txt

# 7. Static workflow contract: full history, official CLI only (no Gitleaks
#    Action license dependency), and redacted artifacts uploaded on failure.
WF="$REPO_ROOT/.github/workflows/gitleaks.yml"
[[ -f "$WF" ]] || fail "missing $WF"
grep -qE 'fetch-depth:[[:space:]]*0' "$WF" || fail "$WF must set fetch-depth: 0"
if grep -qF 'gitleaks/gitleaks-action' "$WF"; then
  fail "$WF must invoke the pinned CLI rather than gitleaks-action (license requirement)"
fi
grep -qF 'make scan-secrets' "$WF" || fail "$WF must run make scan-secrets"
grep -qF 'if: always()' "$WF" || fail "$WF must upload reports even when the scan fails"

printf 'OK: gitleaks negative tests passed (history-only, working-tree, staged key, index-vs-worktree clean/delete, redaction, CI contract)\n'

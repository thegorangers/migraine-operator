#!/usr/bin/env bash
# Release-gate checks for user-facing documentation and examples:
#   1. config/samples and documented MigraineRelease YAML blocks use apiVersion v1.
#   2. Every `make <target>` referenced in README/docs exists in the Makefile.
#   3. Local paths passed to `kubectl apply -f/-k` in README/docs exist.
#   4. Relative Markdown links in README and the operational guides resolve.
#   5. Every Ready-condition Reason constant in api/v1 is documented.
#   6. test-e2e.yml fetches full history and guards refs/tags/v1.6.0 before e2e.
#   7. State-machine, Job-hash, replacement, and alert text match controller behavior.
#   8. Gitleaks CI wiring, redaction defaults, and v2.0.0-rc.1 public-readiness docs.
set -euo pipefail

cd "$(dirname "$0")/.."

DOCS=(README.md SECURITY.md RELEASE.md CONTRIBUTING.md ROADMAP.md CHANGELOG.md)
while IFS= read -r doc; do
  DOCS+=("$doc")
done < <(git ls-files 'docs/*.md' 'docs/**/*.md' | sort)
fail() { echo "FAIL: $*" >&2; exit 1; }

for f in "${DOCS[@]}"; do
  [[ -f "$f" ]] || fail "missing documentation file: $f"
done

# 1a. Shipped sample manifests must all use the v1 API.
shopt -s nullglob
samples=(config/samples/*.yaml)
(( ${#samples[@]} > 0 )) || fail "no sample manifests found in config/samples"
for sample in "${samples[@]}"; do
  [[ "$sample" == *kustomization.yaml ]] && continue
  grep -qE '^apiVersion:[[:space:]]*migraine\.gorangers\.dev/v1[[:space:]]*$' "$sample" \
    || fail "$sample must use apiVersion: migraine.gorangers.dev/v1"
  if grep -qE '^apiVersion:[[:space:]]*migraine\.gorangers\.dev/v1(alpha1|beta1)' "$sample"; then
    fail "$sample still uses a legacy alpha/beta apiVersion"
  fi
done

# 1b. Fenced ```yaml blocks containing a MigraineRelease must use v1.
check_yaml_blocks() {
  awk -v file="$1" '
    /^```yaml/ { in_yaml=1; block=""; start=NR; next }
    /^```/ && in_yaml {
      if (block ~ /kind:[[:space:]]*MigraineRelease/ && block !~ /apiVersion:[[:space:]]*migraine\.gorangers\.dev\/v1[[:space:]]*\n/) {
        printf "FAIL: %s:%d MigraineRelease YAML block does not use migraine.gorangers.dev/v1\n", file, start > "/dev/stderr"
        exit 1
      }
      in_yaml=0; next
    }
    in_yaml { block = block $0 "\n" }
  ' "$1"
}
for doc in "${DOCS[@]}"; do
  check_yaml_blocks "$doc"
done

# 2. `make <target>` commands in README/docs must exist as Makefile targets.
make_targets=$(awk -F: '/^[a-zA-Z0-9_.-]+:/ && $1 !~ /^\.(PHONY|DEFAULT_GOAL)/ { split($1, a, " "); for (i in a) print a[i] }' Makefile | sort -u)
check_make_cmds() {
  local doc=$1 cmd target
  while IFS= read -r cmd; do
    # Strip leading flags (e.g. `make -C dir target` is not used in docs).
    target=$(awk '{for (i=2; i<=NF; i++) { if ($i ~ /^[A-Z_]+=/) continue; if ($i ~ /^-/) continue; print $i; exit }}' <<<"$cmd")
    [[ -n "$target" ]] || continue
    grep -qxF "$target" <<<"$make_targets" \
      || fail "$doc references non-existent make target '$target'"
  done < <({
    # Inline backticked commands and command lines in fenced/indented blocks;
    # avoids matching prose such as "make sure" or "make the release".
    grep -oE '`make[[:space:]]+[a-zA-Z0-9_.=-]+([[:space:]]+[A-Za-z0-9_.=-]+)*' "$doc" | sed 's/^`//' || true
    grep -E '^[[:space:]]*make[[:space:]]+[a-zA-Z0-9_.-]+' "$doc" || true
  } | sort -u)
}
for doc in "${DOCS[@]}"; do
  check_make_cmds "$doc"
done

# 3. Local paths referenced by `kubectl apply -f <path>` / `-k <path>`.
check_apply_paths() {
  local doc=$1 p
  while IFS= read -r p; do
    p=$(sed -E 's/[`),.;]+$//' <<<"$p")
    [[ "$p" == http* || "$p" == /* || "$p" == "~"* || "$p" == -* || "$p" == *\<* ]] && continue
    # Downloaded or locally rendered release bundle (not committed to git).
    [[ "$p" == "install.yaml" || "$p" == "dist/install.yaml" ]] && continue
    [[ -e "$p" ]] || fail "$doc runs kubectl apply on missing path '$p'"
  done < <(grep -oE 'kubectl apply -(f|k)[[:space:]]+[^[:space:]]+' "$doc" | awk '{print $NF}' || true)
}
for doc in "${DOCS[@]}"; do
  check_apply_paths "$doc"
done

# 4. Relative Markdown links must resolve on disk.
check_md_links() {
  local doc=$1 dir link path
  dir=$(dirname "$doc")
  while IFS= read -r link; do
    path=${link%%#*}
    [[ -z "$path" || "$path" == http* || "$path" == mailto:* ]] && continue
    [[ -e "$dir/$path" ]] || fail "$doc has broken relative link '$link'"
  done < <(grep -oE '\]\([^)]+\)' "$doc" | sed -E 's/^\]\(//; s/\)$//' | sort -u || true)
}
for doc in "${DOCS[@]}"; do
  check_md_links "$doc"
done

# 5. Every Ready-condition reason constant in the v1 API must be documented.
reasons=$(awk -F'"' '/^\tReason[A-Za-z]+[[:space:]]*=[[:space:]]*"/ {print $2}' api/v1/migrainerelease_types.go)
for reason in $reasons; do
  grep -qF "\`$reason\`" docs/guarantees.md \
    || fail "Reason '$reason' from api/v1/migrainerelease_types.go is not documented in docs/guarantees.md"
done

# 6. The Kind upgrade e2e extracts the v1.6.0 baseline via `git archive v1.6.0`.
#    A default shallow actions/checkout leaves tags absent, so the workflow must
#    fetch full history and fail fast on a missing baseline tag before running e2e.
e2e_wf=.github/workflows/test-e2e.yml
[[ -f "$e2e_wf" ]] || fail "missing $e2e_wf"
grep -qE 'fetch-depth:[[:space:]]*0' "$e2e_wf" \
  || fail "$e2e_wf must set fetch-depth: 0 so the v1.6.0 tag is available for git archive"
guard_line=$(grep -nE "git rev-parse --verify.*refs/tags/v1\.6\.0" "$e2e_wf" | head -n1 | cut -d: -f1 || true)
e2e_line=$(grep -nE '^[[:space:]]*run:[[:space:]]*make test-e2e' "$e2e_wf" | head -n1 | cut -d: -f1 || true)
[[ -n "$guard_line" && -n "$e2e_line" && "$guard_line" -lt "$e2e_line" ]] \
  || fail "$e2e_wf must verify refs/tags/v1.6.0 before running make test-e2e"

# 6b. CI Kind CLI and pinned migraine CLI ref must match the Makefile and never
#     float on `latest`.
kind_dl_line=$(grep -n 'kind.sigs.k8s.io/dl/' "$e2e_wf" | head -n1 | cut -d: -f1 || true)
[[ -n "$kind_dl_line" ]] || fail "$e2e_wf must install a pinned Kind CLI release"
if grep -qF 'kind.sigs.k8s.io/dl/latest/' "$e2e_wf"; then
  fail "$e2e_wf must not download the floating latest Kind CLI"
fi
grep -qF 'sha256sum --check' "$e2e_wf" || fail "$e2e_wf must verify the Kind CLI SHA256"
pinned_cli_ref=$(awk -F'[?= ]+' '/^MIGRAINE_CLI_REF / {print $NF}' Makefile | head -n1)
ci_cli_ref=$(awk '/repository: thegorangers\/migraine$/ {found=1} found && /ref:/ {print $2; exit}' "$e2e_wf")
[[ -n "$pinned_cli_ref" && "$ci_cli_ref" == "$pinned_cli_ref" ]] \
  || fail "$e2e_wf CLI ref ('$ci_cli_ref') must match Makefile MIGRAINE_CLI_REF ('$pinned_cli_ref')"

# 7a. A new release transitions straight to Running; Pending is only MigrationQueued.
pending_row=$(grep -E '^\| `Pending` \|' docs/guarantees.md || true)
[[ -n "$pending_row" ]] || fail "docs/guarantees.md is missing the Pending state-machine row"
if grep -qi 'initial state' <<<"$pending_row"; then
  fail "docs/guarantees.md Pending row must not claim an initial Pending transition"
fi
grep -qF 'never writes `Reason=Pending`' docs/guarantees.md \
  || fail "docs/guarantees.md must document that the reconciler never writes Reason=Pending"

# 7b. The README Job-name hash formula must list every input used by migrationJobName.
hash_expr=$(grep -oE 'sha256\([^)]+\)' README.md | head -n1 || true)
for field in tag migrationTag migrationsHash deployId migraineImage; do
  grep -qw "$field" <<<"$hash_expr" \
    || fail "README.md Job hash formula '$hash_expr' is missing '$field'"
done

# 7c. Running UID mismatch fails closed; Failed recovery and replacement adoption
#     require owner UID + full run fingerprint. Extract each contract bullet up to
#     the next blank line so generic mentions elsewhere in the file cannot mask a
#     deleted paragraph or a dropped owner-UID / replacement-adoption requirement.
extract_bullet() {
  awk -v prefix="$2" 'index($0, prefix) == 1 { on=1 } on && /^$/ { exit } on { print }' "$1"
}
require_bullet_tokens() {
  local file=$1 prefix=$2 label=$3 bullet token
  shift 3
  bullet=$(extract_bullet "$file" "$prefix")
  [[ -n "$bullet" ]] || fail "$file is missing the $label paragraph"
  for token in "$@"; do
    grep -qF "$token" <<<"$bullet" \
      || fail "$file $label paragraph is missing required contract detail '$token'"
  done
}
require_bullet_tokens docs/guarantees.md '- **Failed-run no-retry guard:**' 'Failed-recovery' \
  'NotFound' 'migraine_release_recovery_total' 'replacement' 'adopted' 'new UID' \
  'owner-UID' 'run-fingerprint' 'MigrationJobReplaced'
require_bullet_tokens docs/guarantees.md '- **Adoption vs UID replacement:**' 'adoption/UID-replacement' \
  'ownerReference' "release's UID" 'run-fingerprint' 'replacement' 'new UID' \
  'while a release is `Running`' '`reconcileRunningJob`' 'fails closed' 'MigrationJobReplaced'
require_bullet_tokens docs/upgrade.md '- **Previously `Failed` releases:**' 'upgrade Failed-releases' \
  'deleted or replaced' 'creates a fresh Job' 'adopts an existing replacement' \
  'owner UID' 'run fingerprint' 'live Job UID'

# 7d. Alerts must not blame all missing ConfigMaps on Pending; scope tag vs source errors.
if grep -qF 'Missing ConfigMaps/empty tags' config/prometheus/alerts.yaml; then
  fail "config/prometheus/alerts.yaml makes an unqualified claim about missing ConfigMaps"
fi
pending_alert=$(awk '/- alert: MigraineReleaseStuckPending/,/runbook_url:/' config/prometheus/alerts.yaml)
grep -qF 'source.configMapRef' <<<"$pending_alert" \
  || fail "MigraineReleaseStuckPending in alerts.yaml must note source.configMapRef errors leave the phase unchanged"

# 7e. Source/tar errors leave phase and Ready unchanged, but archiveError may update.
if grep -qE 'before any status write|without calling `updateStatus`' docs/guarantees.md; then
  fail "docs/guarantees.md overstates source-error behavior: archiveError may still be updated"
fi
require_bullet_tokens docs/guarantees.md '- **Pre-Job tag errors are `Failed`' 'source-error' \
  '`status.phase`' '`Ready`' '`status.archiveError`'

# 8. Public-readiness: Gitleaks gate wiring, v2.0.0-rc.1 consistency, license,
#    and no links to gitignored internal design docs.
for doc in "${DOCS[@]}"; do
  if grep -qE '\]\([^)]*docs/(plans|superpowers)/' "$doc"; then
    fail "$doc links to internal docs/plans or docs/superpowers content that is not published"
  fi
done

GL_WF=.github/workflows/gitleaks.yml
[[ -f "$GL_WF" ]] || fail "missing $GL_WF"
grep -qE 'fetch-depth:[[:space:]]*0' "$GL_WF" || fail "$GL_WF must set fetch-depth: 0 for full-history scanning"
grep -qF 'make scan-secrets' "$GL_WF" || fail "$GL_WF must run make scan-secrets"
grep -qF 'if: always()' "$GL_WF" || fail "$GL_WF must upload redacted reports even when the scan fails"
if grep -qF 'gitleaks/gitleaks-action' "$GL_WF"; then
  fail "$GL_WF must not depend on gitleaks-action (separate license)"
fi
grep -qF 'GITLEAKS_VERSION ?= v8.30.1' Makefile || fail "Makefile must pin GITLEAKS_VERSION v8.30.1"
grep -qF -- '--redact=100' hack/scan-secrets.sh || fail "hack/scan-secrets.sh must force --redact=100"
grep -qF -- '--log-opts="--all"' hack/scan-secrets.sh || fail "hack/scan-secrets.sh must default to full-history --all"
grep -qF 'test-gitleaks.sh' Makefile || fail "Makefile must run Gitleaks negative fixtures"

# 8b. Private cross-repo e2e checkout must use secrets.MIGRAINE_READ_TOKEN with
#     a fail-fast guard before checkout (never silently skip e2e).
e2e_wf=.github/workflows/test-e2e.yml
token_guard_line=$(grep -n 'Require MIGRAINE_READ_TOKEN' "$e2e_wf" | head -n1 | cut -d: -f1 || true)
cli_checkout_line=$(grep -n 'Checkout pinned migraine CLI source' "$e2e_wf" | head -n1 | cut -d: -f1 || true)
[[ -n "$token_guard_line" && -n "$cli_checkout_line" && "$token_guard_line" -lt "$cli_checkout_line" ]] \
  || fail "$e2e_wf must fail fast on missing MIGRAINE_READ_TOKEN before checking out the private CLI"
grep -qF 'token: ${{ secrets.MIGRAINE_READ_TOKEN }}' "$e2e_wf" \
  || fail "$e2e_wf must pass secrets.MIGRAINE_READ_TOKEN to the private migraine checkout"
grep -qF 'MIGRAINE_READ_TOKEN' CONTRIBUTING.md \
  || fail "CONTRIBUTING.md must document maintainer setup of the MIGRAINE_READ_TOKEN secret"

# 8c. Trivy misconfig scanning runs on rendered production overlays, not raw
#     Kustomize patch fragments; the narrow KSV-0114 policy is tested in CI.
for wf in .github/workflows/lint.yml .github/workflows/release.yml; do
  if grep -qF 'scanners: vuln,secret,misconfig' "$wf"; then
    fail "$wf still runs misconfig on standalone Kustomize patch files"
  fi
  grep -qF 'make scan-manifests' "$wf" || fail "$wf must run make scan-manifests"
  grep -qF 'REQUIRE_TRIVY=1 make test-trivy' "$wf" || fail "$wf must run test-trivy with REQUIRE_TRIVY=1"
done

for doc in SECURITY.md docs/compatibility.md RELEASE.md ROADMAP.md; do
  grep -qF 'v2.0.0-rc.1' "$doc" || fail "$doc must identify the v2.0.0-rc.1 release candidate"
done
if grep -qF 'v1.7.x' SECURITY.md docs/compatibility.md; then
  fail "support docs still reference the unshipped v1.7.x line"
fi
if grep -qF 'migrainectl_v<' docs/migrainectl/README.md; then
  fail "docs/migrainectl/README.md tarball name must omit the leading 'v' from <version>"
fi
[[ -f LICENSE ]] || fail "missing root LICENSE file"
head -3 LICENSE | grep -q 'Apache License' || fail "LICENSE must contain the Apache-2.0 text"

echo "docs and examples: OK"

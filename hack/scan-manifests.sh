#!/usr/bin/env bash
# Render the production cluster-wide, namespaced, and HA overlays and scan the
# rendered Kubernetes manifests (plus Dockerfile) with Trivy misconfig checks.
#
# Scanning standalone Kustomize patches flags partial Deployment fragments that
# lack the base container securityContext; scanning the rendered overlays tests
# the exact manifests operators apply. RBAC write access to admission webhook
# configurations is additionally validated against an exact resourceNames
# contract before Trivy runs with the narrow hack/trivy-ignore.rego exception.
#
# Usage:
#   hack/scan-manifests.sh                 render and scan with Trivy
#   hack/scan-manifests.sh --check-rbac DIR  validate rendered YAML in DIR only
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

KUSTOMIZE_BIN="${KUSTOMIZE:-$REPO_ROOT/bin/kustomize}"
if [[ ! -x "$KUSTOMIZE_BIN" ]]; then
  KUSTOMIZE_BIN=$(command -v kustomize || true)
fi
TRIVY_BIN="${TRIVY:-trivy}"
if [[ ! -x "$TRIVY_BIN" ]]; then
  TRIVY_BIN=$(command -v "$TRIVY_BIN" 2>/dev/null || true)
fi
POLICY="$REPO_ROOT/hack/trivy-ignore.rego"

check_rendered_rbac() {
  local dir=$1
  python3 - "$dir" <<'PY'
import glob
import os
import sys
import yaml

write_verbs = {"create", "update", "patch", "delete", "deletecollection", "impersonate", "*"}
hook_resources = {"mutatingwebhookconfigurations", "validatingwebhookconfigurations"}
expected_names = {
    "migraine-operator-mutating-webhook-configuration",
    "migraine-operator-validating-webhook-configuration",
}

found = 0
for path in sorted(glob.glob(os.path.join(sys.argv[1], "*.yaml"))):
    with open(path, encoding="utf-8") as fh:
        for doc in yaml.safe_load_all(fh):
            if not isinstance(doc, dict) or doc.get("kind") != "ClusterRole":
                continue
            name = doc.get("metadata", {}).get("name", "")
            for idx, rule in enumerate(doc.get("rules") or []):
                if not isinstance(rule, dict):
                    continue
                resources = set(rule.get("resources") or [])
                verbs = set(rule.get("verbs") or [])
                if not (resources & hook_resources):
                    continue
                names = set(rule.get("resourceNames") or [])
                if verbs & write_verbs:
                    if name != "migraine-operator-manager-role":
                        raise SystemExit(
                            f"FAIL: ClusterRole {name!r} in {path} grants webhook write verbs {sorted(verbs & write_verbs)}"
                        )
                    if resources != hook_resources or verbs != {"update", "patch"} or names != expected_names:
                        raise SystemExit(
                            f"FAIL: manager-role webhook write rule #{idx} in {path} is not least-privilege: "
                            f"resources={sorted(resources)} verbs={sorted(verbs)} resourceNames={sorted(names)}"
                        )
                    found += 1
                elif not names and {"get", "list", "watch"}.issubset(verbs):
                    # Unscoped informer read/watch required by cert-controller.
                    pass

if found == 0:
    raise SystemExit("FAIL: no least-privilege manager-role webhook write rule found in rendered manifests")
print(f"Rendered RBAC webhook write scope: OK ({found} name-scoped rule(s))")
PY
}

if [[ "${1:-}" == "--check-rbac" ]]; then
  [[ -n "${2:-}" && -d "$2" ]] || fail "--check-rbac requires an existing directory"
  check_rendered_rbac "$2"
  exit 0
fi

[[ -n "$KUSTOMIZE_BIN" && -x "$KUSTOMIZE_BIN" ]] || fail "kustomize not found; run 'make kustomize' first"
[[ -n "$TRIVY_BIN" && -x "$TRIVY_BIN" ]] || fail "trivy not found; install Trivy or set TRIVY=/path/to/trivy"
[[ -f "$POLICY" ]] || fail "missing ignore policy: $POLICY"

TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/migraine-rendered-scan.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT

"$KUSTOMIZE_BIN" build config/default > "$TMP_DIR/cluster-wide.yaml"
"$KUSTOMIZE_BIN" build --load-restrictor=LoadRestrictionsNone hack/testdata/with-namespaced > "$TMP_DIR/namespaced.yaml"
"$KUSTOMIZE_BIN" build hack/testdata/with-ha > "$TMP_DIR/high-availability.yaml"

check_rendered_rbac "$TMP_DIR"

# --ignore-policy scopes the single documented KSV-0114 exception to the exact
# manager-role resourceNames-scoped rule; every other finding exits 1.
"$TRIVY_BIN" fs --scanners misconfig --severity CRITICAL,HIGH --exit-code 1 \
  --ignore-policy "$POLICY" --cache-dir "${TRIVY_CACHE_DIR:-$TMP_DIR/trivy-cache}" \
  --skip-version-check "$TMP_DIR"
"$TRIVY_BIN" fs --scanners misconfig --severity CRITICAL,HIGH --exit-code 1 \
  --ignore-policy "$POLICY" --cache-dir "${TRIVY_CACHE_DIR:-$TMP_DIR/trivy-cache}" \
  --skip-version-check "$REPO_ROOT/Dockerfile"

#!/usr/bin/env bash
# Positive and negative tests for rendered-manifest Trivy scanning and the
# narrow KSV-0114 ignore policy (hack/trivy-ignore.rego).
#
# Set REQUIRE_TRIVY=1 in CI so a missing Trivy binary fails closed rather than
# skipping these checks.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"

TRIVY_BIN="${TRIVY:-trivy}"
if [[ ! -x "$TRIVY_BIN" ]]; then
  TRIVY_BIN=$(command -v "$TRIVY_BIN" 2>/dev/null || true)
fi
if [[ -z "$TRIVY_BIN" || ! -x "$TRIVY_BIN" ]]; then
  if [[ "${REQUIRE_TRIVY:-0}" == "1" ]]; then
    echo "FAIL: trivy is required (REQUIRE_TRIVY=1) but was not found in PATH" >&2
    exit 1
  fi
  echo "SKIP: trivy not installed (run with TRIVY=/path/to/trivy or in CI)"
  exit 0
fi

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/migraine-trivy-test.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT
export TRIVY_CACHE_DIR="$TMP_DIR/trivy-cache"

# 1. Real rendered production overlays must pass RBAC validation + Trivy.
TRIVY="$TRIVY_BIN" ./hack/scan-manifests.sh >/dev/null \
  || fail "rendered production manifests failed Trivy/RBAC validation"

# Render a clean cluster-wide baseline for the negative fixtures.
bin/kustomize build config/default > "$TMP_DIR/cluster-wide.yaml"
mkdir -p "$TMP_DIR/other-role" "$TMP_DIR/broad-verbs" "$TMP_DIR/insecure-deploy" "$TMP_DIR/expired"

# 2. A different ClusterRole with the exact same resourceNames must still fail
#    both the RBAC contract check and Trivy's KSV-0114 ignore policy.
cp "$TMP_DIR/cluster-wide.yaml" "$TMP_DIR/other-role/cluster-wide.yaml"
cat >> "$TMP_DIR/other-role/cluster-wide.yaml" <<'EOF'
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: other-webhook-writer
rules:
- apiGroups: ["admissionregistration.k8s.io"]
  resources: ["mutatingwebhookconfigurations", "validatingwebhookconfigurations"]
  resourceNames:
  - migraine-operator-mutating-webhook-configuration
  - migraine-operator-validating-webhook-configuration
  verbs: ["update", "patch"]
EOF
if ./hack/scan-manifests.sh --check-rbac "$TMP_DIR/other-role" >/dev/null 2>&1; then
  fail "RBAC validator accepted webhook write access on another ClusterRole"
fi
if "$TRIVY_BIN" fs --scanners misconfig --severity CRITICAL,HIGH --exit-code 1 \
     --ignore-policy "$REPO_ROOT/hack/trivy-ignore.rego" --cache-dir "$TRIVY_CACHE_DIR" \
     --skip-version-check "$TMP_DIR/other-role" >/dev/null 2>&1; then
  fail "Trivy ignore policy suppressed KSV-0114 on another ClusterRole"
fi

# 3a. Broadening manager-role's webhook write rule with `create` must fail the
#     rendered-manifest gate (the YAML validator checks exact verbs before Trivy;
#     Trivy truncates the trailing verbs out of its cause snippet on large files).
sed 's/^  - patch$/  - patch\n  - create/' "$TMP_DIR/cluster-wide.yaml" > "$TMP_DIR/broad-verbs/cluster-wide.yaml"
grep -q '^  - create$' "$TMP_DIR/broad-verbs/cluster-wide.yaml" || fail "failed to mutate verbs fixture"
if ./hack/scan-manifests.sh --check-rbac "$TMP_DIR/broad-verbs" >/dev/null 2>&1; then
  fail "RBAC validator accepted a create verb on manager-role webhook configs"
fi

# 3b. Removing resourceNames from manager-role's write rule (unscoped webhook
#     update/patch) must fail BOTH the RBAC validator and Trivy's Rego policy.
python3 - "$TMP_DIR/cluster-wide.yaml" "$TMP_DIR/broad-verbs/unscoped.yaml" <<'PY'
import sys, yaml
with open(sys.argv[1], encoding="utf-8") as fh:
    docs = list(yaml.safe_load_all(fh))
for d in docs:
    if isinstance(d, dict) and d.get("kind") == "ClusterRole" and d["metadata"]["name"] == "migraine-operator-manager-role":
        for rule in d["rules"]:
            if "update" in (rule.get("verbs") or []) and "mutatingwebhookconfigurations" in (rule.get("resources") or []):
                del rule["resourceNames"]
with open(sys.argv[2], "w", encoding="utf-8") as fh:
    yaml.safe_dump_all(docs, fh)
PY
if ./hack/scan-manifests.sh --check-rbac "$TMP_DIR/broad-verbs" >/dev/null 2>&1; then
  fail "RBAC validator accepted an unscoped webhook write rule"
fi
if "$TRIVY_BIN" fs --scanners misconfig --severity CRITICAL,HIGH --exit-code 1 \
     --ignore-policy "$REPO_ROOT/hack/trivy-ignore.rego" --cache-dir "$TRIVY_CACHE_DIR" \
     --skip-version-check "$TMP_DIR/broad-verbs/unscoped.yaml" >/dev/null 2>&1; then
  fail "Trivy ignore policy suppressed KSV-0114 on an unscoped manager-role write rule"
fi

# 4. Unrelated findings (KSV-0014: container without readOnlyRootFilesystem)
#    must remain fatal under the same ignore policy.
cat > "$TMP_DIR/insecure-deploy/deploy.yaml" <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: insecure
spec:
  selector:
    matchLabels:
      app: insecure
  template:
    metadata:
      labels:
        app: insecure
    spec:
      containers:
      - name: app
        image: registry.example.com/app:1.0.0
EOF
if "$TRIVY_BIN" fs --scanners misconfig --severity CRITICAL,HIGH --exit-code 1 \
     --ignore-policy "$REPO_ROOT/hack/trivy-ignore.rego" --cache-dir "$TRIVY_CACHE_DIR" \
     --skip-version-check "$TMP_DIR/insecure-deploy" >/dev/null 2>&1; then
  fail "Trivy ignore policy suppressed an unrelated KSV finding"
fi

# 5. Once the exception's expiry date has passed, the clean manifests must
#    fail closed again rather than silently keeping the exception.
sed 's/2027-01-18/2020-01-01/' "$REPO_ROOT/hack/trivy-ignore.rego" > "$TMP_DIR/expired/ignore.rego"
mkdir -p "$TMP_DIR/expired/manifests"
cp "$TMP_DIR/cluster-wide.yaml" "$TMP_DIR/expired/manifests/cluster-wide.yaml"
if "$TRIVY_BIN" fs --scanners misconfig --severity CRITICAL,HIGH --exit-code 1 \
     --ignore-policy "$TMP_DIR/expired/ignore.rego" --cache-dir "$TRIVY_CACHE_DIR" \
     --skip-version-check "$TMP_DIR/expired/manifests" >/dev/null 2>&1; then
  fail "expired KSV-0114 exception still suppressed the finding"
fi

printf 'OK: Trivy rendered-manifest scan + negative exception tests passed (other role, broadened verbs, unrelated KSV, expiry)\n'

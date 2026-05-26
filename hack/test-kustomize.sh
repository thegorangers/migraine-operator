#!/usr/bin/env bash
# Verifies kustomize render invariants for the operator manifest tree.
# Wired into `make test`.
set -euo pipefail

cd "$(dirname "$0")/.."

bin_kustomize=""
for cand in "$PWD/bin/kustomize" "$(command -v kustomize || true)"; do
  if [[ -x "$cand" ]]; then bin_kustomize="$cand"; break; fi
done
if [[ -z "${bin_kustomize:-}" ]]; then
  echo "kustomize not found; run 'make kustomize' first" >&2
  exit 1
fi

fail() { echo "FAIL: $*" >&2; exit 1; }

# Base: replicas=1, no PDB, RollingUpdate strategy present
base=$("$bin_kustomize" build config/default)
echo "$base" | grep -qE "^  replicas: 1$"        || fail "base lost 'replicas: 1'"
echo "$base" | grep -q "maxSurge: 1"             || fail "base missing maxSurge"
echo "$base" | grep -q "maxUnavailable: 0"       || fail "base missing maxUnavailable"
if echo "$base" | grep -q "kind: PodDisruptionBudget"; then
  fail "base contains PodDisruptionBudget (must be opt-in)"
fi

# With HA component: replicas=2, PDB minAvailable=1, strategy preserved
ha=$("$bin_kustomize" build hack/testdata/with-ha)
echo "$ha" | grep -qE "^  replicas: 2$"          || fail "HA missing 'replicas: 2'"
echo "$ha" | grep -q "kind: PodDisruptionBudget" || fail "HA missing PodDisruptionBudget"
echo "$ha" | grep -q "minAvailable: 1"           || fail "HA missing 'minAvailable: 1'"
echo "$ha" | grep -q "maxSurge: 1"               || fail "HA dropped RollingUpdate strategy"
echo "$ha" | grep -q "podAntiAffinity"           || fail "HA missing podAntiAffinity"

echo "kustomize render: OK"

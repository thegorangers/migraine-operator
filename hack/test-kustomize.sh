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

# Extract the manager ClusterRole document without an upstream grep -q pipeline
# (which would trip pipefail via SIGPIPE).
manager_clusterrole() {
  awk '
    /^kind: ClusterRole$/ { buf = ""; in_cr = 1 }
    in_cr { buf = buf $0 "\n" }
    /^---$/ {
      if (in_cr && index(buf, "  name: migraine-operator-manager-role\n") > 0) { printf "%s", buf; exit }
      in_cr = 0
    }'
}

# Base cluster-wide mode keeps working rights in the ClusterRole and scopes
# Secret access to the operator namespace via the generated cert Role.
base_cr=$(echo "$base" | manager_clusterrole)
echo "$base_cr" | grep -q "migrainereleases" \
  || fail "base ClusterRole lost cluster-wide working rights"
echo "$base_cr" | grep -q "events.k8s.io" \
  || fail "base ClusterRole missing events.k8s.io recorder rights"
echo "$base" | grep -q "migraine-operator-manager-cert-rolebinding" \
  || fail "base missing operator-namespace webhook cert RoleBinding"

# Namespaced component: the ClusterRole keeps only CRD + webhook configuration
# rules (so its ClusterRoleBinding grants no working rights), while working
# Roles stay namespace-scoped without Secret access.
ns_render=$("$bin_kustomize" build --load-restrictor=LoadRestrictionsNone hack/testdata/with-namespaced)
ns_watched=$("$bin_kustomize" build --load-restrictor=LoadRestrictionsNone hack/testdata/with-namespaced/watched)

cr_block=$(echo "$ns_render" | manager_clusterrole)
[[ -n "$cr_block" ]] || fail "namespaced render missing manager ClusterRole"
for forbidden in "migraine.gorangers.dev" "batch" "configmaps" "pods" "events" "secrets"; do
  if echo "$cr_block" | grep -q "$forbidden"; then
    fail "namespaced ClusterRole still grants working-resource rule: $forbidden"
  fi
done
echo "$cr_block" | grep -q "customresourcedefinitions"          || fail "namespaced ClusterRole lost CRD rule"
echo "$cr_block" | grep -q "validatingwebhookconfigurations"     || fail "namespaced ClusterRole lost webhook rule"
echo "$ns_render" | grep -qF -- "--watch-namespaces=\$(WATCH_NAMESPACES)" || fail "manager missing --watch-namespaces arg"

# Webhook-configuration write verbs (update/patch) must be split from the
# unscoped informer list/watch rule and restricted via resourceNames to the two
# operator webhook configurations (KSV-0114 least-privilege contract).
rbac_tmp=$(mktemp -d "${TMPDIR:-/tmp}/migraine-rbac-check.XXXXXX")
trap 'rm -rf "$rbac_tmp"' EXIT
echo "$base" > "$rbac_tmp/base.yaml"
echo "$ns_render" > "$rbac_tmp/namespaced.yaml"
./hack/scan-manifests.sh --check-rbac "$rbac_tmp" >/dev/null || fail "rendered webhook RBAC write scope is not least-privilege"

POLICY=hack/trivy-ignore.rego
for token in 'KSV-0114' "ClusterRole 'migraine-operator-manager-role'" 'resourceNames:' 'Owner: @thegorangers' 'Expires:' 'time.now_ns() < exception_expires_ns'; do
  grep -qF "$token" "$POLICY" || fail "$POLICY lost required exception guard '$token'"
done

echo "$ns_watched" | grep -q "^  namespace: team-a$"            || fail "watched Role missing namespace team-a"
echo "$ns_watched" | grep -q "migraine.gorangers.dev"           || fail "watched Role missing working rules"
echo "$ns_watched" | grep -q "events.k8s.io"                    || fail "watched Role missing events.k8s.io rights"
if echo "$ns_watched" | grep -q "secrets"; then
  fail "watched working Role must not grant Secret access"
fi

# Rendered admission webhooks must cover every served CRD version.
echo "$base" | python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if isinstance(d, dict)]
hooks = [d for d in docs if d.get("kind") in ("MutatingWebhookConfiguration", "ValidatingWebhookConfiguration")]
assert len(hooks) == 2, f"expected 2 admission webhook configs, got {len(hooks)}"
for h in hooks:
    kind = h.get("kind")
    for w in h.get("webhooks", []):
        for r in w.get("rules", []):
            got = set(r.get("apiVersions", []))
            assert got == {"v1", "v1alpha1", "v1beta1"}, f"{kind} apiVersions={got}"
' || fail "rendered admission webhook rules must cover v1, v1alpha1, and v1beta1"

echo "kustomize render: OK"

#!/usr/bin/env bash
# Install a verified candidate bundle into a fresh Kind cluster and run a
# consumer smoke check: rollout, webhook CA injection, image digest identity,
# and a server-side dry-run MigraineRelease apply against the live webhooks.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CANDIDATE_DIR=${1:?usage: smoke-kind-candidate.sh CANDIDATE_DIR}
CLUSTER=${SMOKE_KIND_CLUSTER:-migraine-release-verify}
KIND_BIN=${KIND:-kind}
KUBECTL=${KUBECTL:-kubectl}
TIMEOUT=${SMOKE_TIMEOUT:-180s}

BUNDLE=$(jq -r '.bundles[0]' "$CANDIDATE_DIR/candidate.json")
IMAGE_REF=$(jq -r '.images[0].ref' "$CANDIDATE_DIR/candidate.json")

cleanup() {
  "$KIND_BIN" delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

cleanup
"$KIND_BIN" create cluster --name "$CLUSTER" --wait 60s
export KUBECONFIG
KUBECONFIG=$("$KIND_BIN" get kubeconfig-path --name "$CLUSTER" 2>/dev/null || true)
if [[ -z "$KUBECONFIG" || ! -f "$KUBECONFIG" ]]; then
  KUBECONFIG=$(mktemp "${TMPDIR:-/tmp}/migraine-smoke-kubeconfig.XXXXXX")
  "$KIND_BIN" get kubeconfig --name "$CLUSTER" > "$KUBECONFIG"
fi
trap 'rm -f "$KUBECONFIG"; cleanup' EXIT

# For an unpublished dry-run candidate, load the locally built tarball into
# the cluster. A Docker-archive import re-serializes the manifest, so its
# containerd digest differs from the ko registry digest; moreover a private
# GHCR package rejects anonymous pulls by @sha256:. Run the smoke pod against
# the loaded immutable version tag while asserting the bundle itself pinned
# the exact verified candidate digest.
DEPLOY_IMAGE_REF="$IMAGE_REF"
if [[ -f "$CANDIDATE_DIR/operator.tar" ]]; then
  "$KIND_BIN" load image-archive "$CANDIDATE_DIR/operator.tar" --name "$CLUSTER"
  TAGGED_REF=$(tar -xOf "$CANDIDATE_DIR/operator.tar" manifest.json | jq -r '.[0].RepoTags[0]')
  DEPLOY_IMAGE_REF="$TAGGED_REF"
fi

RENDERED_BUNDLE=$(mktemp "${TMPDIR:-/tmp}/migraine-smoke-bundle.XXXXXX.yaml")
trap 'rm -f "$KUBECONFIG" "$RENDERED_BUNDLE"; cleanup' EXIT
sed "s|${IMAGE_REF}|${DEPLOY_IMAGE_REF}|g" "$CANDIDATE_DIR/$BUNDLE" > "$RENDERED_BUNDLE"
grep -qF "$IMAGE_REF" "$CANDIDATE_DIR/$BUNDLE" || {
  echo "FAIL: install bundle did not pin verified candidate image '$IMAGE_REF'" >&2
  exit 1
}

"$KUBECTL" apply -f "$RENDERED_BUNDLE"
if ! "$KUBECTL" -n migraine-operator-system rollout status deployment/migraine-operator-controller-manager --timeout="$TIMEOUT"; then
  "$KUBECTL" -n migraine-operator-system get pods -o wide >&2 || true
  "$KUBECTL" -n migraine-operator-system describe pods >&2 || true
  exit 1
fi

ACTUAL_IMAGE=$("$KUBECTL" -n migraine-operator-system get deployment migraine-operator-controller-manager \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].image}')
if [[ "$ACTUAL_IMAGE" != "$DEPLOY_IMAGE_REF" ]]; then
  echo "FAIL: cluster deployment image '${ACTUAL_IMAGE}' != expected '${DEPLOY_IMAGE_REF}'" >&2
  exit 1
fi

# Webhooks fail closed, so a non-empty CA bundle proves cert generation and
# webhook injection completed before we exercise the API.
for _ in $(seq 1 30); do
  CA_LEN=$("$KUBECTL" get validatingwebhookconfigurations -o jsonpath='{.items[?(@.metadata.name=="migraine-operator-validating-webhook-configuration")].webhooks[0].clientConfig.caBundle}' | wc -c)
  if (( CA_LEN > 20 )); then break; fi
  sleep 2
done
(( CA_LEN > 20 )) || { echo "FAIL: webhook CA bundle was not populated" >&2; exit 1; }

# A ready Deployment and populated CA can precede the Service endpoint update.
# Wait for an actual ready backend, then retry only the server-side smoke call;
# a persistent admission failure still fails the release verification.
for _ in $(seq 1 30); do
  ENDPOINTS=$("$KUBECTL" -n migraine-operator-system get endpoints migraine-operator-webhook-service -o jsonpath='{.subsets[*].addresses[*].ip}')
  if [[ -n "$ENDPOINTS" ]]; then break; fi
  sleep 2
done
[[ -n "${ENDPOINTS:-}" ]] || { echo "FAIL: webhook Service has no ready endpoints" >&2; exit 1; }

APPLIED=0
for _ in $(seq 1 15); do
  if "$KUBECTL" apply --dry-run=server -f "$REPO_ROOT/config/samples/migraine_v1_migrainerelease.yaml"; then
    APPLIED=1
    break
  fi
  sleep 2
done
(( APPLIED == 1 )) || { echo "FAIL: webhook smoke apply did not succeed" >&2; exit 1; }

printf 'OK: clean Kind install and smoke apply verified for %s\n' "$IMAGE_REF"

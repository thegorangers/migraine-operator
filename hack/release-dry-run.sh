#!/usr/bin/env bash
# Non-publishing release dry-run for migraine-operator.
# Builds the exact checked-out commit with ko (--push=false), emits an SPDX
# SBOM and SLSA provenance statement, renders the digest-pinned install bundle,
# signs the checksums with an ephemeral throwaway key, and runs the
# consumer-like verifier. Publishes nothing and uses no real signing identity.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"

TAG=${RELEASE_DRY_RUN_TAG:-v1.7.0-rc.1}
VERSION=${TAG#v}
COMMIT=$(git rev-parse HEAD)
OUT_DIR=${1:-$(mktemp -d "${TMPDIR:-/tmp}/migraine-release-dry-run.XXXXXX")}
KO_BIN=${KO:-ko}
COSIGN_BIN=${COSIGN:-cosign}
REPO_IMAGE=${KO_DOCKER_REPO:-ghcr.io/thegorangers/migraine-operator}

case "$OUT_DIR" in
  ""|"/"|"$HOME"|"$REPO_ROOT") echo "FAIL: unsafe output directory '$OUT_DIR'" >&2; exit 1 ;;
esac
rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR/dist" "$OUT_DIR/src"
echo "Building dry-run candidate ${TAG} (${COMMIT}) into ${OUT_DIR}"

# Build from a clean source archive so uncommitted files cannot leak into the
# binary or its provenance. Generated manifests must already be current.
git archive --format=tar HEAD | tar -x -C "$OUT_DIR/src"
make manifests generate
if ! git diff --quiet -- config api; then
  echo "FAIL: generated manifests/deepcopy are out of date; run 'make manifests generate'" >&2
  exit 1
fi

# ko writes the image tarball, SBOM, and digest without pushing to a registry.
(cd "$OUT_DIR/src" && \
  KO_DOCKER_REPO="$REPO_IMAGE" SOURCE_DATE_EPOCH=$(git -C "$REPO_ROOT" show -s --format=%ct HEAD) \
  "$KO_BIN" build ./cmd/ \
    --bare \
    --push=false \
    --platform=linux/amd64 \
    --tags="$VERSION" \
    --sbom=spdx \
    --sbom-dir="$OUT_DIR/sbom" \
    --tarball="$OUT_DIR/operator.tar" \
    --image-label="org.opencontainers.image.source=https://github.com/thegorangers/migraine-operator" \
    --image-label="org.opencontainers.image.revision=${COMMIT}" \
    --image-label="org.opencontainers.image.version=${VERSION}" \
    > "$OUT_DIR/image-ref.txt")

IMAGE_DIGEST_REF=$(tr -d '[:space:]' < "$OUT_DIR/image-ref.txt")
[[ "$IMAGE_DIGEST_REF" =~ @sha256:[0-9a-f]{64}$ ]] || {
  echo "FAIL: ko did not return a digest-pinned image reference: ${IMAGE_DIGEST_REF}" >&2
  exit 1
}

# Render the install bundle from the clean source archive against the exact
# digest rather than a mutable tag (leaves the working tree untouched).
make kustomize
(cd "$OUT_DIR/src/config/manager" && "$REPO_ROOT/bin/kustomize" edit set image controller="$IMAGE_DIGEST_REF")
"$REPO_ROOT/bin/kustomize" build "$OUT_DIR/src/config/default" > "$OUT_DIR/dist/install.yaml"

SBOM_FILE=$(find "$OUT_DIR/sbom" -name '*.spdx.json' | head -n1)
[[ -n "$SBOM_FILE" ]] || { echo "FAIL: ko did not emit an SPDX SBOM" >&2; exit 1; }
cp "$SBOM_FILE" "$OUT_DIR/sbom.spdx.json"

jq -n --arg d "${IMAGE_DIGEST_REF##*@sha256:}" --arg c "$COMMIT" --arg v "$VERSION" '{
  _type: "https://in-toto.io/Statement/v0.1",
  predicateType: "https://slsa.dev/provenance/v1",
  subject: [{name: "ghcr.io/thegorangers/migraine-operator", digest: {sha256: $d}}],
  predicate: {buildDefinition: {externalParameters: {commit: $c, version: $v}}}
}' > "$OUT_DIR/provenance.json"

(cd "$OUT_DIR" && sha256sum operator.tar dist/install.yaml > checksums.txt)

# Ephemeral dry-run signing key: proves the sign/verify path without touching
# Sigstore, a real identity, or any repository secret.
if [[ "${SKIP_LOCAL_SIGN:-false}" != true ]]; then
  COSIGN_PASSWORD=test-password "$COSIGN_BIN" generate-key-pair --output-key-prefix "$OUT_DIR/dryrun" >/dev/null 2>&1
  COSIGN_PASSWORD=test-password "$COSIGN_BIN" sign-blob --yes \
    --tlog-upload=false --use-signing-config=false --new-bundle-format=false \
    --key "$OUT_DIR/dryrun.key" \
    --output-signature "$OUT_DIR/checksums.txt.sig" "$OUT_DIR/checksums.txt" >/dev/null 2>&1
fi

jq -n --arg c "$COMMIT" --arg t "$TAG" --arg v "$VERSION" --arg ref "$IMAGE_DIGEST_REF" '{
  repository: "thegorangers/migraine-operator",
  commit: $c,
  tag: $t,
  version: $v,
  prerelease: ($v | contains("-")),
  checksums: "checksums.txt",
  artifacts: ["operator.tar"],
  bundles: ["dist/install.yaml"],
  images: [{ref: $ref, tags: ([$v] + (if ($v | contains("-")) then [] else ["latest"] end)), sbom: "sbom.spdx.json", provenance: "provenance.json"}]
}' > "$OUT_DIR/candidate.json"

VERIFY_ARGS=(--dir "$OUT_DIR" --commit "$COMMIT" --tag "$TAG")
if [[ "${SKIP_LOCAL_SIGN:-false}" != true ]]; then
  VERIFY_ARGS+=(--cosign-key "$OUT_DIR/dryrun.pub")
fi
./hack/verify-release-candidate.sh "${VERIFY_ARGS[@]}"
printf 'Dry-run candidate verified at %s (nothing published)\n' "$OUT_DIR"

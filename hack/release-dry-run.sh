#!/usr/bin/env bash
# Non-publishing release dry-run for migraine-operator.
# Builds the exact checked-out commit with ko (--push=false) for BOTH release
# images (operator and migrainectl), builds the migrainectl binary archives,
# emits SPDX SBOMs and SLSA provenance for both images, renders the
# digest-pinned install bundle, signs checksums/SBOMs/provenance with an
# ephemeral throwaway key, and runs the consumer-like verifier. Publishes
# nothing and uses no real signing identity.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"

TAG=$("$REPO_ROOT/hack/check-candidate-tag.sh")
VERSION=${TAG#v}
COMMIT=$(git rev-parse HEAD)
OUT_DIR=${1:-$(mktemp -d "${TMPDIR:-/tmp}/migraine-release-dry-run.XXXXXX")}
KO_BIN=${KO:-ko}
COSIGN_BIN=${COSIGN:-cosign}
COSIGN_PASSWORD=${COSIGN_PASSWORD:-test-password}
REPO_IMAGE=${KO_DOCKER_REPO:-ghcr.io/thegorangers/migraine-operator}
CTL_IMAGE=${KO_MIGRAINELCTL_REPO:-ghcr.io/thegorangers/migrainectl}
# Full release matrix runs in CI; local disk-constrained runs default to the
# host target while still exercising the real archive + checksum path.
DRY_RUN_TARGETS=${RELEASE_DRY_RUN_TARGETS:-linux/amd64}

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

EPOCH=$(git show -s --format=%ct HEAD)

build_image() {
  local repo=$1 main=$2 tarball=$3 sbom_out=$4 prov_out=$5 ref_out=$6
  (cd "$OUT_DIR/src" && \
    KO_DOCKER_REPO="$repo" SOURCE_DATE_EPOCH="$EPOCH" \
    "$KO_BIN" build "$main" \
      --bare \
      --push=false \
      --platform=linux/amd64 \
      --tags="$VERSION" \
      --sbom=spdx \
      --sbom-dir="$OUT_DIR/sbom-${main##*/}" \
      --tarball="$OUT_DIR/$tarball" \
      --image-label="org.opencontainers.image.source=https://github.com/thegorangers/migraine-operator" \
      --image-label="org.opencontainers.image.revision=${COMMIT}" \
      --image-label="org.opencontainers.image.version=${VERSION}" \
      > "$ref_out")

  local digest_ref
  digest_ref=$(tr -d '[:space:]' < "$ref_out")
  [[ "$digest_ref" =~ @sha256:[0-9a-f]{64}$ ]] || {
    echo "FAIL: ko did not return a digest-pinned image reference for ${repo}: ${digest_ref}" >&2
    exit 1
  }

  local sbom_file
  sbom_file=$(find "$OUT_DIR/sbom-${main##*/}" -name '*.spdx.json' | head -n1)
  [[ -n "$sbom_file" ]] || { echo "FAIL: ko did not emit an SPDX SBOM for ${repo}" >&2; exit 1; }
  cp "$sbom_file" "$OUT_DIR/$sbom_out"

  jq -n --arg d "${digest_ref##*@sha256:}" --arg n "$repo" --arg c "$COMMIT" --arg v "$VERSION" '{
    _type: "https://in-toto.io/Statement/v0.1",
    predicateType: "https://slsa.dev/provenance/v1",
    subject: [{name: $n, digest: {sha256: $d}}],
    predicate: {buildDefinition: {externalParameters: {commit: $c, version: $v}}}
  }' > "$OUT_DIR/$prov_out"
  printf '%s' "$digest_ref"
}

OP_REF=$(build_image "$REPO_IMAGE" ./cmd/ operator.tar sbom-operator.spdx.json provenance-operator.json "$OUT_DIR/operator-ref.txt")
CTL_REF=$(build_image "$CTL_IMAGE" ./cmd/migrainectl migrainectl.tar sbom-migrainectl.spdx.json provenance-migrainectl.json "$OUT_DIR/migrainectl-ref.txt")

# Render the install bundle from the clean source archive against the exact
# operator digest rather than a mutable tag (leaves the working tree untouched).
make kustomize
(cd "$OUT_DIR/src/config/manager" && "$REPO_ROOT/bin/kustomize" edit set image controller="$OP_REF")
"$REPO_ROOT/bin/kustomize" build "$OUT_DIR/src/config/default" > "$OUT_DIR/dist/install.yaml"

# Build the actual migrainectl release archives for the selected targets.
for target in $DRY_RUN_TARGETS; do
  GOOS=${target%/*}
  GOARCH=${target#*/}
  OUT="migrainectl_${VERSION}_${GOOS}_${GOARCH}"
  (cd "$OUT_DIR/src" && \
    CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" \
    go build -trimpath -ldflags "-s -w" -o "$OUT_DIR/$OUT" ./cmd/migrainectl)
  tar -czf "$OUT_DIR/${OUT}.tar.gz" -C "$OUT_DIR" "$OUT"
  rm -f "$OUT_DIR/$OUT"
done

# Sign and verify the exact artifacts that release.yml publishes.
(cd "$OUT_DIR" && sha256sum operator.tar migrainectl.tar migrainectl_*.tar.gz dist/install.yaml > checksums.txt)

COSIGN_PASSWORD="$COSIGN_PASSWORD" "$COSIGN_BIN" generate-key-pair --output-key-prefix "$OUT_DIR/dryrun" >/dev/null 2>&1
for f in checksums.txt sbom-operator.spdx.json provenance-operator.json sbom-migrainectl.spdx.json provenance-migrainectl.json; do
  COSIGN_PASSWORD="$COSIGN_PASSWORD" "$COSIGN_BIN" sign-blob --yes \
    --tlog-upload=false --use-signing-config=false --new-bundle-format=false \
    --key "$OUT_DIR/dryrun.key" \
    --output-signature "$OUT_DIR/${f}.sig" "$OUT_DIR/$f" >/dev/null 2>&1
done

ARCHIVES_JSON=$(cd "$OUT_DIR" && printf '%s\n' migrainectl_*.tar.gz | jq -R . | jq -s .)
jq -n --arg c "$COMMIT" --arg t "$TAG" --arg v "$VERSION" --arg op "$OP_REF" --arg ctl "$CTL_REF" \
  --argjson archives "$ARCHIVES_JSON" \
  --arg prerelease "$([[ "$VERSION" == *-* ]] && echo true || echo false)" '{
  repository: "thegorangers/migraine-operator",
  commit: $c,
  tag: $t,
  version: $v,
  prerelease: ($prerelease == "true"),
  checksums: "checksums.txt",
  artifacts: (["operator.tar", "migrainectl.tar"] + $archives),
  bundles: ["dist/install.yaml"],
  images: [
    {ref: $op, tags: ([$v] + (if ($prerelease == "true") then [] else ["latest"] end)), sbom: "sbom-operator.spdx.json", provenance: "provenance-operator.json"},
    {ref: $ctl, tags: ([$v] + (if ($prerelease == "true") then [] else ["latest"] end)), sbom: "sbom-migrainectl.spdx.json", provenance: "provenance-migrainectl.json"}
  ]
}' > "$OUT_DIR/candidate.json"

./hack/verify-release-candidate.sh \
  --dir "$OUT_DIR" --commit "$COMMIT" --tag "$TAG" --cosign-key "$OUT_DIR/dryrun.pub"
printf 'Dry-run candidate verified at %s (nothing published; single-arch linux/amd64 images — multi-arch index consumer verification pending Task 7)\n' "$OUT_DIR"

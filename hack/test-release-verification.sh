#!/usr/bin/env bash
# Behavioral tests for hack/verify-release-candidate.sh.
# Builds a minimal valid candidate plus intentionally invalid fixtures and
# asserts each invalid fixture fails closed with a diagnostic before publish.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
VERIFIER="$REPO_ROOT/hack/verify-release-candidate.sh"
TMP_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/migraine-release-verify-test.XXXXXX")
trap 'rm -rf "$TMP_ROOT"' EXIT

COMMIT=$(git -C "$REPO_ROOT" rev-parse HEAD)
TAG="v2.0.0-rc.1"
DIGEST="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
IMAGE_REF="ghcr.io/thegorangers/migraine-operator@sha256:${DIGEST}"

command -v cosign >/dev/null 2>&1 || { echo "FAIL: cosign is required for release-verification tests" >&2; exit 1; }
COSIGN_PASSWORD=test-password cosign generate-key-pair --output-key-prefix "$TMP_ROOT/trust" >/dev/null 2>&1
TRUST_KEY="$TMP_ROOT/trust.pub"

sign_blob() {
  local file=$1
  COSIGN_PASSWORD=test-password cosign sign-blob --yes \
    --tlog-upload=false --use-signing-config=false --new-bundle-format=false \
    --key "$TMP_ROOT/trust.key" --output-signature "${file}.sig" "$file" >/dev/null 2>&1
}

make_fixture() {
  local dir=$1
  mkdir -p "$dir/dist"
  printf 'candidate operator bundle\n' > "$dir/migrainectl_2.0.0-rc.1_linux_amd64.tar.gz"
  printf 'apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: manager\n          image: %s\n' "$IMAGE_REF" > "$dir/dist/install.yaml"
  cat > "$dir/sbom.spdx.json" <<EOF
{"spdxVersion":"SPDX-2.3","name":"migraine-operator","packages":[{"name":"migraine-operator","versionInfo":"2.0.0-rc.1"}]}
EOF
  cat > "$dir/provenance.json" <<EOF
{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://slsa.dev/provenance/v1","subject":[{"name":"ghcr.io/thegorangers/migraine-operator","digest":{"sha256":"${DIGEST}"}}],"predicate":{"buildDefinition":{}}}
EOF
  (cd "$dir" && sha256sum migrainectl_2.0.0-rc.1_linux_amd64.tar.gz dist/install.yaml > checksums.txt)
  sign_blob "$dir/checksums.txt"
  sign_blob "$dir/sbom.spdx.json"
  sign_blob "$dir/provenance.json"
  cat > "$dir/candidate.json" <<EOF
{
  "repository": "thegorangers/migraine-operator",
  "commit": "${COMMIT}",
  "tag": "${TAG}",
  "version": "2.0.0-rc.1",
  "prerelease": true,
  "checksums": "checksums.txt",
  "artifacts": ["migrainectl_2.0.0-rc.1_linux_amd64.tar.gz"],
  "bundles": ["dist/install.yaml"],
  "images": [
    {"ref": "${IMAGE_REF}", "tags": ["2.0.0-rc.1"], "sbom": "sbom.spdx.json", "provenance": "provenance.json"}
  ]
}
EOF
}

expect_pass() {
  local label=$1; shift
  if ! "$VERIFIER" "$@" >/dev/null; then
    printf 'FAIL: expected PASS for %s\n' "$label" >&2
    exit 1
  fi
  printf 'PASS: %s\n' "$label"
}

expect_fail() {
  local label=$1 pattern=$2; shift 2
  local out rc=0
  out=$("$VERIFIER" "$@" 2>&1) || rc=$?
  if [[ $rc -eq 0 ]]; then
    printf 'FAIL: expected rejection for %s, but verifier passed\n' "$label" >&2
    exit 1
  fi
  if ! grep -q "$pattern" <<<"$out"; then
    printf 'FAIL: %s failed with an unexpected diagnostic:\n%s\n' "$label" "$out" >&2
    exit 1
  fi
  printf 'PASS: %s rejected (%s)\n' "$label" "$pattern"
}

VALID="$TMP_ROOT/valid"
make_fixture "$VALID"
expect_pass "valid signed release candidate" --dir "$VALID" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# Negative 0: no cryptographic trust root must fail closed even for valid JSON.
expect_fail "missing cryptographic trust root" "cryptographic trust configuration is required" --dir "$VALID" --commit "$COMMIT" --tag "$TAG"

# Negative 1: altered checksum / tampered artifact bytes.
BAD_SUM="$TMP_ROOT/altered-checksum"
make_fixture "$BAD_SUM"
printf 'tampered\n' >> "$BAD_SUM/migrainectl_2.0.0-rc.1_linux_amd64.tar.gz"
expect_fail "altered checksum" "checksum verification failed" --dir "$BAD_SUM" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# Negative 2: a release candidate carrying the floating :latest tag.
BAD_LATEST="$TMP_ROOT/rc-latest"
make_fixture "$BAD_LATEST"
jq '.images[0].tags = ["2.0.0-rc.1", "latest"]' "$BAD_LATEST/candidate.json" > "$BAD_LATEST/candidate.json.new"
mv "$BAD_LATEST/candidate.json.new" "$BAD_LATEST/candidate.json"
expect_fail "RC tagged as latest" "must not publish floating stable tags" --dir "$BAD_LATEST" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# Negative 3a: requested tag does not match the candidate manifest tag.
expect_fail "tag mismatch" "tag mismatch" --dir "$VALID" --commit "$COMMIT" --tag "v2.0.0-rc.2" --cosign-key "$TRUST_KEY"

# Negative 3b: candidate built from a different commit than the checked-out HEAD.
BAD_COMMIT="$TMP_ROOT/commit-mismatch"
make_fixture "$BAD_COMMIT"
jq '.commit = "0000000000000000000000000000000000000000"' "$BAD_COMMIT/candidate.json" > "$BAD_COMMIT/candidate.json.new"
mv "$BAD_COMMIT/candidate.json.new" "$BAD_COMMIT/candidate.json"
expect_fail "commit mismatch" "tag/commit mismatch" --dir "$BAD_COMMIT" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# Negative 4: install bundle references a floating tag rather than the digest.
BAD_BUNDLE="$TMP_ROOT/floating-bundle"
make_fixture "$BAD_BUNDLE"
sed -i 's|image: .*|image: ghcr.io/thegorangers/migraine-operator:latest|' "$BAD_BUNDLE/dist/install.yaml"
(cd "$BAD_BUNDLE" && sha256sum migrainectl_2.0.0-rc.1_linux_amd64.tar.gz dist/install.yaml > checksums.txt)
sign_blob "$BAD_BUNDLE/checksums.txt"
expect_fail "floating image in install bundle" "unpinned image reference" --dir "$BAD_BUNDLE" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# Negative 5: plain unsigned SBOM JSON is not sufficient.
BAD_SBOM="$TMP_ROOT/unsigned-sbom"
make_fixture "$BAD_SBOM"
rm -f "$BAD_SBOM/sbom.spdx.json.sig"
expect_fail "unsigned SBOM" "missing SBOM signature" --dir "$BAD_SBOM" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# Negative 6: provenance altered after signing fails signature verification.
BAD_PROV="$TMP_ROOT/tampered-provenance"
make_fixture "$BAD_PROV"
jq '.predicate.buildDefinition.extra = "tampered"' "$BAD_PROV/provenance.json" > "$BAD_PROV/provenance.json.new"
mv "$BAD_PROV/provenance.json.new" "$BAD_PROV/provenance.json"
expect_fail "tampered signed provenance" "cosign signature verification failed for provenance" --dir "$BAD_PROV" --commit "$COMMIT" --tag "$TAG" --cosign-key "$TRUST_KEY"

# CI tag guard: release dry-runs must use the exact pushed tag.
out=$(GITHUB_ACTIONS=true GITHUB_REF_TYPE=tag GITHUB_REF_NAME="$TAG" RELEASE_DRY_RUN_TAG="v2.0.0-rc.2" "$REPO_ROOT/hack/check-candidate-tag.sh" 2>&1) && {
  echo "FAIL: wrong CI tag was accepted: $out" >&2; exit 1;
} || true
grep -q "tag mismatch" <<<"$out" || { echo "FAIL: unexpected wrong-tag diagnostic: $out" >&2; exit 1; }
printf 'PASS: wrong CI release tag rejected (%s)\n' "tag mismatch"

out=$(GITHUB_ACTIONS=true GITHUB_REF_TYPE=tag GITHUB_REF_NAME="$TAG" RELEASE_DRY_RUN_TAG="" "$REPO_ROOT/hack/check-candidate-tag.sh" 2>&1) && {
  echo "FAIL: missing CI tag was accepted" >&2; exit 1;
} || true
grep -q "is required" <<<"$out" || { echo "FAIL: unexpected missing-tag diagnostic: $out" >&2; exit 1; }
printf 'PASS: missing CI release tag rejected\n'

# Static workflow wiring: release.yml must pass the pushed tag into the
# dry-run, and PR checks must scan BOTH operator and migrainectl image tarballs.
WF_RELEASE="$REPO_ROOT/.github/workflows/release.yml"
WF_TEST="$REPO_ROOT/.github/workflows/test.yml"
grep -qF 'RELEASE_DRY_RUN_TAG: ${{ github.ref_name }}' "$WF_RELEASE" \
  || { echo "FAIL: release.yml verify-candidate does not pass RELEASE_DRY_RUN_TAG from github.ref_name" >&2; exit 1; }
for tar in operator.tar migrainectl.tar; do
  grep -qF "input: \${{ runner.temp }}/candidate/${tar}" "$WF_TEST" \
    || { echo "FAIL: test.yml is missing the Trivy image scan for ${tar}" >&2; exit 1; }
done
printf 'PASS: workflow tag passthrough and PR image scans wired\n'

# Kind smoke: unpublished tarball runs must use the loaded immutable tag while
# still asserting the bundle pinned the verified @sha256: digest.
SMOKE_SCRIPT="$REPO_ROOT/hack/smoke-kind-candidate.sh"
grep -qF 'DEPLOY_IMAGE_REF="$TAGGED_REF"' "$SMOKE_SCRIPT" \
  || { echo "FAIL: smoke-kind-candidate.sh must deploy the loaded immutable tag for local tarballs" >&2; exit 1; }
grep -qF 'grep -qF "$IMAGE_REF" "$CANDIDATE_DIR/$BUNDLE"' "$SMOKE_SCRIPT" \
  || { echo "FAIL: smoke-kind-candidate.sh must verify the bundle pins the verified digest" >&2; exit 1; }
printf 'PASS: Kind smoke pins verified digest and runs loaded tarball tag\n'


# Post-release verification workflow must cryptographically verify SBOM and SLSA
# provenance attestations plus the checksum signature, never JSON well-formedness alone.
WF_VERIFY="$REPO_ROOT/.github/workflows/release-verify.yml"
for needle in \
  'gh attestation verify' \
  'cosign verify-attestation --type spdxjson' \
  'cosign verify-blob' \
  'cosign-release: v3.0.6'; do
  grep -qF "$needle" "$WF_VERIFY" || { echo "FAIL: release-verify.yml missing cryptographic check: $needle" >&2; exit 1; }
done
if grep -qF 'SBOM attestation verification intentionally omitted' "$WF_VERIFY"; then
  echo "FAIL: release-verify.yml still skips attestation verification" >&2; exit 1
fi
WF_RELEASE="$REPO_ROOT/.github/workflows/release.yml"
grep -qE '^  release-bundle:' "$WF_RELEASE" \
  || { echo "FAIL: release.yml must publish the digest-pinned install.yaml bundle" >&2; exit 1; }
grep -qF 'install.yaml' "$WF_RELEASE" \
  || { echo "FAIL: release.yml must attach install.yaml to the GitHub release" >&2; exit 1; }
printf 'PASS: post-release workflow verifies signatures, SBOM + SLSA attestations, and release bundle\n'

# Cross-job OPERATOR_IMAGE_REF handoff: ko prints the FULL digest-pinned
# reference (repo@sha256:<64 hex>) on stdout. release-bundle must pass that
# exact value to `make build-installer IMG="$OPERATOR_IMAGE_REF"` with no
# repository/@ reconstruction, render the exact pinned image in install.yaml,
# and reject the historical doubled-prefix handoff.
RENDER_SCRIPT="$REPO_ROOT/hack/render-release-bundle.sh"
[[ -x "$RENDER_SCRIPT" ]] \
  || { echo "FAIL: hack/render-release-bundle.sh is required for the release-bundle handoff" >&2; exit 1; }
make -C "$REPO_ROOT" kustomize controller-gen >/dev/null

HANDOFF_SRC="$TMP_ROOT/handoff-src"
mkdir -p "$HANDOFF_SRC"
tar --exclude=./.git --exclude=./bin --exclude=./.superpowers --exclude=./dist -cf - . \
  | tar -xf - -C "$HANDOFF_SRC"

at_count=$(tr -cd '@' <<<"$IMAGE_REF" | wc -c)
[[ "$at_count" -eq 1 ]] || { echo "FAIL: simulated ko output must carry exactly one @: $IMAGE_REF" >&2; exit 1; }

BUILD_DIR="$HANDOFF_SRC" LOCALBIN="$REPO_ROOT/bin" \
  "$RENDER_SCRIPT" "$IMAGE_REF" "$TMP_ROOT/handoff-install.yaml" >/dev/null \
  || { echo "FAIL: full ko image ref was rejected on render" >&2; exit 1; }
grep -qxF "        image: ${IMAGE_REF}" "$TMP_ROOT/handoff-install.yaml" \
  || { echo "FAIL: rendered install.yaml does not pin the exact operator image $IMAGE_REF" >&2; exit 1; }
if grep -qF 'ghcr.io/thegorangers/migraine-operator@ghcr.io/' "$TMP_ROOT/handoff-install.yaml"; then
  echo "FAIL: rendered install.yaml contains a doubled operator repository prefix" >&2
  exit 1
fi
printf 'PASS: cross-job full image ref renders single-@ digest-pinned install.yaml\n'

# Single-tag / --push=false ko builds print repo:<tag>@sha256:<digest>; that
# full ko stdout ref must also pass through unchanged with exactly one @.
TAGGED_IMAGE_REF="ghcr.io/thegorangers/migraine-operator:2.0.0-rc.1@sha256:${DIGEST}"
[[ "$(tr -cd '@' <<<"$TAGGED_IMAGE_REF" | wc -c)" -eq 1 ]] \
  || { echo "FAIL: tagged ko output must carry exactly one @: $TAGGED_IMAGE_REF" >&2; exit 1; }
BUILD_DIR="$HANDOFF_SRC" LOCALBIN="$REPO_ROOT/bin" \
  "$RENDER_SCRIPT" "$TAGGED_IMAGE_REF" "$TMP_ROOT/tagged-install.yaml" >/dev/null \
  || { echo "FAIL: tagged full ko image ref was rejected on render" >&2; exit 1; }
grep -qxF "        image: ${TAGGED_IMAGE_REF}" "$TMP_ROOT/tagged-install.yaml" \
  || { echo "FAIL: rendered install.yaml does not pin $TAGGED_IMAGE_REF" >&2; exit 1; }
printf 'PASS: tagged full ko image ref renders single-@ digest-pinned install.yaml\n'

DOUBLED_REF="ghcr.io/thegorangers/migraine-operator@${IMAGE_REF}"
out=$(BUILD_DIR="$HANDOFF_SRC" LOCALBIN="$REPO_ROOT/bin" \
  "$RENDER_SCRIPT" "$DOUBLED_REF" "$TMP_ROOT/doubled-install.yaml" 2>&1) && {
  echo "FAIL: doubled-prefix image ref was accepted: $out" >&2; exit 1;
} || true
grep -q "exactly one '@'" <<<"$out" \
  || { echo "FAIL: doubled-prefix rejection missing diagnostic: $out" >&2; exit 1; }
printf 'PASS: doubled-prefix OPERATOR_IMAGE_REF rejected (%s)\n' "exactly one '@'"

out=$(BUILD_DIR="$HANDOFF_SRC" LOCALBIN="$REPO_ROOT/bin" \
  "$RENDER_SCRIPT" "sha256:${DIGEST}" "$TMP_ROOT/bare-digest-install.yaml" 2>&1) && {
  echo "FAIL: bare digest without repository was accepted: $out" >&2; exit 1;
} || true
grep -q "exactly one '@'" <<<"$out" \
  || { echo "FAIL: bare-digest rejection missing diagnostic: $out" >&2; exit 1; }
printf 'PASS: bare digest OPERATOR_IMAGE_REF rejected\n'

grep -qF 'operator_image_ref: ${{ steps.ko.outputs.image_ref }}' "$WF_RELEASE" \
  || { echo "FAIL: release.yml release job must export full ko output as operator_image_ref" >&2; exit 1; }
grep -qF 'OPERATOR_IMAGE_REF: ${{ needs.release.outputs.operator_image_ref }}' "$WF_RELEASE" \
  || { echo "FAIL: release.yml release-bundle must consume needs.release.outputs.operator_image_ref" >&2; exit 1; }
if grep -qF 'ghcr.io/thegorangers/migraine-operator@${OPERATOR_' "$WF_RELEASE"; then
  echo "FAIL: release.yml still reconstructs the operator image with a repository/@ prefix" >&2
  exit 1
fi
grep -qF 'make build-installer IMG="$IMAGE_REF"' "$RENDER_SCRIPT" \
  || { echo "FAIL: render-release-bundle.sh must pass the full ref directly to make build-installer" >&2; exit 1; }
grep -qF 'hack/render-release-bundle.sh' "$REPO_ROOT/hack/release-dry-run.sh" \
  || { echo "FAIL: release-dry-run.sh must exercise the release-bundle render contract" >&2; exit 1; }
printf 'PASS: release.yml and release-dry-run.sh wired to the shared full-ref bundle contract\n'

bash "$REPO_ROOT/hack/test-post-release.sh"
printf 'All release-verification self-tests passed.\n'

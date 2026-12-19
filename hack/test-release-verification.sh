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
TAG="v1.7.0-rc.1"
DIGEST="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
IMAGE_REF="ghcr.io/thegorangers/migraine-operator@sha256:${DIGEST}"

make_fixture() {
  local dir=$1
  mkdir -p "$dir/dist"
  printf 'candidate operator bundle\n' > "$dir/migrainectl_1.7.0-rc.1_linux_amd64.tar.gz"
  printf 'apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: manager\n          image: %s\n' "$IMAGE_REF" > "$dir/dist/install.yaml"
  cat > "$dir/sbom.spdx.json" <<EOF
{"spdxVersion":"SPDX-2.3","name":"migraine-operator","packages":[{"name":"migraine-operator","versionInfo":"1.7.0-rc.1"}]}
EOF
  cat > "$dir/provenance.json" <<EOF
{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://slsa.dev/provenance/v1","subject":[{"name":"ghcr.io/thegorangers/migraine-operator","digest":{"sha256":"${DIGEST}"}}],"predicate":{"buildDefinition":{}}}
EOF
  (cd "$dir" && sha256sum migrainectl_1.7.0-rc.1_linux_amd64.tar.gz dist/install.yaml > checksums.txt)
  cat > "$dir/candidate.json" <<EOF
{
  "repository": "thegorangers/migraine-operator",
  "commit": "${COMMIT}",
  "tag": "${TAG}",
  "version": "1.7.0-rc.1",
  "prerelease": true,
  "checksums": "checksums.txt",
  "artifacts": ["migrainectl_1.7.0-rc.1_linux_amd64.tar.gz"],
  "bundles": ["dist/install.yaml"],
  "images": [
    {"ref": "${IMAGE_REF}", "tags": ["1.7.0-rc.1"], "sbom": "sbom.spdx.json", "provenance": "provenance.json"}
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
expect_pass "valid release candidate" --dir "$VALID" --commit "$COMMIT" --tag "$TAG"

# Negative 1: altered checksum / tampered artifact bytes.
BAD_SUM="$TMP_ROOT/altered-checksum"
make_fixture "$BAD_SUM"
printf 'tampered\n' >> "$BAD_SUM/migrainectl_1.7.0-rc.1_linux_amd64.tar.gz"
expect_fail "altered checksum" "checksum verification failed" --dir "$BAD_SUM" --commit "$COMMIT" --tag "$TAG"

# Negative 2: a release candidate carrying the floating :latest tag.
BAD_LATEST="$TMP_ROOT/rc-latest"
make_fixture "$BAD_LATEST"
jq '.images[0].tags = ["1.7.0-rc.1", "latest"]' "$BAD_LATEST/candidate.json" > "$BAD_LATEST/candidate.json.new"
mv "$BAD_LATEST/candidate.json.new" "$BAD_LATEST/candidate.json"
expect_fail "RC tagged as latest" "must not publish floating stable tags" --dir "$BAD_LATEST" --commit "$COMMIT" --tag "$TAG"

# Negative 3a: requested tag does not match the candidate manifest tag.
expect_fail "tag mismatch" "tag mismatch" --dir "$VALID" --commit "$COMMIT" --tag "v1.7.0-rc.2"

# Negative 3b: candidate built from a different commit than the checked-out HEAD.
BAD_COMMIT="$TMP_ROOT/commit-mismatch"
make_fixture "$BAD_COMMIT"
jq '.commit = "0000000000000000000000000000000000000000"' "$BAD_COMMIT/candidate.json" > "$BAD_COMMIT/candidate.json.new"
mv "$BAD_COMMIT/candidate.json.new" "$BAD_COMMIT/candidate.json"
expect_fail "commit mismatch" "tag/commit mismatch" --dir "$BAD_COMMIT" --commit "$COMMIT" --tag "$TAG"

# Negative 4: install bundle references a floating tag rather than the digest.
BAD_BUNDLE="$TMP_ROOT/floating-bundle"
make_fixture "$BAD_BUNDLE"
sed -i 's|image: .*|image: ghcr.io/thegorangers/migraine-operator:latest|' "$BAD_BUNDLE/dist/install.yaml"
(cd "$BAD_BUNDLE" && sha256sum migrainectl_1.7.0-rc.1_linux_amd64.tar.gz dist/install.yaml > checksums.txt)
expect_fail "floating image in install bundle" "unpinned image reference" --dir "$BAD_BUNDLE" --commit "$COMMIT" --tag "$TAG"

printf 'All release-verification self-tests passed.\n'

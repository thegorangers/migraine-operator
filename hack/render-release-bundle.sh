#!/usr/bin/env bash
# Render the consolidated install bundle from the full digest-pinned operator
# image reference emitted by `ko build` on stdout (for example
# ghcr.io/thegorangers/migraine-operator@sha256:<64 hex> or, for a single-tag
# / --push=false build, ghcr.io/thegorangers/migraine-operator:<tag>@sha256:<64 hex>).
#
# The reference already carries the repository and a single '@'; never prepend
# a repository or '@' here. Shared by release.yml's release-bundle job, the
# non-publishing release dry-run, and the cross-job handoff regression tests.
#
# Usage: hack/render-release-bundle.sh <full-image-ref> [output-yaml]
#   BUILD_DIR  source tree where `make build-installer` runs (default: repo root)
#   LOCALBIN   tool directory passed to make (default: <repo>/bin)
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
IMAGE_REF=${1:-}
OUTPUT=${2:-dist/install.yaml}
BUILD_DIR=${BUILD_DIR:-$REPO_ROOT}
LOCALBIN=${LOCALBIN:-$REPO_ROOT/bin}
EXPECTED_REPO=${OPERATOR_IMAGE_REPO:-ghcr.io/thegorangers/migraine-operator}

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

[[ -n "$IMAGE_REF" ]] || fail "OPERATOR_IMAGE_REF is required"
[[ "$IMAGE_REF" == *@* && "${IMAGE_REF#*@}" != *@* ]] \
  || fail "OPERATOR_IMAGE_REF must contain exactly one '@': '${IMAGE_REF}'"
[[ "$IMAGE_REF" =~ ^${EXPECTED_REPO}(:[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}$ ]] \
  || fail "OPERATOR_IMAGE_REF must be '${EXPECTED_REPO}[:<tag>]@sha256:<64 lowercase hex>', got '${IMAGE_REF}'"

(cd "$BUILD_DIR" && make build-installer IMG="$IMAGE_REF" LOCALBIN="$LOCALBIN")
if [[ "$(cd "$BUILD_DIR" && pwd)" != "$REPO_ROOT" ]]; then
  mkdir -p "$(dirname "$OUTPUT")"
  cp "$BUILD_DIR/dist/install.yaml" "$OUTPUT"
fi

grep -qF "image: $IMAGE_REF" "$OUTPUT" \
  || fail "$OUTPUT did not pin the published operator image $IMAGE_REF"
printf 'Rendered %s pinned to %s\n' "$OUTPUT" "$IMAGE_REF"

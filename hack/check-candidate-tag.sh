#!/usr/bin/env bash
# Resolve and validate the release-candidate tag before any build or publish.
# CI tag runs must pass RELEASE_DRY_RUN_TAG matching GITHUB_REF_NAME; the
# fallback default exists only for local dry-runs.
set -euo pipefail

if [[ "${GITHUB_ACTIONS:-}" == "true" && "${GITHUB_REF_TYPE:-}" == "tag" ]]; then
  if [[ -z "${RELEASE_DRY_RUN_TAG:-}" ]]; then
    echo "FAIL: RELEASE_DRY_RUN_TAG is required in CI tag runs" >&2
    exit 1
  fi
  if [[ "$RELEASE_DRY_RUN_TAG" != "${GITHUB_REF_NAME:-}" ]]; then
    echo "FAIL: tag mismatch: RELEASE_DRY_RUN_TAG='${RELEASE_DRY_RUN_TAG}' does not match GITHUB_REF_NAME='${GITHUB_REF_NAME:-}'" >&2
    exit 1
  fi
fi

# CRD v1 storage-version bump requires a major release under RELEASE.md;
# the clean-room-accepted candidate will be tagged v2.0.0-rc.1.
TAG=${RELEASE_DRY_RUN_TAG:-v2.0.0-rc.1}
if [[ ! "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  echo "FAIL: invalid release candidate tag '${TAG}'; expected vX.Y.Z or vX.Y.Z-rcN" >&2
  exit 1
fi
printf '%s\n' "$TAG"

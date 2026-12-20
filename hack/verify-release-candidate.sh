#!/usr/bin/env bash
# Consumer-like verification of a release candidate before any publication.
#
# Checks the exact source commit and tag, sha256 checksums of every archive and
# install bundle, digest-pinned container images, SPDX SBOMs, SLSA/in-toto
# provenance subjects, and (optionally) a cosign signature or live Kind smoke
# apply. Never pushes images, tags, or GitHub releases.
#
# Usage:
#   hack/verify-release-candidate.sh --dir DIR --commit SHA [--tag TAG]
#                                    [--cosign-key PUBLIC_KEY] [--kind-smoke]
set -euo pipefail

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

CANDIDATE_DIR=""
EXPECTED_COMMIT=""
EXPECTED_TAG=""
COSIGN_KEY=""
COSIGN_IDENTITY=""
KIND_SMOKE=false

while (($# > 0)); do
  case "$1" in
    --dir) CANDIDATE_DIR="${2:-}"; shift 2 ;;
    --commit) EXPECTED_COMMIT="${2:-}"; shift 2 ;;
    --tag) EXPECTED_TAG="${2:-}"; shift 2 ;;
    --cosign-key) COSIGN_KEY="${2:-}"; shift 2 ;;
    --cosign-identity) COSIGN_IDENTITY="${2:-}"; shift 2 ;;
    --kind-smoke) KIND_SMOKE=true; shift ;;
    -h|--help)
      sed -n '1,14p' "$0"
      exit 0
      ;;
    *) fail "unknown argument: $1" ;;
  esac
done

[[ -n "$CANDIDATE_DIR" && -d "$CANDIDATE_DIR" ]] || fail "--dir must point to an existing candidate directory"
[[ "$EXPECTED_COMMIT" =~ ^[0-9a-f]{40}$ ]] || fail "--commit must be an exact 40-character lowercase git SHA"
if [[ -z "$COSIGN_KEY" && -z "$COSIGN_IDENTITY" ]]; then
  fail "cryptographic trust configuration is required (--cosign-key for dry-runs or --cosign-identity for published releases)"
fi
if [[ -n "$COSIGN_KEY" && -n "$COSIGN_IDENTITY" ]]; then
  fail "pass either --cosign-key or --cosign-identity, not both"
fi
command -v jq >/dev/null 2>&1 || fail "jq is required to validate the candidate manifest and SBOM"
command -v cosign >/dev/null 2>&1 || fail "cosign is required for signature and attestation verification"

MANIFEST="$CANDIDATE_DIR/candidate.json"
[[ -f "$MANIFEST" ]] || fail "missing candidate manifest: $MANIFEST"
jq -e . "$MANIFEST" >/dev/null 2>&1 || fail "candidate manifest is not valid JSON: $MANIFEST"

# 1. Exact commit and tag identity.
CAND_COMMIT=$(jq -r '.commit // ""' "$MANIFEST")
CAND_TAG=$(jq -r '.tag // ""' "$MANIFEST")
CAND_VERSION=$(jq -r '.version // ""' "$MANIFEST")
CAND_PRERELEASE=$(jq -r '.prerelease // false' "$MANIFEST")

[[ "$CAND_COMMIT" == "$EXPECTED_COMMIT" ]] \
  || fail "tag/commit mismatch: candidate commit ${CAND_COMMIT:-<empty>} does not match checked-out commit ${EXPECTED_COMMIT}"
[[ -n "$CAND_TAG" && -n "$CAND_VERSION" ]] || fail "candidate manifest must set non-empty tag and version"
[[ "$CAND_TAG" == "v${CAND_VERSION}" ]] \
  || fail "tag mismatch: tag '${CAND_TAG}' does not match version 'v${CAND_VERSION}'"
if [[ -n "$EXPECTED_TAG" && "$CAND_TAG" != "$EXPECTED_TAG" ]]; then
  fail "tag mismatch: candidate tag '${CAND_TAG}' does not match requested tag '${EXPECTED_TAG}'"
fi

IS_PRERELEASE=false
[[ "$CAND_VERSION" == *-* ]] && IS_PRERELEASE=true
if [[ "$CAND_PRERELEASE" != "$IS_PRERELEASE" ]]; then
  fail "release metadata mismatch: version '${CAND_VERSION}' prerelease=${IS_PRERELEASE} but manifest says prerelease=${CAND_PRERELEASE}"
fi

# 2. Release-candidate floating-tag policy: an RC must never carry :latest,
# :alpine, or :stable tags that consumers treat as the current stable release.
if [[ "$IS_PRERELEASE" == true ]]; then
  FLOATING=$(jq -r '[.images[]?.tags[]? | select(. == "latest" or . == "alpine" or . == "stable")] | join(",")' "$MANIFEST")
  [[ -z "$FLOATING" ]] || fail "release candidate ${CAND_TAG} must not publish floating stable tags: ${FLOATING}"
fi

# 3. Checksums must cover every declared archive and install bundle and match.
CHECKSUMS_REL=$(jq -r '.checksums // "checksums.txt"' "$MANIFEST")
CHECKSUMS_FILE="$CANDIDATE_DIR/$CHECKSUMS_REL"
[[ -f "$CHECKSUMS_FILE" && -s "$CHECKSUMS_FILE" ]] || fail "missing or empty checksums file: $CHECKSUMS_FILE"

while IFS= read -r rel; do
  [[ -n "$rel" ]] || continue
  [[ -f "$CANDIDATE_DIR/$rel" ]] || fail "declared artifact is missing: $rel"
  awk -v f="$rel" '$2 == f || $2 == "*" f { found=1 } END { exit !found }' "$CHECKSUMS_FILE" \
    || fail "checksums file does not cover declared artifact: $rel"
done < <(jq -r '(.artifacts // [])[], (.bundles // [])[]' "$MANIFEST")

if ! (cd "$CANDIDATE_DIR" && sha256sum --strict --check "$CHECKSUMS_REL" >/dev/null 2>&1); then
  fail "checksum verification failed: $CHECKSUMS_REL does not match the candidate artifacts"
fi

# 4. Install bundles must deploy the exact verified image digest, never a
# floating tag such as :latest.
BUNDLE_COUNT=0
while IFS= read -r rel; do
  [[ -n "$rel" ]] || continue
  BUNDLE_COUNT=$((BUNDLE_COUNT + 1))
  IMAGES_IN_BUNDLE=$(awk '/^[[:space:]]*image:[[:space:]]*/ { sub(/^[[:space:]]*image:[[:space:]]*/, ""); gsub(/["\r]/, ""); print }' "$CANDIDATE_DIR/$rel")
  [[ -n "$IMAGES_IN_BUNDLE" ]] || fail "install bundle $rel contains no container images"
  while IFS= read -r img; do
    [[ -n "$img" ]] || continue
    if [[ ! "$img" =~ @sha256:[0-9a-f]{64}$ ]]; then
      fail "install bundle $rel uses unpinned image reference '${img}'; expected an immutable @sha256 digest"
    fi
    jq -e --arg img "$img" 'any(.images[]?; .ref == $img)' "$MANIFEST" >/dev/null \
      || fail "install bundle $rel references image '${img}' which is not verified in candidate.json"
  done <<<"$IMAGES_IN_BUNDLE"
done < <(jq -r '(.bundles // [])[]' "$MANIFEST")

# 5. Every image reference must be digest-pinned, with a well-formed SPDX SBOM
# and an in-toto/SLSA provenance statement whose subject is that exact digest.
IMAGE_COUNT=$(jq '.images | length' "$MANIFEST")
[[ "$IMAGE_COUNT" -gt 0 ]] || fail "candidate manifest declares no container images"

while IFS=$'\t' read -r ref sbom_rel prov_rel; do
  [[ "$ref" =~ @sha256:([0-9a-f]{64})$ ]] || fail "image reference '${ref}' must be pinned by @sha256 digest"
  digest="${BASH_REMATCH[1]}"
  [[ -n "$sbom_rel" && -f "$CANDIDATE_DIR/$sbom_rel" ]] || fail "missing SBOM '${sbom_rel}' for ${ref}"
  jq -e '.spdxVersion | startswith("SPDX-")' "$CANDIDATE_DIR/$sbom_rel" >/dev/null 2>&1 \
    || fail "SBOM ${sbom_rel} is not valid SPDX JSON"
  jq -e '(.packages | type == "array") and (.packages | length > 0)' "$CANDIDATE_DIR/$sbom_rel" >/dev/null 2>&1 \
    || fail "SBOM ${sbom_rel} contains no packages"

  [[ -n "$prov_rel" && -f "$CANDIDATE_DIR/$prov_rel" ]] || fail "missing provenance '${prov_rel}' for ${ref}"
  jq -e --arg d "$digest" '
    ((._type // "") | startswith("https://in-toto.io/Statement/"))
    and ((.predicateType // "") | contains("slsa.dev/provenance"))
    and any(.subject[]?; .digest.sha256 == $d)
  ' "$CANDIDATE_DIR/$prov_rel" >/dev/null 2>&1 \
    || fail "provenance ${prov_rel} is not a valid SLSA statement for image digest sha256:${digest}"

  # In local dry-run mode, the SBOM and provenance must themselves carry a
  # valid detached signature from the ephemeral trust root; unsigned JSON is
  # never accepted as evidence.
  if [[ -n "$COSIGN_KEY" ]]; then
    [[ -f "$CANDIDATE_DIR/${sbom_rel}.sig" ]] || fail "missing SBOM signature: ${sbom_rel}.sig"
    [[ -f "$CANDIDATE_DIR/${prov_rel}.sig" ]] || fail "missing provenance signature: ${prov_rel}.sig"
    cosign verify-blob --new-bundle-format=false --insecure-ignore-tlog \
      --key "$COSIGN_KEY" --signature "$CANDIDATE_DIR/${sbom_rel}.sig" "$CANDIDATE_DIR/$sbom_rel" >/dev/null 2>&1 \
      || fail "cosign signature verification failed for SBOM ${sbom_rel}"
    cosign verify-blob --new-bundle-format=false --insecure-ignore-tlog \
      --key "$COSIGN_KEY" --signature "$CANDIDATE_DIR/${prov_rel}.sig" "$CANDIDATE_DIR/$prov_rel" >/dev/null 2>&1 \
      || fail "cosign signature verification failed for provenance ${prov_rel}"
  fi
done < <(jq -r '.images[] | [.ref, (.sbom // ""), (.provenance // "")] | @tsv' "$MANIFEST")

# 6. Signature and authenticated attestation verification.
if [[ -n "$COSIGN_KEY" ]]; then
  [[ -f "$CHECKSUMS_FILE.sig" ]] || fail "missing checksum signature: ${CHECKSUMS_FILE}.sig"
  cosign verify-blob --new-bundle-format=false --insecure-ignore-tlog \
    --key "$COSIGN_KEY" --signature "${CHECKSUMS_FILE}.sig" "$CHECKSUMS_FILE" >/dev/null 2>&1 \
    || fail "cosign signature verification failed for ${CHECKSUMS_FILE}"
else
  while IFS= read -r ref; do
    cosign verify \
      --certificate-identity-regexp "$COSIGN_IDENTITY" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "$ref" >/dev/null 2>&1 \
      || fail "keyless cosign signature verification failed for ${ref}"
    cosign verify-attestation --type spdxjson \
      --certificate-identity-regexp "$COSIGN_IDENTITY" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "$ref" >/dev/null 2>&1 \
      || fail "authenticated SPDX SBOM attestation verification failed for ${ref}"
    cosign verify-attestation --type slsaprovenance1 \
      --certificate-identity-regexp "$COSIGN_IDENTITY" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "$ref" >/dev/null 2>&1 \
      || fail "authenticated SLSA provenance attestation verification failed for ${ref}"
  done < <(jq -r '.images[].ref' "$MANIFEST")

  [[ -f "${CHECKSUMS_FILE}.sigstore.json" ]] \
    || fail "published candidate must include ${CHECKSUMS_FILE}.sigstore.json"
  cosign verify-blob \
    --bundle "${CHECKSUMS_FILE}.sigstore.json" \
    --certificate-identity-regexp "$COSIGN_IDENTITY" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    "$CHECKSUMS_FILE" >/dev/null 2>&1 \
    || fail "keyless cosign signature verification failed for ${CHECKSUMS_FILE}"
fi

# 7. Optional consumer smoke test: install the verified bundle into a fresh
# Kind cluster and server-side dry-run apply the sample MigraineRelease (which
# exercises the conversion and validating webhooks against the live API).
if [[ "$KIND_SMOKE" == true ]]; then
  [[ "$BUNDLE_COUNT" -gt 0 ]] || fail "--kind-smoke requires at least one install bundle in candidate.json"
  command -v kind >/dev/null 2>&1 || fail "kind is required for --kind-smoke"
  command -v kubectl >/dev/null 2>&1 || fail "kubectl is required for --kind-smoke"
  repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
  "$repo_root/hack/smoke-kind-candidate.sh" "$CANDIDATE_DIR"
fi

printf 'OK: candidate %s (%s) verified: %d image(s), %d bundle(s)\n' "$CAND_TAG" "$EXPECTED_COMMIT" "$IMAGE_COUNT" "$BUNDLE_COUNT"

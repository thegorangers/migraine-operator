#!/usr/bin/env bash
set -euo pipefail
wf=$(realpath "$(dirname "$0")/../.github/workflows/release-verify.yml")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
step() {
  awk -v name="$1" 'index($0,"- name: " name) {found=1}
    found && /^        run: \|$/ {body=1;next}
    body && /^          / {print substr($0,11);next}
    body && NF {exit}' "$wf"
}
step 'Resolve and validate tag' > tags.sh
step 'Verify image signatures' > images.sh
step 'Verify release checksum' > assets.sh
for script in tags.sh images.sh assets.sh; do test -s "$script"; done
export GITHUB_OUTPUT="$tmp/output" GIT_TAG=v2.0.0-rc.1 IMAGE_TAG=2.0.0-rc.1 ISSUER=https://token.actions.githubusercontent.com
for bad in '' master $'v2.0.0\ninjected=yes' $'v2.0.0\r'; do
  : > output
  if HEAD_BRANCH="$bad" bash -e tags.sh >/dev/null || [[ -s output ]]; then echo 'Invalid tag accepted'; exit 1; fi
done
HEAD_BRANCH="$GIT_TAG" bash -e tags.sh
grep -Fxq "image_tag=$IMAGE_TAG" output
export op=$(printf 'a%.0s' {1..64}) ctl=$(printf 'b%.0s' {1..64})
export expected="https://github.com/thegorangers/migraine-operator/.github/workflows/release.yml@refs/tags/$GIT_TAG"
docker() {
  case "$4" in
    ghcr.io/thegorangers/migraine-operator:2.0.0-rc.1) hash=$op ;;
    ghcr.io/thegorangers/migrainectl:2.0.0-rc.1) hash=$ctl ;;
    *) exit 1 ;;
  esac
  printf '{"digest":"sha256:%s"}\n' "$hash"
}
gh() {
  [[ "$*" == "attestation verify oci://ghcr.io/thegorangers/"*"@sha256:"* && "$*" == *"--cert-identity $expected "* ]] || exit 1
  [[ ${FAIL_SLSA:-} != yes ]]
}
cosign() {
  [[ " $* " == *" --certificate-identity $expected "* ]] || exit 1
  [[ $1 != verify-blob ]] || return 0
  case "${!#}" in
    ghcr.io/thegorangers/migraine-operator@sha256:$op) hash=$op ;;
    ghcr.io/thegorangers/migrainectl@sha256:$ctl) hash=$ctl ;;
    *) exit 1 ;;
  esac
  echo "$1 $hash" >> calls
  [[ $1 != verify ]] || return 0
  [[ $1 == verify-attestation ]] || exit 1
  jq -nc --arg d "${BAD_HASH:-$hash}" '{payload:({predicateType:"https://spdx.dev/Document",subject:[{digest:{sha256:$d}}],predicate:{spdxVersion:"SPDX-2.3",packages:[{}]}}|tojson|@base64)}'
}
timeout() { shift; "$@"; }
export -f docker gh cosign timeout
for name in migrainectl operator; do echo '{"spdxVersion":"SPDX-2.3","packages":[{}]}' > "sbom-$name.spdx.json"; done
echo "image: ghcr.io/thegorangers/migraine-operator@sha256:$op" > install.yaml
archive="migrainectl_${IMAGE_TAG}_linux_amd64.tar.gz"
touch "$archive"
sha256sum install.yaml "$archive" > checksums.txt
bash -e images.sh
for hash in "$op" "$ctl"; do grep -Fxq "verify $hash" calls; grep -Fxq "verify-attestation $hash" calls; done
bash -e assets.sh
if BAD_HASH=bad bash -e images.sh >/dev/null 2>&1; then exit 1; fi
if FAIL_SLSA=yes bash -e images.sh >/dev/null 2>&1; then exit 1; fi
echo '{}' > sbom-migrainectl.spdx.json
if bash -e images.sh >/dev/null 2>&1; then exit 1; fi
echo "image: ghcr.io/thegorangers/migraine-operator@sha256:$ctl" > install.yaml
sha256sum install.yaml "$archive" > checksums.txt
if bash -e assets.sh >/dev/null 2>&1; then exit 1; fi
echo "image: ghcr.io/thegorangers/migraine-operator@sha256:$op" > install.yaml
sha256sum install.yaml > checksums.txt
if bash -e assets.sh >/dev/null 2>&1; then exit 1; fi
sha256sum "$archive" > checksums.txt
if bash -e assets.sh >/dev/null 2>&1; then exit 1; fi
echo 'PASS: post-release verifier fixtures'

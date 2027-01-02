#!/usr/bin/env bash
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]] || {
  echo 'Run via Published RC acceptance on a GitHub-hosted runner.' >&2
  exit 1
}
root=$PWD
work=$(mktemp -d "${RUNNER_TEMP:?}/published.XXXXXXXX")
export KUBECONFIG="$work/kubeconfig"
operator=ghcr.io/thegorangers/migraine-operator@sha256:4d455af976373c72aa667d68899b04b292f8200024a6c38735e78c6bfec05a34
ctl=ghcr.io/thegorangers/migrainectl@sha256:3375930a648f7a5d67b6caf2899abf1bd5ee11c7c519b017d9cf47736fae4e21
export MIGRAINE_IMG=ghcr.io/thegorangers/migraine@sha256:4ca34123310c5008ccf2bf1f113215406654d8a7f46767671ed4a4e8518840f2
op_tag=v2.0.0-rc.1
cli_tag=v2.0.0-rc.2
issuer=https://token.actions.githubusercontent.com

verify_release() (
  repo=$1 tag=$2 binary=$3
  identity="https://github.com/$repo/.github/workflows/release.yml@refs/tags/$tag"
  mkdir "$work/$binary"
  cd "$work/$binary"
  archive="${binary}_${tag#v}_linux_amd64.tar.gz"
  assets=("$archive")
  if [[ $binary == migrainectl ]]; then assets+=(install.yaml); fi
  gh release download "$tag" -R "$repo" -p checksums.txt -p checksums.txt.sigstore.json
  cosign verify-blob --bundle checksums.txt.sigstore.json --certificate-identity "$identity" \
    --certificate-oidc-issuer "$issuer" checksums.txt
  for asset in "${assets[@]}"; do
    gh release download "$tag" -R "$repo" -p "$asset"
    awk -v file="$asset" '$2 == file {print; n++} END {exit n != 1}' checksums.txt | sha256sum --strict --check -
  done
  for ref in "${@:4}"; do
    cosign verify --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" "$ref" >/dev/null
    echo "Verified $ref"
  done
)

verify_release thegorangers/migraine-operator "$op_tag" migrainectl "$operator" "$ctl"
verify_release thegorangers/migraine "$cli_tag" migraine "$MIGRAINE_IMG"
unset GH_TOKEN
tar -xzf "$work/migraine/migraine_${cli_tag#v}_linux_amd64.tar.gz" -C "$work/migraine" migraine
version=$("$work/migraine/migraine" version 2>&1)
echo "$version"
[[ $version == "Migraine ${cli_tag#v} (git: 5f16242"* ]]
bundle=$work/migrainectl/install.yaml
grep -Fq "$operator" "$bundle"
ns=migraine-operator-system
deploy=deployment/migraine-operator-controller-manager
start_cluster() {
  export KIND_CLUSTER="rc-${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}-$1"
  kind create cluster --name "$KIND_CLUSTER" --kubeconfig "$KUBECONFIG" --wait 120s
  [[ $(kubectl config current-context) == "kind-$KIND_CLUSTER" ]]
}
check_manager() {
  kubectl -n "$ns" rollout status "$deploy" --timeout=240s
  kubectl -n "$ns" get "$deploy" -o json | jq -e --arg img "$operator" \
    '[.spec.template.spec.containers[] | select(.name=="manager").image] == [$img]'
}

start_cluster cluster
trap 'kind delete cluster --name "$KIND_CLUSTER"' EXIT
kubectl apply -f "$bundle"
check_manager
crd=crd/migrainereleases.migraine.gorangers.dev
kubectl wait --for=jsonpath='{.spec.conversion.webhook.clientConfig.caBundle}' "$crd" --timeout=120s
kubectl -n "$ns" get secret migraine-operator-webhook-server-cert -o json | jq -e '(.data["tls.crt"] | length) > 0'
kubectl get "$crd" -o json | jq -e '
  [.spec.versions[] | select(.storage).name] == ["v1"] and
  ([.spec.versions[] | select(.served).name] | sort) == ["v1","v1alpha1","v1beta1"]'
go test -tags=e2e,published -count=1 -timeout=15m -run '^TestPublishedPair$' -v ./test/e2e | tee "$work/test.log"
grep -q '^--- PASS: TestPublishedPair ' "$work/test.log"
kind delete cluster --name "$KIND_CLUSTER"
trap - EXIT

# Render only the namespaced overlay from the released commit. The installer
# above is cluster-wide and would invalidate the negative RBAC assertions.
start_cluster scoped
trap 'kind delete cluster --name "$KIND_CLUSTER"' EXIT
kubectl create namespace demo
git -C "$root" fetch --no-tags --depth=1 origin "refs/tags/$op_tag"
[[ $(git rev-parse 'FETCH_HEAD^{commit}') == 04f7ab5c6ef640ce8c22b1b7f04f2161aa923357 ]]
mkdir "$work/released"
git archive 'FETCH_HEAD^{commit}' config Makefile go.mod | tar -xf - -C "$work/released"
make -C "$work/released" -o manifests deploy-namespaced WATCH_NAMESPACES=demo IMG="$operator"
check_manager
sa=$(kubectl -n "$ns" get "$deploy" -o jsonpath='{.spec.template.spec.serviceAccountName}')
test -n "$sa"
access() {
  local answer rc=0
  answer=$(kubectl auth can-i "$1" "$2" -n "$3" --as="system:serviceaccount:$ns:$sa") || rc=$?
  echo "$sa $1 $2 in $3: $answer"
  [[ $answer == "$4" && $rc == "$5" ]]
}
access create jobs demo yes 0
access create jobs default no 1
access get secrets demo no 1

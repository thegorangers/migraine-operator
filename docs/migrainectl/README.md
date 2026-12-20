# migrainectl

`migrainectl` is an out-of-band administrative CLI for clusters running
`migraine-operator`. It exists for the cluster-operations work that doesn't
fit inside the operator's reconcile loop — starting with rewriting Helm
release storage Secrets after a CRD API-group rename (such as the historical
`v1.3.0` `migraine.thegorangers.com` → `migraine.gorangers.dev` cutover; the
`v1alpha1` → `v1` version change in Operator `v2.0.0` is handled in-cluster by
the `/convert` webhook and does **not** require rewriting Helm Secrets). It
ships the `helm-storage` toolkit (`get` / `patch` / `fix-apiversion`), built
on `client-go` and tested against `fake.Clientset`.

## Installation

`migrainectl` is **released from the same tag as `migraine-operator`** (for
example Operator `v2.0.0-rc.1`); there are no separate `migrainectl/vX.Y.Z`
tags. Pick the tag matching your operator release.

Browse [GitHub Releases](https://github.com/thegorangers/migraine-operator/releases)
to find the operator version you're running, then download the archive and
verify it against the release's signed `checksums.txt` (the archive filename
omits the leading `v`, e.g. `migrainectl_2.0.0-rc.1_linux_amd64.tar.gz`):

```bash
# tarball (linux/{amd64,arm64}, darwin/{amd64,arm64}); <version> has no leading 'v'
curl -LO \
  https://github.com/thegorangers/migraine-operator/releases/download/v<version>/migrainectl_<version>_linux_amd64.tar.gz
gh release download v<version> --repo thegorangers/migraine-operator \
  --pattern 'checksums.txt' --pattern 'checksums.txt.sigstore.json'
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/thegorangers/migraine-operator/\.github/workflows/release\.yml@refs/tags/v.*$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --strict --ignore-missing --check checksums.txt
tar -xzf "migrainectl_<version>_linux_amd64.tar.gz"
```

For one-shot in-cluster use, verify the image signature first (see
[RELEASE.md](../../RELEASE.md)), then:

```bash
kubectl run --rm -it migrainectl \
  --image=ghcr.io/thegorangers/migrainectl:<version> \
  --restart=Never \
  -- helm-storage fix-apiversion --all-namespaces \
       --from migraine.thegorangers.com \
       --to   migraine.gorangers.dev \
       --dry-run
```

## RBAC

Minimum permissions for the user / ServiceAccount running `migrainectl`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: migrainectl-helm-storage
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get", "list", "update"]
    # update is required; patch is insufficient because Helm release Secrets
    # use immutable-by-default mode in some setups and we replace the whole
    # `release` data field.
```

`--all-namespaces` requires a cluster-scope binding (`ClusterRoleBinding`).
Single-release mode (`--release R -n NS`) can be narrowed to one namespace
with a `Role` + `RoleBinding`.

## Commands

### `helm-storage get`

Decode a Helm release storage Secret to inspect its manifest, info, or chart
metadata.

```bash
migrainectl helm-storage get wallet -n a service -o manifest
migrainectl helm-storage get wallet -n a service --revision 3 -o yaml
```

Flags: `-n/--namespace` (required), `-o/--output` (`json`|`yaml`|`manifest`,
default `json`), `--revision` (default: latest `deployed`).

### `helm-storage patch`

Apply arbitrary literal substitutions to the stored manifest. Use this for
one-off rewrites (annotation keys, label values) that don't fit the
`fix-apiversion` convenience wrapper.

```bash
migrainectl helm-storage patch wallet -n a service \
  --replace 'oldKey=newKey' \
  --replace 'team: old=team: new' \
  --dry-run
```

`--replace` is repeatable. Substitutions run in input order. Idempotent: no
match → no API write, exit 0.

### `helm-storage fix-apiversion`

Convenience wrapper for the CRD-group-rename case. Builds an `apiVersion:
<from>/` → `apiVersion: <to>/` replacement and applies both quoted and
unquoted YAML variants.

```bash
# single release
migrainectl helm-storage fix-apiversion --release wallet -n a service \
  --from migraine.thegorangers.com --to migraine.gorangers.dev --dry-run

# fleet-wide
migrainectl helm-storage fix-apiversion --all-namespaces \
  --from migraine.thegorangers.com --to migraine.gorangers.dev
```

Use `--label-selector` with `--all-namespaces` for mixed clusters.

## Warning: dry-run secret leak

`--dry-run` prints the manifest diff to stdout. Helm-rendered manifests can
embed `Secret` resources with base64 values. In mass-mode across CI/shared
terminals this leaks plaintext-of-base64 secrets to logs. Users with
sensitive charts should redirect dry-run output to a file with restricted
permissions:

```bash
umask 077
migrainectl helm-storage fix-apiversion --all-namespaces \
  --from old.example.com --to new.example.com --dry-run \
  > /tmp/rewrite-preview.diff
```

## Smoke recipe

Validate a release end-to-end against a real cluster:

1. `helm install foo my-chart -n smoke-test` with a template containing a CRD
   object of group `old.example.com/v1`.
2. Apply CRD `new.example.com/v1`; update the chart template to the new
   group.
3. `helm upgrade foo` → expected fail with
   `no matches for kind "..." in version "old.example.com/v1"`.
4. `migrainectl helm-storage fix-apiversion --release foo -n smoke-test \
   --from old.example.com --to new.example.com --dry-run` → inspect diff.
5. Re-run without `--dry-run`; repeat `helm upgrade foo` → success.
6. Re-run `fix-apiversion` → exit 0, logs `skip: already migrated`
   (idempotency).
7. If all 6 green → promote pre-release tag to stable.

## See also

- Operational procedure and safety checks:
  [docs/runbooks/crd-group-rename.md](../runbooks/crd-group-rename.md)
- Historical `v1.3.0` CRD group cutover recipe:
  [docs/migration-v1.0.md](../migration-v1.0.md)

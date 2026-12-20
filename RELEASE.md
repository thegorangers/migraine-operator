# Release process

1. All changes since last tag have CHANGELOG.md entries under `[Unreleased]`.
2. Run the local gates below on a clean checkout (`make test`, `make lint`,
   `make verify-docs`, `make scan-secrets`, `make test-release-verification`,
   `make release-dry-run`).
3. Move `[Unreleased]` → `[vX.Y.Z] - YYYY-MM-DD` in CHANGELOG.
4. Commit + push to `main` and wait for CI (tests, lint, secret scan, e2e).
5. Tag: `git tag -a vX.Y.Z -m "..." && git push origin vX.Y.Z`.
6. `release.yml` builds and keyless-signs both images (`migraine-operator` and
   `migrainectl`), attaches SPDX SBOM + SLSA provenance attestations, renders and
   publishes the digest-pinned `dist/install.yaml`, and publishes signed
   `checksums.txt` (covering `install.yaml` and the CLI archives) with a GitHub
   artifact attestation.

**No release on Friday.**

## Verifying a release

Every image published from v1.2.0 onward is signed via Sigstore keyless signing (GitHub Actions OIDC → Fulcio → Rekor). No public key to distribute — verification checks the OIDC identity of the workflow that produced it.

Verify the image signature:

```bash
cosign verify \
  --certificate-identity-regexp '^https://github.com/thegorangers/migraine-operator/\.github/workflows/release\.yml@refs/tags/v.*$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/thegorangers/migraine-operator:<tag>
```

Verify + inspect the SBOM attestation:

```bash
cosign verify-attestation \
  --type spdxjson \
  --certificate-identity-regexp '^https://github.com/thegorangers/migraine-operator/\.github/workflows/release\.yml@refs/tags/v.*$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/thegorangers/migraine-operator:<tag>
```

Verify the SLSA v1 build-provenance attestation the same way
(`--type slsaprovenance1`), and verify the `install.yaml` bundle before
applying it: download `install.yaml` and `checksums.txt*`, check the Sigstore
bundle (`checksums.txt.sigstore.json`) with `cosign verify-blob`, confirm
`install.yaml` matches `checksums.txt`, and inspect that its image reference
is pinned by the published `@sha256:` index digest. The complete copy-paste
consumer procedure is in
[`docs/release-verification.md`](docs/release-verification.md).

A non-zero exit from any of these commands means the artifact is **not** a
genuine release artifact — do not deploy it.

## Semver discipline

- **Patch** — bug fixes only. No CRD schema changes, no webhook behaviour changes.
- **Minor** — additive backward-compatible changes: new optional CRD fields, new conditions/reasons, new metrics. Existing MigraineRelease objects must continue to reconcile without operator-side intervention.
- **Major** — breaking changes (CRD storage version bump, removed fields, changed defaults). A conversion path from the previous major is required; the previous major's served versions must be retained for at least one minor.

## v1.6.0

### Upgrading from v1.5.x

Additive on the API — new optional CRD fields, new condition reasons, new
metrics — so existing MigraineRelease objects reconcile without intervention.
Two changes need a decision before you upgrade, and one needs one before you
roll back.

**Deleting a release now waits for its migration.** Releases carry the
finalizer `migraine.gorangers.dev/migration-protection`. While a migration is
in flight, `kubectl delete migrainerelease` is accepted but does not complete:
the object stays with `Ready=False`, reason `DeletionPending`, and the Job is
left running. This is the point of the change — the Job carries an
ownerReference, so the delete used to cascade into it and kill migraine
mid-apply. A wedged migration is released with
`kubectl annotate migrainerelease <name> migraine.gorangers.dev/force-delete=true`.

**Rolling back to v1.5.x leaves undeletable objects.** The finalizer is added
by this version and removed by this version. An older operator does not know
about it and will not take it off, and the force-delete annotation does nothing
there. If you downgrade with releases already reconciled by v1.6.0, strip the
finalizer by hand before or after:

```bash
kubectl patch migrainerelease <name> --type=json \
  -p '[{"op":"remove","path":"/metadata/finalizers"}]'
```

**The metrics endpoint moved from :8443 to :8080.** The manager has always
served plain HTTP there — it never enabled SecureServing — while the manifests
described HTTPS on :8443 with a Service port named `https`. Anything scraping
`https://…:8443` was already failing; anything scraping `http://…:8443` needs
its port updated, and a hand-written ServiceMonitor needs the port name changed
from `https` to `metrics`. `config/prometheus/monitor_tls_patch.yaml` and
`config/default/cert_metrics_manager_patch.yaml` are removed, both belonging to
the mode this operator does not run.

**Manager resources changed.** `limits.memory` 128Mi → 512Mi, the CPU limit is
removed, requests become 50m/128Mi. Measured rather than scaffolded: resident
memory passes 128Mi at 500 releases, so the old limit was an OOMKill at a
release count the operator is meant to hold. See [`docs/capacity.md`](docs/capacity.md).

### A note on the version number

The semver rules above put "changed defaults" under major. The defaults that
changed here — metrics port, manager resources — are deployment manifests, not
the API contract: no CRD version was added or dropped, no field removed, and
every existing object reconciles unchanged. That is why this is a minor. If
your read of the rule is stricter, the number is the thing to argue with, not
the content.

## v1.3.0

### Upgrading from v1.2.x

**Breaking:** v1.3.0 renames the CRD API group from
`migraine.thegorangers.com` to `migraine.gorangers.dev`. The two groups
are separate CRDs in Kubernetes; there is no conversion webhook across
groups. Existing `MigraineRelease` objects under the old group must be
deleted and recreated. See [`docs/migration-v1.0.md`](docs/migration-v1.0.md)
for the recipe.

## CRD compatibility

The operator owns the `migraine.gorangers.dev` CRD. Released versions:

| Version | Status | Notes |
| --- | --- | --- |
| `v1` | served (storage + conversion hub from v2.0.0) | All conversion goes through `/convert` on the v1 hub. |
| `v1beta1` | served (storage in v1.0–v1.6.x) | Kept for backward compatibility; round-trips through the v1 hub. |
| `v1alpha1` | served (pre-v1.0 storage) | Kept for backward compatibility; round-trips through the v1 hub. |

**Hard rule:** changing the CRD storage version (as `v2.0.0` — first proposed as candidate `v2.0.0-rc.1` — does from `v1beta1` to `v1`) and dropping a served version are major-version bumps. Removing `v1alpha1` or `v1beta1` is reserved for a future major (`v3.0.0` or later); both spokes remain served throughout the Operator `v2` line. Validating and defaulting admission rules apply identically to all three served versions (`v1`, `v1alpha1`, `v1beta1`) via version-bridging webhook handlers. Once the CRD storage version is `v1`, rolling back the controller to `v1.6.0` is unsupported — see [`docs/upgrade.md`](docs/upgrade.md#4-rolling-back-the-operator). The full pairing matrix is in [`docs/compatibility.md`](docs/compatibility.md).

## Webhook serving cert (operator-managed from v1.1)

The conversion + validating + defaulting webhooks **fail closed** by k8s spec. From v1.1 the operator pod itself generates and rotates the serving cert + CA bundle (embedded `open-policy-agent/cert-controller`). Releases must ship with:

- The pod's RBAC up-to-date with the embedded cert manager's needs (`secrets`, `mutatingwebhookconfigurations`, `validatingwebhookconfigurations`, `customresourcedefinitions` — all in `config/rbac/role.yaml`).
- An empty `webhook-server-cert` Secret in the bundle (operator populates on startup).

The release pipeline does **not** validate cluster-side webhook readiness. Verify manually against a development cluster before tagging a release that touches webhook code:

1. Apply the new kustomize bundle to a fresh kind cluster (no cert-manager needed).
2. Confirm `webhook-server-cert` Secret is populated within 30s of the pod becoming Ready and the CRD's `spec.conversion.webhook.clientConfig.caBundle` field is non-empty.
3. Read an existing object back through each served version (`--output-version=migraine.gorangers.dev/v1`, `.../v1beta1`, and `.../v1alpha1`) and confirm lossless round-tripping, plus defaulting and validation rejection on every version.
4. Force a reconcile and verify the operator handles all three served versions transparently.

If any of these fail — block the release.

## Release checklist (pre-tag)

- [ ] CI green on `main` (test + e2e + lint + Gitleaks secret scan)
- [ ] `make verify-docs`, `make scan-secrets`, and `make test-gitleaks` pass on the tagged tree
- [ ] CHANGELOG `[Unreleased]` section non-empty and accurate
- [ ] If webhook code changed → manual webhook smoke per section above
- [ ] If CRD schema changed → conversion round-trip and multi-version admission tests pass, CHANGELOG upgrade notes written
- [ ] If breaking change → major version bump + migration guide
- [ ] License headers (`hack/boilerplate.go.txt`, Apache-2.0) and OCI license labels still match the `LICENSE` file

## Release-candidate flow (for v1.0+)

For major or production-boundary releases, cut a `-rc.N` tag first (the
current proposal for the CRD `v1` storage release is **`v2.0.0-rc.1`**):

```bash
git tag -a v2.0.0-rc.1 -m "v2.0.0-rc.1"
git push origin v2.0.0-rc.1
```

Before tagging, run the local gates on a clean checkout:

```bash
make verify-docs                 # docs links, examples, make targets, CI secret-scan wiring
make scan-secrets                # full-history (--all) + current-tree Gitleaks scan (redacted)
make test-gitleaks               # negative secret-detection fixtures
make test-release-verification   # positive + negative candidate fixtures
make release-dry-run             # builds, signs (ephemeral key), and verifies locally; pushes nothing
```

On CI, the `verify-candidate` job enforces that the pushed tag matches the
exact commit, runs the dry-run, Gitleaks, govulncheck, and Trivy before any
registry or GitHub release write happens. On pull requests, `test.yml` also
applies the digest-pinned candidate bundle in an isolated Kind cluster
(`hack/smoke-kind-candidate.sh`); after publication, `release-verify.yml`
re-checks the pushed image signatures, SLSA/SPDX attestations, signed
`checksums.txt`, and the digest pin in the published `install.yaml`. Run the
rc bundle in a development cluster with a verified PostgreSQL backup. If
clean — tag `vX.Y.Z`. If not — patch, cut `vX.Y.Z-rc.2`, repeat. Release
candidates never move `:latest` and never downgrade the CRD storage version.

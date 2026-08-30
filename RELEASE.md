# Release process

1. All changes since last tag have CHANGELOG.md entries under `[Unreleased]`.
2. Move `[Unreleased]` → `[vX.Y.Z] - YYYY-MM-DD` in CHANGELOG.
3. Commit + push to `main`.
4. Tag: `git tag -a vX.Y.Z -m "..." && git push origin vX.Y.Z`.
5. `release.yml` auto-builds the operator image, publishes it to GHCR, **keyless-signs it with cosign**, and attaches a **signed SPDX SBOM attestation**.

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

A non-zero exit from either command means the image is **not** a genuine release artifact — do not deploy it.

## Semver discipline

- **Patch** — bug fixes only. No CRD schema changes, no webhook behaviour changes.
- **Minor** — additive backward-compatible changes: new optional CRD fields, new conditions/reasons, new metrics. Existing MigraineRelease objects must continue to reconcile without operator-side intervention.
- **Major** — breaking changes (CRD storage version bump, removed fields, changed defaults). A conversion path from the previous major is required; the previous major's served versions must be retained for at least one minor.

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
| `v1alpha1` | served | Pre-v1.0 storage version. v1.0+ keeps it served for backward compatibility. |
| `v1beta1` | served (storage from v1.0) | Hub version. All conversion goes through it. |

**Hard rule:** dropping a served version is a major-version bump. Removing `v1alpha1` is reserved for `v2.0`.

## Webhook serving cert (operator-managed from v1.1)

The conversion + validating + defaulting webhooks **fail closed** by k8s spec. From v1.1 the operator pod itself generates and rotates the serving cert + CA bundle (embedded `open-policy-agent/cert-controller`). Releases must ship with:

- The pod's RBAC up-to-date with the embedded cert manager's needs (`secrets`, `mutatingwebhookconfigurations`, `validatingwebhookconfigurations`, `customresourcedefinitions` — all in `config/rbac/role.yaml`).
- An empty `webhook-server-cert` Secret in the bundle (operator populates on startup).

The release pipeline does **not** validate cluster-side webhook readiness. Verify manually against a development cluster before tagging a release that touches webhook code:

1. Apply the new kustomize bundle to a fresh kind cluster (no cert-manager needed).
2. Confirm `webhook-server-cert` Secret is populated within 30s of the pod becoming Ready and the CRD's `spec.conversion.webhook.clientConfig.caBundle` field is non-empty.
3. `kubectl get migrainerelease/<existing-object> -o yaml --output-version=migraine.gorangers.dev/v1beta1` returns a well-formed object.
4. Force a reconcile and verify the operator handles both served versions transparently.

If any of these fail — block the release.

## Release checklist (pre-tag)

- [ ] CI green on `main` (test + e2e + lint)
- [ ] CHANGELOG `[Unreleased]` section non-empty and accurate
- [ ] If webhook code changed → manual webhook smoke per section above
- [ ] If CRD schema changed → conversion round-trip test pass, CHANGELOG upgrade notes written
- [ ] If breaking change → major version bump + migration guide

## Release-candidate flow (for v1.0+)

For major releases, cut an `rcN` tag first:

```bash
git tag -a v1.0.0-rc1 -m "v1.0.0-rc1"
git push origin v1.0.0-rc1
```

Run the smoke test against the rc image in a development cluster. If clean — tag `v1.0.0`. If not — patch, cut `rc2`, repeat.

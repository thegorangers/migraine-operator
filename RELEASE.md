# Release process

1. All changes since last tag have CHANGELOG.md entries under `[Unreleased]`.
2. Move `[Unreleased]` → `[vX.Y.Z] - YYYY-MM-DD` in CHANGELOG.
3. Commit + push to `main`.
4. Tag: `git tag -a vX.Y.Z -m "..." && git push origin vX.Y.Z`.
5. `release.yml` auto-builds the operator image and publishes it to GHCR.

**No release on Friday.**

## Semver discipline

- **Patch** — bug fixes only. No CRD schema changes, no webhook behaviour changes.
- **Minor** — additive backward-compatible changes: new optional CRD fields, new conditions/reasons, new metrics. Existing MigraineRelease objects must continue to reconcile without operator-side intervention.
- **Major** — breaking changes (CRD storage version bump, removed fields, changed defaults). A conversion path from the previous major is required; the previous major's served versions must be retained for at least one minor.

## CRD compatibility

The operator owns the `migraine.thegorangers.com` CRD. Released versions:

| Version | Status | Notes |
| --- | --- | --- |
| `v1alpha1` | served | Pre-v1.0 storage version. v1.0+ keeps it served for backward compatibility. |
| `v1beta1` | served (storage from v1.0) | Hub version. All conversion goes through it. |

**Hard rule:** dropping a served version is a major-version bump. Removing `v1alpha1` is reserved for `v2.0`.

## Webhook + cert-manager requirement (from v1.0)

The conversion + validating + defaulting webhooks **fail closed** by k8s spec. Releases must ship with:

- A working cert-manager `Issuer` + `Certificate` (or operator-side webhook cert lifecycle).
- CA injection annotations resolved BEFORE the CRD with the conversion stanza lands in the cluster.

The release pipeline does **not** validate cluster-side webhook readiness. Verify manually against the example dev cluster before tagging a release that touches webhook code:

1. Apply the new kustomize bundle to a fresh kind cluster with cert-manager.
2. Confirm `webhook-server-cert` Secret is provisioned within 30s.
3. `kubectl get migrainerelease/<existing-object> -o yaml --output-version=migraine.thegorangers.com/v1beta1` returns a well-formed object.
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

Run the example dev smoke against the rc image. If clean — tag `v1.0.0`. If not — patch, cut `rc2`, repeat.

# Compatibility and versioning policy

This page defines the supported combinations of `migraine-operator`, the
`migraine` CLI, the `MigraineRelease` CRD, Kubernetes, and PostgreSQL for the
v1 production line (`v1.7.0`, candidate `v1.7.0-rc.1`).

## Release and upgrade matrix

| Component | Supported versions | Notes |
| --- | --- | --- |
| Operator | `v1.7.0` (RC `v1.7.0-rc.1`); upgrade from `v1.6.0` verified | Previous line `v1.6.0` is the upgrade baseline. Downgrading a CRD whose storage version is already `v1` back to `v1.6.0` is **not supported** (see [upgrade.md](upgrade.md#4-rolling-back-the-operator)). |
| CRD API group `migraine.gorangers.dev` | `v1` (storage + conversion hub), `v1beta1` (served), `v1alpha1` (served) | All three round-trip through `/convert` without losing spec or status fields. New manifests must use `v1`. Removing a served version is reserved for a future major (`v2.0`). |
| `migraine` CLI image (`spec.migraineImage`) | `v1.4.0` line (RC `v1.4.0-rc.1`) recommended; `>= v1.3.0` for basic apply | Strict `h2` catalogue verification and the durable `migraine repair` journal require CLI `>= v1.4.0`. The field defaults to the floating `ghcr.io/thegorangers/migraine:alpine`; **pin an explicit released tag or `@sha256:` digest in production**. |
| CLI tracking schema | `migraine_revisions` + `migraine_repair_operations` | Created automatically by CLI `>= v1.4.0` on first run. Additive: existing `migraine_revisions` rows from `v1.3.x` / `v1.4.0-rc.1` are preserved. Never edit the tracking tables by hand. |
| Kubernetes | `1.27+` (verified on `1.34.0` in Kind) | Conversion + validating webhooks fail closed (`failurePolicy: Fail`). The operator embeds its own certificate controller; `cert-manager` is not required. |
| PostgreSQL | `14+` (verified on `16-alpine`) | Uses PostgreSQL advisory locks for single-writer serialization. Take a tested backup / PITR before applying or rolling back migrations — migraine does not replace backups. |
| Go toolchain (building from source) | Go `1.26+` (`toolchain go1.26.12` in `go.mod`) | Older Go toolchains are not supported for building the v1 release. |

## Semver policy

- **Patch (`v1.7.x`)** — bug fixes only; no CRD schema changes or webhook
  behavior changes.
- **Minor (`v1.x.0`)** — additive, backward-compatible changes: new optional
  CRD fields, condition reasons, or metrics. Existing `MigraineRelease`
  objects reconcile without intervention.
- **Major (`v2.0.0`)** — breaking API changes, removing a served CRD version,
  or changing CRD storage semantics. A tested conversion/migration path from
  the previous major is required.

Release-candidate tags (`vX.Y.Z-rc.N`) are prereleases: they never move the
floating `:latest` image tag and never mark the GitHub release as `latest`.
Each release candidate must pass the clean-room acceptance checks described in
[RELEASE.md](../RELEASE.md).

## Support windows

- **Operator releases:** the latest minor line receives security fixes. The
  immediately preceding minor line receives critical/high security fixes for
  **30 days** after a new minor release ships. Older minors are unsupported;
  see [SECURITY.md](../SECURITY.md).
- **Served CRD versions:** `v1alpha1` and `v1beta1` remain served for the
  entire Operator `v1` line. Deprecated CRD versions are announced at least one
  minor release before removal in a future major.
- **CLI / Operator pairing:** when a new CLI minor changes catalogue or
  tracking behavior, the Operator supports the new CLI minor from the Operator
  release that lists it here. Always upgrade the Operator first, then update
  `spec.migraineImage`.

## Backup and disaster-recovery boundary

Migraine serializes concurrent applies and blocks unsafe retries after a
partial non-transactional migration, but it **cannot** recover from a mistaken
`DROP`/`DELETE`, a bad rollback SQL script, or database corruption. Before any
production migration or rollback:

1. Confirm a recent, restorable PostgreSQL backup or PITR base backup.
2. Run `migraine lint` and `migraine diff` in CI against a staging copy.
3. For rollback, confirm that every revision in the rollback set has a
   non-empty, reviewed `.down.sql` in the archive or database snapshot.

Recovery procedures for partial applies, failed Jobs, and webhook outages are
in [troubleshooting.md](troubleshooting.md) and
[guarantees.md](guarantees.md).

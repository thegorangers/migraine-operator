# Migraine Operator

[Русская версия](README.ru.md)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="static/images/migraine-operator-dark.svg">
  <img src="static/images/migraine-operator.svg" alt="Migraine Operator" width="480">
</picture>

Migraine Operator runs PostgreSQL migrations as Kubernetes Jobs using the [Migraine CLI](https://github.com/thegorangers/migraine). It records each attempt in `MigraineRelease` so Flux and Argo CD can check whether a deployment is ready.

## How it works

1. Define a `MigraineRelease` resource with `tagFrom`, `migrationTagFrom`, and (recommended) `deployIdFrom` pointing to a ConfigMap
2. CI updates the ConfigMap with the image tag, the target migration tag (for example, from `migrations/VERSION`), and a per-deploy nonce (e.g. `${CI_PIPELINE_ID}-${CI_JOB_ID}`)
3. Operator detects ConfigMap change, creates a Job: `migraine apply --tag <migrationTag>`. Job name hash includes `deployId` so CI retries produce unique Jobs (see [Rollback-retry safety](#rollback-retry-safety))
4. CLI applies forward migrations (up) or rollback (down) based on the tag vs DB state
5. Status conditions report success/failure — Flux kstatus and ArgoCD health checks react accordingly

### Forward deploy
CI sets `migrationTag=v0.0.2` → operator creates Job → CLI applies new `.up.sql`, stores `.down.sql` in DB

### Rollback
CI sets `migrationTag=v0.0.1` → operator detects change → CLI reads `down_sql` from DB → executes rollback → soft-deletes revisions

### Rollback-retry safety

When rollback is performed by **re-running** an older CI pipeline (same commit/tag as the previous baseline deploy), the Job name is derived from `sha256(tag | migrationTag | migrationsHash | deployId | migraineImage | sourceIdentity)`. Without `deployId`, the retry would compute the same hash as the baseline completed Job and the operator would adopt it instead of re-running migraine — leaving the DB forward of the desired state. Wiring `deployIdFrom` to a per-job nonce (new `CI_JOB_ID` on every retry) forces a fresh Job and lets migraine execute the `down_sql` rollback.

`deployIdFrom` is optional for backward compatibility: when unset, the operator hashes without a nonce. Once configured, a ConfigMap read error or a missing/empty key **fails closed** (the release enters `Failed`/`ConfigMapNotFound`, preserves the active or failed `status.attempt`, and never creates a Job without the nonce).

## Production guarantees and operations

- [Production guarantees and failure semantics](docs/guarantees.md) — the release state machine, last-success fields vs `status.attempt`, mid-run desired changes, Job adoption rules, strict CLI integrity and `migraine repair` recovery, and deletion/force-delete safety.
- [Production installation and operations](docs/production.md) — cluster-wide vs least-privilege namespaced RBAC, restricted Pod Security, HA certificate rotation without restarts, and metrics/alerts.
- [Upgrade guide](docs/upgrade.md) — upgrading from `v1.6.0` with active and failed releases, and migrating manifests to CRD `v1`.
- [Compatibility and versioning policy](docs/compatibility.md) — supported CLI ↔ Operator ↔ CRD ↔ Kubernetes/PostgreSQL combinations and support windows.
- [Troubleshooting runbook](docs/troubleshooting.md) — Ready-condition reasons, archive validation errors, stuck/failed Jobs, and recovery steps.

> **Backup warning:** always verify a restorable PostgreSQL backup (or PITR
> base backup) before running production forward or rollback migrations.
> Migraine serializes applies and blocks unsafe retries, but it does not
> replace database backups.

## Quick start

### Prerequisites

- Kubernetes 1.27+
- `kubectl` and `make` (plus `kind` for a local test cluster)

From v1.1 the operator manages its own webhook serving cert + CA bundle injection internally (via embedded `open-policy-agent/cert-controller`). No `cert-manager` dependency.

### Install CRDs

    kubectl apply -k config/crd

### Deploy operator

For a published release (candidate: `v2.0.0-rc.1`), download the digest-pinned
`install.yaml` and `checksums.txt*` from the GitHub Release, verify the signed
checksums and image attestations **before** applying (step-by-step commands in
[docs/release-verification.md](docs/release-verification.md) and
[RELEASE.md](RELEASE.md)), then:

    kubectl apply -f install.yaml

To build and deploy a checkout into a local Kind cluster (note that
`make deploy IMG=...` mutates `config/manager/kustomization.yaml` and pulls
whatever the registry serves for that tag unless the image is loaded into
Kind first):

```bash
IMG=example.com/migraine-operator:dev
make docker-build IMG=$IMG
kind load docker-image $IMG
make deploy IMG=$IMG
kubectl -n migraine-operator-system rollout status deploy/migraine-operator-controller-manager
```

### Package migrations for a ConfigMap source

`spec.source.configMapRef` reads a key named `migrations.tar.b64`: an
**uncompressed** base64-encoded tar with `changelog.yml` at the archive root
(gzip-compressed `tar -czf` archives are rejected by validation):

```bash
tar -cf - -C migrations . | base64 -w0   # macOS: tar -cf - -C migrations . | base64
kubectl -n <namespace> create configmap my-service-migrations \
  --from-literal=migrations.tar.b64="<output>"
```

A ConfigMap is capped at 1 MiB; for large catalogues use `spec.source.image`
+ `spec.source.path` instead. Pin `spec.migraineImage` to a released CLI tag
(see [docs/compatibility.md](docs/compatibility.md)) rather than the default
floating `:alpine` tag.

### Pin a migration catalogue by digest

For an image containing the migration files, set `source.image` to a repository
or to `repository@sha256:<64 lowercase hex digits>`. For example, the following
spec fragment uses a placeholder digest; replace it with the published manifest digest:

```yaml
spec:
  tag: release-42
  source:
    image: registry.example.com:5000/team/catalogue@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    path: /migrations
  dsn:
    secretRef: {name: app-db, key: dsn}
```

The copy init container uses the pinned reference verbatim. With a bare repository
it still pulls `repository:<resolved tag>`. Either `tag` or `tagFrom` is required
in both modes for release identity. Do not combine an image tag and a digest.
The catalogue image must contain `cp` and readable files. This is a runnable
container image, not a generic OCI archive. `migraineImage` selects the CLI
separately; `migrationTagFrom` selects the target migration version.

## CRD versions

The operator serves three CRD versions under `migraine.gorangers.dev`:

- `v1` — **storage version and conversion hub** since Operator `v2.0.0` (candidate `v2.0.0-rc.1`). Use it for all new manifests.
- `v1beta1` — storage hub prior to `v1`; still served for backward compatibility.
- `v1alpha1` — original served version; still served for backward compatibility.

All three versions round-trip through the `/convert` webhook without losing
spec or status fields (including explicit zero values and `status.attempt`),
and the validating/defaulting webhooks enforce the same rules on **all three
served versions** (`failurePolicy: Fail`).
Existing `v1alpha1` and `v1beta1` resources keep working across the upgrade
from `v1.6.0`; removing a served version is reserved for a future major release.

### Create a MigraineRelease

    kubectl apply -f config/samples/migraine_v1_migrainerelease.yaml

For a GitOps-style release driven by ConfigMap keys (`tagFrom`,
`migrationTagFrom`, `deployIdFrom`, and `source.configMapRef`), see
`config/samples/migraine_v1_gitops_migrainerelease.yaml`.

### Check status

    kubectl get migrainereleases

## GitOps integration

### Flux CD

Works out of the box. Flux kstatus natively reads `status.conditions` — no extra configuration needed.

### ArgoCD

ArgoCD 2.6+ automatically reads standard `status.conditions` (`metav1.Condition`). No custom health check needed.

## Production deployment

### Default (single replica, zero-downtime upgrades)

`kubectl apply -k config/default` deploys migraine-operator with `replicas: 1`
and a `RollingUpdate` strategy (`maxSurge: 1, maxUnavailable: 0`). On chart
upgrade, the new pod must pass readiness (which now includes the webhook
server's `StartedChecker`) before the old pod terminates — the webhook
Service endpoint set covers both pods during the overlap, so admission
traffic is never refused. Single-replica installs survive most operational
needs.

The single-replica gap: node drains (cluster autoscaler, k8s patch upgrades)
reschedule the pod to another node with ~30-60s of webhook unavailability.
Most MigraineRelease workflows tolerate this — Helm Jobs retry on transient
admission failures.

### Opt-in HA (multi-replica + PodDisruptionBudget + anti-affinity)

The `high-availability` kustomize Component layers onto the base manifests.
It is meant to be added *at the same level* as the resources it modifies —
i.e. inside your own overlay that owns `namePrefix` and `namespace`. Example:

```yaml
# my-overlay/kustomization.yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization

namespace: migraine-operator-system
namePrefix: migraine-operator-

resources:
  - https://github.com/thegorangers/migraine-operator/config/crd?ref=v2.0.0-rc.1
  - https://github.com/thegorangers/migraine-operator/config/rbac?ref=v2.0.0-rc.1
  - https://github.com/thegorangers/migraine-operator/config/manager?ref=v2.0.0-rc.1
  - https://github.com/thegorangers/migraine-operator/config/webhook?ref=v2.0.0-rc.1

components:
  - https://github.com/thegorangers/migraine-operator/config/components/high-availability?ref=v2.0.0-rc.1
```

(Replace `v2.0.0-rc.1` with the verified stable tag or commit SHA when
upgrading to a later release.)

Effect: `replicas: 2`, `PodDisruptionBudget` with `minAvailable: 1`, soft
`podAntiAffinity` (hostname topology, preferred), all rendered under your
overlay's `namePrefix`. Webhook Service balances across both pods; leader
election keeps one active reconciler. `kubectl drain` of either node
succeeds (PDB allows 1 of 2 to evict).

> **Note on overlay structure:** simply composing
> `resources: [.../config/default]` + `components: [...high-availability]`
> at one level produces a PDB without the inner namespace's `namePrefix`
> (because Kustomize transformers run only on the layer that declared them).
> The selector matches regardless — PodDisruptionBudget selectors are
> label-based — but the resource name is cosmetically inconsistent.
> Prefer the overlay pattern shown above where your overlay owns
> `namePrefix`/`namespace` and lists `config/crd`, `config/rbac`,
> `config/manager`, `config/webhook` directly.

**When to enable HA:**
- Frequent node rotations (autoscaler-managed pools, k8s patch cadence ≥ weekly)
- Frequent operator deployments where a 30-60s admission gap would block them
- SLO that requires admission availability ≥ 99.95%

**When NOT to enable:**
- Dev/staging clusters
- Single-node clusters (the soft anti-affinity still allows both replicas to
  schedule, but PDB `minAvailable=1` will block `kubectl drain` of the only node)
- Resource-constrained environments — multi-replica doubles CPU/RAM cost for
  failover only (it is NOT horizontal scaling — see below)

### Leader election rationale

Multi-replica is **failover, not horizontal scaling**. Exactly one replica is
the active reconciler at any time (via a `coordination.k8s.io/v1` Lease named
`migraine-operator.gorangers.dev`). The others stand by and take over within
~15-30s if the leader becomes unresponsive.

- **HPA is not supported** — the lease has a hard ceiling of one active worker.
  Extra HPA replicas only increase resource cost and lease-renewal contention.
- **Webhook serves on all replicas** — admission requests need <10s response
  time; gating webhooks behind leader election would block admissions during
  failover. controller-runtime intentionally does NOT leader-gate webhook
  servers. (Regression test: `internal/controller/webhook_ha_test.go`.)
- **cert-controller IS leader-gated** — only the leader rotates the webhook
  serving cert in the Secret. Every replica (leader and non-leader) runs
  `webhookcert.Syncer` every 5s: it transactionally updates the `emptyDir`
  cert files and atomically swaps the keypair served by the webhook server's
  `GetCertificate`, without a pod restart.

### Troubleshooting

**Stale lease after an ungraceful crash.** If the operator was force-killed
and no replica is taking over, the lease may be held by a dead identity for
the full lease duration (~30s). To force re-election:

```bash
kubectl -n migraine-operator-system delete lease migraine-operator.gorangers.dev
```

Wait 30s before manually deleting; controller-runtime usually recovers on its own.

**Webhook 503 on non-leader after cert rotation.** Rare but possible:
`webhookcert.Syncer` polls the Secret every 5s, so a non-leader can serve the
previous cert briefly after rotation. If admission against one specific
replica keeps failing, check that the pod can read the webhook cert Secret,
or delete that pod to force a clean bootstrap:

```bash
kubectl -n migraine-operator-system delete pod <pod-name>
```

**Split-brain (two leaders).** Impossible while the lease coordinator
(kube-apiserver + etcd) is reachable. If you observe two pods claiming
leadership, etcd has lost quorum — escalate to cluster admin, not to migraine.

## CRD Reference

### Spec fields

| Field | Description |
|-------|-------------|
| `tagFrom` | ConfigMap key with image tag (set by CI) |
| `migrationTagFrom` | ConfigMap key with migration changelog version (for `--tag`). Enables rollback |
| `deployIdFrom` | ConfigMap key with per-deploy nonce (e.g. `${CI_PIPELINE_ID}-${CI_JOB_ID}`). Mixed into Job name hash so CI retries produce fresh Jobs. Optional; when set, a missing ConfigMap or empty/missing key fails closed without creating a Job |
| `source.configMapRef` | ConfigMap with migration files (tar+base64, uploaded by CI) |
| `source.image` + `source.path` | Alternative: copy migrations from app image. Resolved image + path form `status.attempt.sourceIdentity` and the Job hash, so changing either with the same tag starts a new Job |
| `dsn.secretRef` | Secret with database connection string |
| `migraineImage` | migraine CLI image (default: `ghcr.io/thegorangers/migraine:alpine`; pin a released CLI tag in production) |
| `imagePullSecrets` | Registry credentials |

### Status fields

| Field | Description |
|-------|-------------|
| `phase` | New releases go straight to `Running` once inputs resolve, then `Applied` / `Failed` (`Pending`/`MigrationQueued` only when a finished run leaves newer desired inputs waiting). `tagFrom`/`migrationTagFrom` errors set `Failed`; `source.configMapRef` read errors leave the phase unchanged; unschedulable pods stay `Running` |
| `currentTag` | Image tag of the last **successful** run (unchanged on failure) |
| `currentMigrationTag` | Migration tag of the last **successful** run |
| `migrationsHash` | SHA-256 of the last **successful** migrations ConfigMap; selects the rollback archive |
| `attempt` | Immutable snapshot (`tag`, `migrationTag`, `migrationsHash`, `deployId`, `migraineImage`, `sourceIdentity`, `jobName`, `jobUID`) of the active or last observed Job — including failed runs |
| `jobName` / `observedJobUID` | Name and UID of the current/last migration Job (mirror `attempt`) |
| `archiveError` | Non-empty when archiving the migration catalogue failed; the migration itself still proceeds |
| `conditions[Ready]` | Standard K8s condition (`reason`, `message`, `observedGeneration`) for Flux/ArgoCD health and `kubectl get` |

If desired inputs change while a Job is `Running`, the active Job is not
interrupted and its outcome is attributed to `status.attempt` (the old inputs).
On success the release then moves to `Pending` with reason `MigrationQueued`
and launches the new desired state on the next reconcile. See
[docs/guarantees.md](docs/guarantees.md) for the full reconciliation contract.

## Troubleshooting

### MigrationTagEmpty

Phase=Failed, reason `MigrationTagEmpty`: `migrationTagFrom` is configured but the ConfigMap key is missing or empty.

**Fix:** Check the ConfigMap name and key in `migrationTagFrom`. Have CI write a non-empty target tag to that key, then redeploy.

### Stuck in Pending

A sustained `Pending` phase with `Ready=False, Reason=MigrationQueued` means a
previous migration Job finished while the desired tag, migration tag, deploy ID,
or catalogue had already changed, and the follow-up Job has not been created
yet. Missing `tagFrom`/`migrationTagFrom` ConfigMaps (`ConfigMapNotFound`) and
empty migration tags (`MigrationTagEmpty`) set `Failed`, not `Pending`;
unschedulable pods stay `Running` with `SchedulingStalled`. A missing or invalid
`source.configMapRef` leaves the phase unchanged (so a queued release stays
`Pending`/`MigrationQueued`) and logs a reconcile error.

**Fix:** Check `kubectl describe migrainerelease <name>` and the operator logs.
If the phase does not advance within a reconcile cycle (~10s), inspect the
operator pod and verify the referenced `source.configMapRef` ConfigMap exists
and contains a valid `migrations.tar.b64` archive.

### Migration Job failed

Check the Job logs:
```bash
kubectl logs -n <namespace> job/<jobname> --all-containers
```

Common causes: SQL errors in migration files, database connection issues, permission errors.

## Development

### Prerequisites

- Go 1.27+ (see `go.mod`)
- kubebuilder v4.13+
- Access to a K8s cluster

### Build and test

    make manifests generate
    make test          # unit + envtest, kustomize render checks, docs gate, Gitleaks fixtures
    make lint          # golangci-lint
    make verify-docs   # Markdown links, make targets, YAML examples, CI scan wiring
    make scan-secrets  # full-history (--all) + current-tree Gitleaks scan (redacted)
    make test-gitleaks # prove Gitleaks detects history/tree leaks and redacts reports

### Run locally

    make install   # Install CRDs
    make run       # Run controller outside cluster

## Logo

[Operator Frame artwork and usage guidelines](docs/brand.md)

## License

Licensed under the Apache License, Version 2.0 (see [LICENSE](LICENSE)).
Released container images carry signed SPDX SBOMs (`sbom-operator.spdx.json`,
`sbom-migrainectl.spdx.json`) recording the exact third-party dependency
versions and licenses; see [CONTRIBUTING.md](CONTRIBUTING.md#license-and-third-party-notices).

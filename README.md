# migraine-operator

K8s operator for atomic, GitOps-native database migrations. Runs [migraine](https://github.com/thegorangers/migraine) CLI via Jobs, tracks migration status in CRD, and integrates with Flux/ArgoCD health checks.

## How it works

1. Define a `MigraineRelease` resource with `tagFrom`, `migrationTagFrom`, and (recommended) `deployIdFrom` pointing to a ConfigMap
2. CI deploy job updates the ConfigMap with the new image tag, migration tag (from `changelog.yml`), and a per-deploy nonce (e.g. `${CI_PIPELINE_ID}-${CI_JOB_ID}`)
3. Operator detects ConfigMap change, creates a Job: `migraine apply --tag <migrationTag>`. Job name hash includes `deployId` so CI retries produce unique Jobs (see [Rollback-retry safety](#rollback-retry-safety))
4. CLI applies forward migrations (up) or rollback (down) based on the tag vs DB state
5. Status conditions report success/failure — Flux kstatus and ArgoCD health checks react accordingly

### Forward deploy
CI sets `migrationTag=v0.0.2` → operator creates Job → CLI applies new `.up.sql`, stores `.down.sql` in DB

### Rollback
CI sets `migrationTag=v0.0.1` → operator detects change → CLI reads `down_sql` from DB → executes rollback → soft-deletes revisions

### Rollback-retry safety

When rollback is performed by **re-running** an older CI pipeline (same commit/tag as the previous baseline deploy), the Job name is derived from `sha256(tag | migrationTag | migrationsHash | deployId)`. Without `deployId`, the retry would compute the same hash as the baseline completed Job and the operator would adopt it instead of re-running migraine — leaving the DB forward of the desired state. Wiring `deployIdFrom` to a per-job nonce (new `CI_JOB_ID` on every retry) forces a fresh Job and lets migraine execute the `down_sql` rollback.

`deployIdFrom` is optional for backward compatibility: if unset or the ConfigMap key is missing, the operator falls back to the pre-v0.8.4 behavior.

## Quick start

### Prerequisites

- Kubernetes 1.27+

That's it. From v1.1 the operator manages its own webhook serving cert + CA bundle injection internally (via embedded `open-policy-agent/cert-controller`). No `cert-manager` dependency.

### Install CRDs

    kubectl apply -k config/crd

### Deploy operator

    make deploy IMG=ghcr.io/thegorangers/migraine-operator:latest

## CRD versions

The operator currently serves two CRD versions:

- `migraine.gorangers.dev/v1beta1` — storage version since v1.0. Spec is identical to v1alpha1 today; future additive fields will land here first.
- `migraine.gorangers.dev/v1alpha1` — still served for back-compat. Reads transparently round-trip through the conversion webhook.

Pin to `v1beta1` in new manifests. Existing v1alpha1 resources keep working without modification.

### Create a MigraineRelease

    kubectl apply -f config/samples/migraine_v1alpha1_migrainerelease.yaml

### Check status

    kubectl get migrainereleases

## GitOps integration

### Flux CD

Works out of the box. Flux kstatus natively reads `status.conditions` — no extra configuration needed.

### ArgoCD

ArgoCD 2.6+ automatically reads standard `status.conditions` (`metav1.Condition`). No custom health check needed.

## High availability

The operator supports leader election via the `--leader-elect` flag (enabled by default in the bundled deployment manifest). With leader election on, multiple replicas can run safely — exactly one becomes active leader and reconciles; the rest stand by and take over within the lease deadline (~15s) if the leader's pod dies.

The default install ships with `replicas: 1` for minimal footprint. To enable hot-standby HA, bump the manager Deployment to `replicas: 2`:

    kubectl -n migraine-operator-system scale deployment/migraine-operator-controller-manager --replicas=2

Lease object: `Lease/migraine-operator.gorangers.dev` in the namespace the operator runs in.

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
  - https://github.com/thegorangers/migraine-operator/config/crd?ref=v1.4.0
  - https://github.com/thegorangers/migraine-operator/config/rbac?ref=v1.4.0
  - https://github.com/thegorangers/migraine-operator/config/manager?ref=v1.4.0
  - https://github.com/thegorangers/migraine-operator/config/webhook?ref=v1.4.0

components:
  - https://github.com/thegorangers/migraine-operator/config/components/high-availability?ref=v1.4.0
```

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
- **cert-controller IS leader-gated** — only the leader provisions and rotates
  the webhook serving cert. Non-leaders pick up rotated certs via the projected
  Secret mount + `fsnotify` (kubelet refresh ~60s default).

### Troubleshooting

**Stale lease after an ungraceful crash.** If the operator was force-killed
and no replica is taking over, the lease may be held by a dead identity for
the full lease duration (~30s). To force re-election:

```bash
kubectl -n migraine-operator-system delete lease migraine-operator.gorangers.dev
```

Wait 30s before manually deleting; controller-runtime usually recovers on its own.

**Webhook 503 on non-leader after cert rotation.** Rare but possible: kubelet's
projected-Secret refresh is ~60s by default, so a non-leader can serve the
previous cert briefly after rotation. If admission against one specific replica
keeps failing, delete that pod to force a re-mount:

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
| `deployIdFrom` | ConfigMap key with per-deploy nonce (e.g. `${CI_PIPELINE_ID}-${CI_JOB_ID}`). Mixed into Job name hash so CI retries produce fresh Jobs. Optional; empty value keeps pre-v0.8.4 hashing |
| `source.configMapRef` | ConfigMap with migration files (tar+base64, uploaded by CI) |
| `source.image` + `source.path` | Alternative: copy migrations from app image |
| `dsn.secretRef` | Secret with database connection string |
| `migraineImage` | migraine CLI image (default: `ghcr.io/thegorangers/migraine:alpine`) |
| `imagePullSecrets` | Registry credentials |

### Status fields

| Field | Description |
|-------|-------------|
| `phase` | `Pending` → `Running` → `Applied` / `Failed` |
| `currentTag` | Last processed image tag |
| `currentMigrationTag` | Last processed migration tag (for skip-logic) |
| `migrationsHash` | SHA-256 of last processed migrations ConfigMap |
| `jobName` | Name of current/last migration Job |
| `conditions[Ready]` | Standard K8s condition for Flux/ArgoCD health |

See [design doc](https://github.com/thegorangers/migraine/blob/master/docs/plans/2026-03-01-k8s-operator-design.md) for controller reconciliation flow details.

## Troubleshooting

### MigrationTagEmpty

Phase=Failed, reason `MigrationTagEmpty`: `migrationTagFrom` is configured but the ConfigMap key is missing or empty.

**Fix:** Ensure `migrations/changelog.yml` has a `version:` field in the service repo, and redeploy.

### Stuck in Pending

MigraineRelease stays in Pending phase. This means the operator hasn't created a Job yet — usually because the migrations ConfigMap doesn't exist.

**Fix:** Run a CI deploy, which uploads the migrations ConfigMap.

### Migration Job failed

Check the Job logs:
```bash
kubectl logs -n <namespace> job/<jobname> --all-containers
```

Common causes: SQL errors in migration files, database connection issues, permission errors.

## Development

### Prerequisites

- Go 1.24+
- kubebuilder v4.13+
- Access to a K8s cluster

### Build and test

    make manifests generate
    go test ./... -v

### Run locally

    make install   # Install CRDs
    make run       # Run controller outside cluster

# Production installation and operations

This guide covers installing `migraine-operator` for production workloads,
choosing an RBAC scope, running highly available webhook replicas, and
operating metrics and alerts. For upgrade steps from `v1.6.0`, see
[docs/upgrade.md](upgrade.md); for failure semantics, see
[docs/guarantees.md](guarantees.md).

## Prerequisites

- Kubernetes 1.27+
- A PostgreSQL database reachable from the workload cluster
- `migrations/changelog.yml` prepared with `migraine fmt` in the service repo
  (strict hash verification is enforced by the CLI at apply time)
- If you enable the shipped Prometheus resources: Prometheus Operator CRDs
  (`ServiceMonitor`, `PrometheusRule`) and a CNI that enforces `NetworkPolicy`

The operator embeds its own webhook certificate lifecycle
(`open-policy-agent/cert-controller`); `cert-manager` is **not** required.

## 1. Install CRDs and deploy the controller

For a published release, prefer the release's `install.yaml` asset: it bundles
the CRDs, RBAC, webhook configurations, and Deployment with the operator image
pinned to the exact published multi-arch `@sha256:` index digest. Verify its
signature and checksums **before** applying it as described in
[docs/release-verification.md](release-verification.md).

When installing from a source checkout, always use the kustomize overlays
(`config/crd` or `config/default`), not the raw `config/crd/bases/*.yaml` file
alone: the kustomize patch in `config/crd/patches/conversion_webhook.yaml` adds
the `conversion: Webhook` stanza pointing at `/convert`.

```bash
# 1. CRDs (v1 storage + conversion webhook, with v1alpha1/v1beta1 spokes)
kubectl apply -k config/crd

# 2. Controller, RBAC, webhook configurations, and metrics service
#    (note: make deploy rewrites config/manager/kustomization.yaml)
make deploy IMG=ghcr.io/thegorangers/migraine-operator:<release-tag>

kubectl -n migraine-operator-system rollout status deploy/migraine-operator-controller-manager
```

For a pinned, GitOps-friendly overlay, compose `config/crd`, `config/rbac`,
`config/manager`, and `config/webhook` in your own kustomization that owns
`namespace` and `namePrefix`.

### Pin your migraine CLI image

`spec.migraineImage` defaults to `ghcr.io/thegorangers/migraine:alpine`.
In production, set `spec.migraineImage` to a released CLI version that includes
strict catalogue integrity and `migraine repair` support rather than relying on
a floating tag. Verify release images before rollout as described in
[RELEASE.md](../RELEASE.md).

## 2. Choose an installation mode (RBAC)

| Mode | How to enable | Manager ClusterRole | Working resources (Jobs, ConfigMaps, Pods, Events, MigraineReleases) | Secret access |
|---|---|---|---|---|
| **Cluster-wide (default)** | `config/default` or `make deploy` | Working rules for all namespaces + CRD/webhook config rules | ClusterRole across the cluster | A `Role`/`RoleBinding` in the operator namespace **only** (for the webhook cert Secret) |
| **Namespaced (least privilege)** | `config/components/namespaced` or `make deploy-namespaced WATCH_NAMESPACES=app,team-a` | **Only** `customresourcedefinitions` and `mutating/validatingwebhookconfigurations` (needed by cert-controller for CA injection) | Namespace-scoped `Role`/`RoleBinding` rendered in every watched namespace; informer cache and watches are restricted to `WATCH_NAMESPACES` | Still only the operator-namespace cert Role; watched working Roles grant **no** Secret verbs |

Notes for namespaced mode:

- **Image pinning:** the Makefile default `IMG` and `config/manager` both use
  the floating `ghcr.io/thegorangers/migraine-operator:latest` tag. That is a
  source-checkout convenience only — never use it to verify a published
  release. For a published-release check, render the namespaced overlay from
  the release tag with an explicit digest-pinned published image, e.g.
  `make deploy-namespaced WATCH_NAMESPACES=app,team-a IMG=ghcr.io/thegorangers/migraine-operator@sha256:<published-index-digest>`.
- The cert syncer uses an uncached API reader (`mgr.GetAPIReader()`), so the
  operator namespace does not have to be included in `WATCH_NAMESPACES`.
- CRD and webhook-configuration permissions are cluster-scoped by Kubernetes
  design; stripping them would break CA bundle injection. Webhook-configuration
  `update`/`patch` writes are further restricted by `resourceNames` to the
  default `migraine-operator-`-prefixed configuration names (cert-controller's
  informer still needs cluster-wide `list`/`watch`). If you override the
  overlay `namePrefix` or the `MUTATING_WEBHOOK_NAME` / `VALIDATING_WEBHOOK_NAME`
  environment variables, update `resourceNames` on the manager ClusterRole's
  webhook write rule to the exact rendered configuration names.
- Reconciliation never reads your DSN Secret. The database connection string is
  injected into the migration container via Kubernetes `secretKeyRef`. It does
  not appear in container arguments, logs, status, or events.

### Migration pod security

Migration Jobs are hardened by default and run under Kubernetes `restricted`
Pod Security Admission:

- `runAsNonRoot: true`, `runAsUser: 1000`, `fsGroup: 2000`, `seccompProfile: RuntimeDefault`
- `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, all Linux capabilities dropped
- `automountServiceAccountToken: false` on the migration pod
- Init containers copy image migrations (`cp -r <path>/.`) or unpack validated
  tar archives with `u=rwX,go=rX` permissions — never `chmod 777`.
- `spec.jobResources` defaults to resource requests only (no memory limit) to
  avoid an OOMKill mid-migration; set `limits` if your namespace `ResourceQuota`
  requires them.

## 3. High availability and webhook certificate rotation

### Single replica (default) vs HA

`config/default` runs 1 replica with `RollingUpdate` (`maxSurge: 1`,
`maxUnavailable: 0`), and pod readiness includes the webhook server's
`StartedChecker`. The gap is node drains: rescheduling a single replica leaves
a ~30–60s admission/conversion window.

For multi-replica failover, layer `config/components/high-availability` into
your overlay (the same overlay that owns `namespace` and `namePrefix`):

- `replicas: 2` with soft hostname `podAntiAffinity`
- `PodDisruptionBudget` with `minAvailable: 1`
- Leader election via the `coordination.k8s.io/v1` Lease
  `migraine-operator.gorangers.dev`

Do not enable HA on single-node dev clusters (the PDB blocks draining the only
node), and do not scale with HPA: exactly one replica reconciles at a time, so
extra replicas add failover capacity, not throughput. See the capacity
measurements in [docs/capacity.md](capacity.md) (manager requests `50m` CPU /
`128Mi` memory, limit `512Mi` memory, no CPU limit).

### Certificate rotation model

1. **Bootstrap:** before the manager starts, each pod loads the existing
   `migraine-operator-webhook-server-cert` Secret or generates a fresh CA +
   serving cert and persists it.
2. **Rotation:** only the **leader** runs the cert rotator (near-expiry check).
3. **Distribution without restart:** every replica (leader and non-leader) runs
   `webhookcert.Syncer` every 5 seconds. It stages all three PEM files into the
   `emptyDir` cert directory (rolling back on partial failure) and atomically
   swaps the keypair served by `tls.Config.GetCertificate`. No pod restart is
   needed.
4. **CA injection:** cert-controller updates the `caBundle` on both admission
   webhook configurations and on the CRD conversion stanza.

Both the validating/mutating webhooks (`failurePolicy: Fail`) and the CRD
conversion webhook fail closed: an unreachable webhook blocks reads and writes
of every served version. Defaulting and validation rules cover `v1`,
`v1alpha1`, and `v1beta1` (bridged through the `v1` hub), so creating a spoke
object with an invalid field or a forbidden DSN Secret rename is rejected the
same way as on `v1`. The HA Kind e2e (`test/e2e/webhook_ha_test.go`)
verifies that each replica serves the rotated certificate directly, answers
`/convert` and admission calls, and keeps serving while the leader pod is
deleted.

### Operational recovery

- **Stale Lease (~30s after an ungraceful crash):** wait for normal failover
  first; if needed, delete the Lease:
  `kubectl -n migraine-operator-system delete lease migraine-operator.gorangers.dev`
- **One replica briefly serving the previous cert:** `Syncer` polls every 5s;
  if a replica stays stale, check its access to the cert Secret or delete that
  pod to force a clean bootstrap.

## 4. Metrics, alerts, and observability

1. Enable Prometheus scraping by uncommenting `- ../prometheus` (and
   `- ../network-policy`) in `config/default/kustomization.yaml`. The
   PrometheusRule and ServiceMonitor require the Prometheus Operator CRDs.
2. The metrics endpoint is plain HTTP on port `8080` (Service port `metrics`).
   Access is restricted by the NetworkPolicy admitting namespaces labelled
   `metrics: enabled` — verify that your CNI enforces NetworkPolicy.
3. Shipped alerts in `config/prometheus/alerts.yaml`:
   - `MigraineMigrationStuck` — Job running >30 min (`critical`)
   - `MigraineMigrationFailed` — `Phase=Failed` for 5 min (`critical`). Check
     the `Ready` reason first: `MigrationFailed` means the Job exited non-zero;
     `ConfigMapNotFound` / `MigrationTagEmpty` are pre-Job `tagFrom` /
     `migrationTagFrom` resolution errors.
   - `MigraineReleaseStuckPending` — `Phase=Pending` for 15 min (`warning`).
     Sustained `Pending` normally means `Reason=MigrationQueued`: a Job
     finished while desired inputs had changed and the follow-up Job has not
     started. Missing `tagFrom`/`migrationTagFrom` ConfigMaps or empty tag
     values are `Failed`; a missing or invalid `source.configMapRef` returns an
     error without updating status, so a queued release stays
     `Pending`/`MigrationQueued`. Unschedulable pods are `Running`
     (`SchedulingStalled`).
   - `MigraineJobRecoveryChurn` — >3 Job re-creations in 1h (`warning`)
   - `MigraineOperatorDown` — metrics target absent for 10 min (`critical`)

## 5. Routine operational checks

- **Stuck or failed release:** `kubectl -n <ns> describe migrainerelease <name>`
  and check the `Reason` table in [docs/troubleshooting.md](troubleshooting.md).
- **Unchanged failed migration:** fix the root cause and push a new tag/hash,
  or delete the failed Job to trigger automatic recovery.
- **Partial non-transactional apply:** follow the `migraine repair list` /
  `migraine repair resolve` workflow in
  [docs/guarantees.md](guarantees.md#strict-cli-execution-and-migraine-repair).
- **Deleting a release:** normally wait for the `migration-protection`
  finalizer. Use `migraine.gorangers.dev/force-delete=true` only when you
  intentionally accept killing a migration mid-apply.
- **CRD group rename from pre-v1.3.0 (`migraine.thegorangers.com`):** use
  [docs/migration-v1.0.md](migration-v1.0.md) and
  [migrainectl](migrainectl/README.md).

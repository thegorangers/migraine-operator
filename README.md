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
- [cert-manager](https://cert-manager.io/) installed in the cluster (`cert-manager.io/v1`). The operator runs admission + conversion webhooks served over TLS; the default install uses a cert-manager self-signed Issuer to mint the webhook serving cert and inject the CA into the `Mutating`/`Validating`/`CustomResourceDefinition` configurations. Replace with your own issuer if needed by editing `config/certmanager/certificate.yaml`.

### Install CRDs

    kubectl apply -k config/crd

### Deploy operator

    make deploy IMG=ghcr.io/thegorangers/migraine-operator:latest

## CRD versions

The operator currently serves two CRD versions:

- `migraine.thegorangers.com/v1beta1` — storage version since v1.0. Spec is identical to v1alpha1 today; future additive fields will land here first.
- `migraine.thegorangers.com/v1alpha1` — still served for back-compat. Reads transparently round-trip through the conversion webhook.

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

Lease object: `Lease/migraine-operator.thegorangers.com` in the namespace the operator runs in.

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

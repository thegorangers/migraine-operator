# Troubleshooting

## `kubectl get migrainerelease` — reading the Reason column

Starting v0.10.0, `kubectl get migrainerelease` exposes a `Reason` column
with the latest `Ready` condition reason. Common values and their
remediations:

| Reason | What it means | Remediation |
|---|---|---|
| `MigrationsApplied` | Terminal success. Status.Phase=Applied. | None. |
| `MigrationRunning` | Job in flight (default in-progress reason) | Wait. Sustained >15 min for a small migration → check Pod logs. |
| `ConfigMapNotFound` | Referenced source ConfigMap doesn't exist | Verify the source ConfigMap was created by your CI deploy job. Common in the 10-30 min window between services-registry merging and first CI `deploy:dev` run. |
| `MigrationTagEmpty` | `migrationTagFrom.configMapKeyRef` key is empty or missing | Check the CI step that writes `migrationTag` to the `<svc>-image` ConfigMap. |
| `ImagePullError` *(v0.10.0+)* | Pod cannot pull the migraine CLI image | `kubectl -n <ns> get secret ghcr-pull-secret` — the image is pulled with a per-namespace pull secret, so it has to exist in every namespace a release runs in, and be named in `spec.imagePullSecrets`. |
| `SchedulingStalled` *(v0.10.0+)* | Pod Pending >5min with no container statuses | `kubectl describe node` — likely insufficient cluster capacity, NodeAffinity mismatch, or pending NodePort. |
| `MigrationTimeout` *(v0.10.0+)* | Job past `spec.activeDeadlineSeconds` | Bump the deadline in HelmRelease values, or chunk the migration. Investigate why the SQL took longer than expected. |
| `MigrationFailed` | Job exited non-zero (migraine error, OOMKilled, etc.) | `kubectl logs job/<release>-migrate-<hash>` — read migraine's own error output. Also check `migraine_revisions` table for partial-apply state. |

## Recovering from Failed state (v0.10.0+ automatic)

Before v0.10.0, if a Failed MigraineRelease's Job was deleted, the
reconciler refused to retry until `tag` / `migrationTag` /
`migrationsHash` changed. The workaround was to trigger a no-op redeploy
just to free the reconciler.

Starting v0.10.0, the reconciler checks Job liveness as part of the
Failed-phase no-op:

- If the recorded `Status.JobName` is `NotFound` in the cluster, or
- If a Job by that name has a different `UID` than `Status.ObservedJobUID`,

the reconciler treats the Job as gone and re-creates. The
`migraine_release_recovery_total{namespace, name}` counter increments
once per recovery; observe it via the operator's `/metrics` endpoint.

Skip-if-unchanged semantics are preserved when the Job IS alive — a
Failed MigraineRelease with an alive Job still waits for a tag/hash
change (the original intended behavior).

## When recovery doesn't fire

If `migraine_release_recovery_total` doesn't increment after you delete
a Failed-state Job, check:

1. **MigraineRelease's `Status.Phase` is actually `Failed`.** If it's
   `Running`, the existing `reconcileRunningJob` recovery path (pre-
   v0.10.0) already handles missing Jobs.
2. **The operator pod is on v0.10.0+.** `kubectl -n migraine-system get
   pod -l app=migraine-operator -o jsonpath='{.items[0].spec.containers[0].image}'`
   — expect tag `0.10.0` or higher.
3. **Reconcile interval has elapsed.** The recovery triggers on the next
   reconcile, not instantly. Default interval is 10s; force a reconcile
   by patching the MigraineRelease (e.g. `kubectl annotate
   migrainerelease/<svc> migraine.gorangers.dev/force-reconcile=$(date +%s) --overwrite`).
4. **There were no transient API errors.** Recovery returns the error
   verbatim to the reconcile manager which requeues with backoff. Check
   operator logs for repeated `Get` failures.

## Reading the recovery counter

The `migraine_release_recovery_total{namespace, name}` counter is
exposed at the controller-runtime metrics endpoint. **Metrics are
disabled by default** — the operator's `--metrics-bind-address` flag
defaults to `"0"` (off) and the canonical `config/default`
kustomization enables HTTPS on `:8443` (cert-protected). For
internal port-forward debugging, the simplest path is to enable HTTP
metrics on `:8080`:

```yaml
# In your Deployment manifest's container args:
args:
  - --metrics-bind-address=:8080
```

Then:

```bash
kubectl -n migraine-system port-forward deploy/migraine-operator 8080:8080
curl -s http://localhost:8080/metrics | grep migraine_release_recovery_total
```

If running with the default HTTPS setup on `:8443`, use
`port-forward … 8443:8443` and `curl -k https://localhost:8443/metrics`
with a bearer token bound to a ServiceAccount that has
`/metrics` RBAC. (The default ClusterRoleBinding is sufficient for
the operator's own SA — see `config/rbac/metrics_*.yaml`.)

A non-zero counter is informational: it tells you how often operators
have been cleaning up after the controller. Sustained increases warrant
investigating why Jobs are being deleted externally — usually it's
manual cleanup after an `ImagePullError` resolution.

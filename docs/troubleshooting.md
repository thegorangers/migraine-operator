# Troubleshooting

## `kubectl get migrainerelease` — reading the Reason column

Starting v0.10.0, `kubectl get migrainerelease` exposes a `Reason` column
with the latest `Ready` condition reason. Common values and their
remediations:

| Reason | What it means | Remediation |
|---|---|---|
| `MigrationsApplied` | Terminal success. Status.Phase=Applied. | None. |
| `MigrationRunning` | Job in flight (default in-progress reason) | Wait. Sustained >15 min for a small migration → check Pod logs. |
| `ConfigMapNotFound` | `tagFrom` or a configured `deployIdFrom` ConfigMap is missing, unreadable, or its key is absent/empty (`Phase=Failed` before any Job is created; fails closed without creating a Job) | Verify the release/tag (or `deployIdFrom`) ConfigMap was created and populated by your CI deploy job. Recovers automatically once the key is set. While a Job is `Running`, this error never interrupts the active attempt. |
| `MigrationTagEmpty` | `migrationTagFrom.configMapKeyRef` ConfigMap is missing, or the key is empty/missing | Check the CI step that writes `migrationTag` to the `<svc>-image` ConfigMap. |
| `MigrationQueued` | Previous Job finished while desired inputs had changed; the follow-up Job starts on the next reconcile | Transient if brief. If sustained (>15 min), check `source.configMapRef` exists and contains a valid uncompressed `migrations.tar.b64`, and inspect operator logs. |
| `MigrationJobReplaced` | A Job with the expected deterministic name exists but its owner UID, run-fingerprint annotation, or semantic Job/Pod spec does not match — or a `Running` Job's live UID differs from `status.attempt.jobUID` (falling back to legacy `status.observedJobUID` for releases upgraded without `status.attempt`) | Fails closed; never deletes or adopts the unexpected Job automatically. Inspect the conflicting Job and its owner before deleting it to let the operator recreate the expected Job. |
| `MigrationConfigError` | Migration Pod cannot start due to a missing or invalid Secret key reference (`Phase=Running`) | Check `spec.dsn.secretRef` (name and key) exists in the release namespace and matches the Secret's keys. |
| `ImagePullError` *(v0.10.0+)* | Pod cannot pull the migraine CLI image | `kubectl -n <ns> get secret ghcr-pull-secret` — the image is pulled with a per-namespace pull secret, so it has to exist in every namespace a release runs in, and be named in `spec.imagePullSecrets`. |
| `SchedulingStalled` *(v0.10.0+)* | Pod Pending >5min with no container statuses | `kubectl describe node` — likely insufficient cluster capacity, NodeAffinity mismatch, or pending NodePort. If the namespace has a `ResourceQuota` that mandates limits, the pod is being rejected outright: set `spec.jobResources.limits`. |
| `MigrationRunningLong` | Job still running after 30 min — possibly blocked on a database lock | Check the pod logs, then `pg_stat_activity` and `pg_locks` for a blocking transaction. Nothing is terminated; the migration keeps running. |
| `MigrationTimeout` *(v0.10.0+)* | Job past `spec.jobActiveDeadlineSeconds`, so Kubernetes is terminating it | Only reachable when the deadline is set on the MigraineRelease. The migration was killed partway through — check `migraine_revisions` for partial-apply state, then either raise the deadline or chunk the migration. |
| `DeletionPending` | The release is being deleted, but a migration is still applying | Wait — the delete completes on its own when the Job finishes. See [Deleting a release while a migration is running](#deleting-a-release-while-a-migration-is-running). |
| `MigrationFailed` | Job exited non-zero (migraine error, OOMKilled, etc.) | `kubectl logs job/<release>-migrate-<hash>` — read migraine's own error output. Also check `migraine_revisions` table for partial-apply state. |

A missing or invalid `source.configMapRef` (or a tar archive rejected by
validation) is different from `ConfigMapNotFound`: the reconciler returns an
error before updating `phase` or `Ready`, so a new release keeps an **empty
`phase`**, an existing one keeps its previous phase (a queued release remains
`Pending`/`MigrationQueued`), and the failure is recorded in
`status.archiveError` and the operator logs.

### `archiveError: read catalogue archive tar: unexpected EOF`

This means `migrations.tar.b64` is a **gzip-compressed** tarball (for example
`tar -czf ...`) or was truncated during base64 encoding. The archive validator
accepts **uncompressed** tar streams with `changelog.yml` at the archive root:

```bash
tar -cf - -C migrations . | base64 -w0   # macOS: omit -w0
kubectl -n <namespace> patch configmap <migrations-configmap> \
  --type=merge -p '{"data":{"migrations.tar.b64":"<output>"}}'
```

Patching the ConfigMap enqueues a reconcile automatically. If a release stays
empty after fixing the archive, confirm the webhook CA bundle is populated
(see below) and check `kubectl -n <namespace> describe migrainerelease <name>`.
Before retrying any failed or rolled-back migration on a production database,
confirm you have a restorable PostgreSQL backup; see
[compatibility.md](compatibility.md#backup-and-disaster-recovery-boundary).

## A migration that will not finish

There are two separate mechanisms here, and only one of them terminates
anything.

**Reporting is on by default.** A Job still running after 30 minutes is
reported as `Ready=False`, reason `MigrationRunningLong`, with a message naming
the Job. Nothing is killed — the migration keeps going. This exists so a
migration wedged on a database lock becomes visible without someone happening
to notice it. From the cluster side:

```
kubectl logs job/<release>-migrate-<hash>
```

and from the database side, look for the transaction holding things up:

```sql
SELECT pid, state, wait_event_type, wait_event, query
FROM pg_stat_activity WHERE state <> 'idle';
```

**Termination is opt-in.** `spec.jobActiveDeadlineSeconds` bounds how long the
migration may run before Kubernetes kills it:

```yaml
spec:
  jobActiveDeadlineSeconds: 1800
```

It is unset by default on purpose. Killing a migration partway through leaves
the database wherever the interrupted transaction stopped, so a deadline that
is merely too short causes exactly the damage it was meant to prevent. Set it
only for a migration whose duration you know, and treat the resulting
`MigrationTimeout` as a partial apply: check `migraine_revisions` before
retrying.

## Archived catalogues, and how they are bounded

A rollback needs the `.down.sql` of the version being rolled back *from*, and
that file is not in the artifact being deployed — the current catalogue has
already moved on. So each apply archives the catalogue it ran as a ConfigMap
named after the release and the content hash, in the release's namespace.

Three things bound their growth, and they are worth telling apart because two
of them cannot help while a release is alive.

**An ownerReference on the release.** Deleting a MigraineRelease removes its
archives through garbage collection. This bounds nothing while the release
exists. Note that adding a second owner would *delay* collection rather than
speed it up: Kubernetes removes a dependent once all of its owners are gone.

**`spec.historyLimit`** keeps the newest N archives per release, three by
default, `0` to disable archiving entirely. It only trips when a new archive
arrives, so a service that stops deploying keeps whatever it had, forever.

**`spec.catalogueTTLSeconds`** closes exactly that gap by bounding archives by
age as well:

```yaml
spec:
  historyLimit: 5
  catalogueTTLSeconds: 2592000   # 30 days
```

The two are independent — whichever would remove an archive first does.

It is unset by default on purpose. A default TTL would silently discard the
down migrations of a service that simply deploys rarely, and the first anyone
would learn of it is a rollback with nothing to read.

**One archive is never evicted by either bound**: the one matching
`status.migrationsHash`, the catalogue applied to the database right now. After
a rollback it is often the oldest object of the set, and dropping it would
remove the history for exactly the version currently in the schema. It is not
history, it is the rollback path.

## Deleting a release while a migration is running

The migration Job carries an ownerReference back to its MigraineRelease, so
deleting the release would cascade-delete the Job — interrupting migraine
partway through and leaving the database wherever the transaction stopped.

Releases therefore carry the finalizer
`migraine.gorangers.dev/migration-protection`. Deleting one mid-migration is
accepted by the API server but does not complete: the object stays, with

```
Ready=False  Reason=DeletionPending
```

and a message naming the Job it is waiting for. The Job is left running. When
it reaches a terminal state — succeeded or failed — the finalizer is removed
and the delete completes without further action.

Nothing waits when there is nothing to protect. A release that never started a
migration, or whose Job has already finished or been deleted, goes away
immediately.

### Forcing the delete

A migration wedged on a database lock would otherwise make the release
undeletable, so there is a way out:

```
kubectl annotate migrainerelease <name> migraine.gorangers.dev/force-delete=true
```

The finalizer is released on the next reconcile and the Job is cascade-deleted
with the release — **killing the migration mid-apply**. That is the exact harm
the finalizer exists to prevent, so use it only for a migration you have
already decided to abandon, and check `migraine_revisions` afterwards for
partial-apply state.

Only the literal `true` forces. Any other value, including a typo such as
`yes`, leaves the protection on.

## Recovering from Failed state (v0.10.0+ automatic)

Before v0.10.0, if a Failed MigraineRelease's Job was deleted, the
reconciler refused to retry until `tag` / `migrationTag` /
`migrationsHash` changed. The workaround was to trigger a no-op redeploy
just to free the reconciler.

Starting v0.10.0 — and retained in the current `v2.0.0-rc.1` candidate, now
backed by `status.attempt` — the reconciler checks Job liveness as part of the
Failed-phase no-op:

- If the recorded `status.attempt.jobName` (or legacy `status.jobName`) is
  `NotFound` in the cluster, or
- If a Job by that name has a different `UID` than the recorded Job UID,

the reconciler treats the Job as gone, increments the
`migraine_release_recovery_total{namespace, name}` counter, and starts the
normal creation path. A fresh Job is created when the deterministic name is
free; a replacement Job already occupying that name is adopted only after
passing the owner-UID, full run-fingerprint, and semantic Job/Pod spec
checks (otherwise the release fails closed with `MigrationJobReplaced`).

Skip-if-unchanged semantics are preserved when the Job IS alive — a
Failed MigraineRelease with an unchanged alive Job still waits for a
tag/hash/`deployId`/`sourceIdentity` change.

## When recovery doesn't fire

If `migraine_release_recovery_total` doesn't increment after you delete
a Failed-state Job, check:

1. **MigraineRelease's `Status.Phase` is actually `Failed`.** If it's
   `Running`, the existing `reconcileRunningJob` recovery path (pre-
   v0.10.0) already handles missing Jobs.
2. **The operator pod is on v0.10.0+.** `kubectl -n migraine-operator-system get
   pod -l app.kubernetes.io/name=migraine-operator -o jsonpath='{.items[0].spec.containers[0].image}'`
   — expect tag `0.10.0` or higher.
3. **Reconcile interval has elapsed.** The recovery triggers on the next
   reconcile, not instantly. Default interval is 10s; force a reconcile
   by patching the MigraineRelease (e.g. `kubectl annotate
   migrainerelease/<svc> migraine.gorangers.dev/force-reconcile=$(date +%s) --overwrite`).
4. **There were no transient API errors.** Recovery returns the error
   verbatim to the reconcile manager which requeues with backoff. Check
   operator logs for repeated `Get` failures.

## Metrics and alerts

The operator exposes these on its metrics endpoint, labelled by `namespace` and
`name`:

| Metric | Type | Use it for |
|---|---|---|
| `migraine_release_phase` | gauge | Which phase a release is in. Exactly one phase is `1`; the rest are `0`. |
| `migraine_release_migration_running_seconds` | gauge | How long the current migration has been running. `0` when none is. |
| `migraine_release_migration_total` | counter | Success and failure counts, by `result`. |
| `migraine_release_migration_duration_seconds` | histogram | How long finished migrations took. |
| `migraine_release_recovery_total` | counter | Times the operator re-created a missing Job. |

Series are removed when a release is deleted, so a stale alert never points at
a release that no longer exists.

`config/prometheus/alerts.yaml` ships a `PrometheusRule` covering the failures
worth waking up for: a migration stuck over 30 minutes, a `Failed` release
(either a failed Job or a pre-Job `ConfigMapNotFound` / `MigrationTagEmpty`
error), a release stuck `Pending` (`MigrationQueued`) for 15 minutes, repeated
Job recovery, and the operator itself not being scraped. It renders with the
rest of `config/prometheus`.
Tune the `for:` durations to your deployment cadence — the defaults assume
migrations finish in minutes.

Useful queries:

```promql
# Migrations running longer than 10 minutes, right now
migraine_release_migration_running_seconds > 600

# Failure rate over the last day
sum(rate(migraine_release_migration_total{result="failed"}[1d])) by (namespace, name)

# Releases currently failed
migraine_release_phase{phase="Failed"} == 1
```

## Reading the recovery counter

The `migraine_release_recovery_total{namespace, name}` counter is exposed at
the controller-runtime metrics endpoint, along with the metrics listed above.

**The endpoint is plain HTTP, on purpose.** The manager builds its metrics
server with controller-runtime's defaults: no TLS, no authn/authz filter. What
limits access is the NetworkPolicy in `config/network-policy`, which admits
only pods in namespaces labelled `metrics: enabled` — the same control an
ordinary service would use. The metrics themselves carry namespaces, release
names, phases and durations; no secrets.

Two caveats, and both are properties of the cluster rather than of the
operator, so check them where you deploy.

**NetworkPolicy is only enforced if your CNI implements it.** flannel on its
own does not — the objects are accepted by the API server and quietly do
nothing. Calico, Cilium, Antrea and Canal do. If yours does not, the metrics
port is reachable from any pod in the cluster, and the NetworkPolicy shipped
here is decoration.

**Encryption in transit comes from a mesh, not from this operator.** It does not
terminate TLS on this port and is not meant to; a mesh gives mTLS transparently
provided both ends are actually in it. Note that sidecar injection being
available is not the same as being enabled on the namespace in question.

`config/default` binds it to `:8080` and exposes it as the `metrics` port of
`controller-manager-metrics-service`. To read it by hand:

```bash
kubectl -n migraine-operator-system port-forward \
  deploy/migraine-operator-controller-manager 8080:8080
curl -s http://localhost:8080/metrics | grep migraine_release
```

To have Prometheus scrape it, uncomment `- ../prometheus` and
`- ../network-policy` in `config/default/kustomization.yaml`. Both are opt-in
because the ServiceMonitor and PrometheusRule need the Prometheus Operator's
CRDs to be installed first; `kubectl apply` fails without them. That overlay is
also what installs the alert rules in `config/prometheus/alerts.yaml`.

A non-zero counter is informational: it tells you how often operators
have been cleaning up after the controller. Sustained increases warrant
investigating why Jobs are being deleted externally — usually it's
manual cleanup after an `ImagePullError` resolution.

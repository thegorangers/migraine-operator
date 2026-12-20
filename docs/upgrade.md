# Upgrading migraine-operator to the v1 CRD release

This guide covers upgrading from `v1.6.0` (the last release before the stable
CRD `v1` hub) to the current release, and moving your manifests to
`migraine.gorangers.dev/v1`. The `v1.6.0` → candidate upgrade path, including
in-flight and failed `v1alpha1`/`v1beta1` releases, is exercised end-to-end in
`test/e2e/upgrade_test.go`.

## What changes

- `migraine.gorangers.dev/v1` becomes the **storage version** and **conversion
  hub**. `v1alpha1` and `v1beta1` remain **served** so existing manifests and
  API clients keep working.
- Every spec and status field — including explicit zero values
  (`historyLimit: 0`, `jobTTLSecondsAfterFinished: 0`) and `status.attempt` —
  round-trips through conversion without loss.
- The controller, validating/defaulting webhooks, and scheme now use `api/v1`.
  Jobs and catalogue archives created by `v1.6.0` (which carry `v1alpha1` owner
  references) remain adoptable after the upgrade.

## 1. Pre-upgrade checks

1. **Back up your `MigraineRelease` manifests** (Git or `kubectl get ... -o yaml`).
2. **Inspect current state:**
   ```bash
   kubectl get migrainereleases -A -o wide
   ```
   Releases in `Running` do not need to be drained — the upgrade preserves
   their active Job — but avoid force-deleting anything mid-upgrade. If a
   release is `Failed`, note its `Ready` reason and Job name first.
3. **Suspend GitOps pruning/overwrite** (optional but recommended if your
   GitOps tool prunes CRDs or manages the operator namespace) until both the
   CRDs and the new controller are rolled out.
4. **Pin your migraine CLI image:** set `spec.migraineImage` to a released CLI
   version that enforces strict catalogue hashes and supports `migraine repair`.

## 2. Upgrade CRDs, then the controller

Apply the CRDs through kustomize (or `make install`) so the conversion-webhook
patch (`spec.conversion.strategy: Webhook` → `/convert`) is included, then roll
out the new controller image:

```bash
# 1. Update the CRD to v1 storage + conversion hub
make install
# (equivalent to: kubectl apply -k config/crd)

# 2. Deploy the new controller, RBAC, and webhook configurations
make deploy IMG=ghcr.io/thegorangers/migraine-operator:<new-release-tag>

# 3. Wait for the rollout
kubectl -n migraine-operator-system rollout status deploy/migraine-operator-controller-manager

# 4. Confirm the served/storage matrix
kubectl get crd migrainereleases.migraine.gorangers.dev \
  -o jsonpath='{range .spec.versions[*]}{.name}: served={.served} storage={.storage}{"\n"}{end}'
# Expected:
# v1: served=true storage=true
# v1alpha1: served=true storage=false
# v1beta1: served=true storage=false
```

### Expected behavior during and after the rollout

- **Conversion handover:** the conversion webhook fails closed. While the new
  controller pod is acquiring the leader lease and the embedded cert-controller
  is re-injecting the CA bundle (~30s handover), cross-version reads can
  transiently retry. Use retries in automation rather than treating the first
  5xx as a failed upgrade.
- **In-flight (`Running`) releases without `status.attempt`:** a release
  upgraded mid-flight only has the legacy `status.jobName` and
  `status.observedJobUID`. The v1 controller never invents an input snapshot
  from current desired state:
  - While the Job is still running, the controller keeps observing it by name
    and UID without recreating it.
  - If the Job is still running when desired state changes, the old Job is
    left alone; its outcome is never attributed to the new desired inputs.
  - When a legacy Job reaches a terminal state, the controller verifies both
    release ownership and Job UID (failing closed if either cannot be proven),
    deletes the verified terminal legacy Job, records the outcome metric, and
    transitions to `Pending` (`Reason=MigrationQueued`) so the next reconcile
    runs the current desired state with a full `status.attempt`.
- **Previously `Applied` releases:** no Job is created when the resolved tag,
  migration tag, and catalogue hash match the stored status. One exception:
  image-sourced releases whose recorded `status.attempt` predates
  `sourceIdentity` re-run once so the controller can record and verify the
  resolved `image=<image>|path=<path>` identity.
- **Admission across all served versions:** validating and defaulting webhooks
  cover `v1`, `v1alpha1`, and `v1beta1` during and after the upgrade. Invalid
  creates/updates (and DSN Secret renames) are rejected identically on every
  served version; the `/convert` webhook continues serving round-trips.
- **Previously `Failed` releases:** `phase: Failed`, `currentTag`, `jobName`,
  `observedJobUID`, and the full `status.conditions` array (including
  `observedGeneration` and `lastTransitionTime`) survive the storage switch
  unchanged. If the failed Job is still present, the no-retry guard holds; if
  the failed Job is deleted or replaced, the v1 controller creates a fresh Job
  (or adopts an existing replacement at the deterministic name only after
  verifying the release owner UID and full run fingerprint), records
  `status.attempt` with the live Job UID, and recovers automatically.
- **Historical `v1.6.0` alpha conversion note:** `v1.6.0`'s own `v1alpha1` ↔
  `v1beta1` storage conversion dropped `spec.historyLimit`. That loss happened
  when `v1.6.0` first converted the object and cannot be reconstructed by the
  upgrade; the v1 hub preserves all fields going forward. Re-set
  `spec.historyLimit` explicitly if you rely on non-default archive retention.

## 3. Migrate your manifests to `apiVersion: migraine.gorangers.dev/v1`

Existing `v1alpha1` and `v1beta1` manifests continue to reconcile, but new and
updated manifests should use `v1`:

```yaml
apiVersion: migraine.gorangers.dev/v1
kind: MigraineRelease
metadata:
  name: my-service
  namespace: default
spec:
  tag: v1.4.2
  migrationTagFrom:
    configMapKeyRef:
      name: my-service-release
      key: migrationTag
  deployIdFrom:
    configMapKeyRef:
      name: my-service-release
      key: deployId
  source:
    configMapRef:
      name: my-service-migrations
  migraineImage: ghcr.io/thegorangers/migraine:<released-cli-tag>
  dsn:
    secretRef:
      name: my-service-db
      key: dsn
```

- **No field renames or removals:** changing `apiVersion` to
  `migraine.gorangers.dev/v1` is sufficient for existing manifests.
- **Support window:** `v1alpha1` and `v1beta1` remain served for the entire
  Operator `v2` line. Removing a served CRD version is a breaking change reserved for a
  future major release (see [RELEASE.md](../RELEASE.md)).

## 4. Rolling back the operator

Rolling the controller Deployment back to `v1.6.0` while the `v1` CRD is
installed is **not** transparent:

- `v1.6.0` serves conversion for `v1beta1` (its storage hub), **not** the new
  `v1` hub. Once `v1` is the CRD storage version, the `/convert` endpoint on
  `v1.6.0` pods cannot convert `v1` ↔ `v1beta1`.
- **Do not restore the pre-`v1` CRD definition or webhook configuration.**
  Schema comparison alone is insufficient: once `v1` is the storage
  version, existing objects may be persisted as `v1`, which `v1.6.0` cannot
  convert. This release provides no CRD storage-version downgrade procedure.
- If you must roll back after the CRD update, keep the `v1` CRD and a
  `v1`-capable conversion endpoint in place:
  1. Keep at least one candidate (`v1`-capable) pod serving the webhook Service
     while rolling back only non-conversion components, or
  2. Pause reconciliation (scale the controller down) and fix forward to a
     working `v1`-capable release rather than reverting the CRD/webhook.

  Downgrading the stored objects and CRD storage version would require an
  explicit, separately tested storage-migration procedure; none is claimed or
  supported here.

Never strip the `migraine.gorangers.dev/migration-protection` finalizer to
force a rollback while a migration is running; doing so lets Kubernetes
cascade-delete the Job mid-apply.

## 5. Upgrading from pre-v1.3.0 (`migraine.thegorangers.com`)

The v1.3.0 API-group rename (`migraine.thegorangers.com` →
`migraine.gorangers.dev`) is a separate, breaking cutover that cannot be
bridged by a conversion webhook. Follow [docs/migration-v1.0.md](migration-v1.0.md)
and [docs/runbooks/crd-group-rename.md](runbooks/crd-group-rename.md) before
performing the CRD `v1` upgrade.

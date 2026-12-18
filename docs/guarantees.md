# Operator production guarantees and failure semantics

This page defines what `migraine-operator` guarantees when reconciling a
`MigraineRelease`, what it deliberately does **not** guarantee, and which
automated tests back each guarantee. It complements the
[migraine CLI guarantees](https://github.com/thegorangers/migraine/blob/master/docs/guarantees.md):
the CLI owns SQL execution and revision bookkeeping inside PostgreSQL; the
operator owns Job lifecycle, input snapshots, catalogue archives, and status.

## Scope and non-goals

- **Supported database:** PostgreSQL only (through the migraine CLI image).
- **Sequential application, preserved prefix.** If a catalogue of six revisions
  fails on the fourth, the first three stay applied and recorded. There is no
  global automatic rollback of the set.
- **No exactly-once promise for non-transactional SQL.** Statements such as
  `CREATE INDEX CONCURRENTLY` run outside a transaction. migraine journals them
  in `migraine_repair_operations` and blocks blind retries; recovery requires a
  human to confirm the database state with `migraine repair`.
- **No zero-downtime promise.** Lock-heavy DDL and backward-incompatible schema
  changes are not made safe automatically.
- **Not a backup replacement.** Keep tested PostgreSQL backups and a restore
  runbook.

## Release state machine

`status.phase` is one of `Pending`, `Running`, `Applied`, or `Failed` (or unset
`""` before the first status write). `status.conditions[type=Ready]` carries
the machine-readable `reason` surfaced in `kubectl get migrainereleases`.

| Phase | When it is entered | `Ready` condition |
|---|---|---|
| *(unset)* | A newly created resource before the first phase/Ready status write. Successful tag, migration-tag, and source resolution creates or adopts the Job on the first reconcile and writes `Running` directly. A `source.configMapRef` read or tar-validation error leaves `phase` and `Ready` unset on a new object (or unchanged on an existing one); the archiving step may still update `status.archiveError`. | none yet (or the previous condition) |
| `Pending` | Only after an active Job finishes while newer desired inputs are waiting: a completed v1 Job whose desired state changed mid-run, or a verified terminal legacy Job (upgraded mid-flight without `status.attempt`) deleted so current desired can run | `False` / `MigrationQueued` |
| `Running` | Migration Job created or safely adopted after tag, migration-tag, and source validation succeed | `False` / `MigrationRunning`, or a refined reason: `MigrationConfigError`, `ImagePullError`, `SchedulingStalled` (>5 min), `MigrationRunningLong` (>30 min), `MigrationTimeout` |
| `Applied` | Job completed successfully and the resolved desired inputs still match the run | `True` / `MigrationsApplied` |
| `Failed` | Job exited non-zero, or `tagFrom` / `migrationTagFrom` resolution failed before a Job was created | `False` / `MigrationFailed`, `ConfigMapNotFound`, or `MigrationTagEmpty` |

Important distinctions:

- **There is no initial `Pending` / `Reason=Pending` transition.** The
  reconciler never writes `Reason=Pending` (the constant remains in the API for
  compatibility); a healthy new release goes straight from an unset phase to
  `Running` (`MigrationRunning`).
- **Pre-Job tag errors are `Failed`, while source-ConfigMap errors leave the
  phase unchanged.** A missing or unreadable `tagFrom` ConfigMap, missing key,
  or empty tag value sets `Phase=Failed`, reason `ConfigMapNotFound`. A
  configured `migrationTagFrom` that resolves to an empty/missing key sets
  `Phase=Failed`, reason `MigrationTagEmpty`, and waits for the ConfigMap watch
  instead of polling. Neither enters the failed-Job no-retry hold, so recovery
  is automatic once CI writes the key. By contrast, a missing or unreadable
  `source.configMapRef` (or a rejected catalogue tar) leaves `status.phase` and
  the `Ready` condition unchanged: a new release stays unset, a queued release
  stays `Pending` (`MigrationQueued`), and an already-applied release stays
  `Applied`. The catalogue-archiving step may still update `status.archiveError`.
  While a Job is already `Running`, a temporary `tagFrom` or `migrationTagFrom`
  resolution error (missing ConfigMap, missing/empty key) never moves the
  release out of `Running`: the controller keeps observing the active
  `status.attempt` Job, keeps the deletion finalizer armed, and starts no
  second Job. Once the ConfigMap is restored, a changed desired state starts
  only after the old Job reaches a terminal state.
- **A stuck pod is `Running`, not `Pending`.** Image-pull failures and
  unschedulable pods keep the phase `Running` and refine the reason to
  `ImagePullError` or `SchedulingStalled`.
- **Long-running migrations are reported, not killed.** After 30 minutes the
  reason becomes `MigrationRunningLong`; nothing is terminated unless you
  explicitly set `spec.jobActiveDeadlineSeconds` (which yields
  `MigrationTimeout` when exceeded).
- **Deletion sets `Reason=DeletionPending`.** The phase itself is not rewritten
  while the finalizer waits for the active Job (see below).

## Last successful result vs `status.attempt`

Desired inputs and observed runs are deliberately separated:

- **Last-success fields:** `status.currentTag`,
  `status.currentMigrationTag`, and `status.migrationsHash` are updated **only
  when a Job completes successfully**. A failed run leaves them pointing at the
  last applied schema. `status.migrationsHash` also selects which archived
  catalogue ConfigMap is mounted at `/work/history` for the next run (the CLI
  finds `/work/history` by default; the Operator passes no `--history-dir`
  argument); `historyLimit` and `catalogueTTLSeconds` never evict the archive
  matching the last successful hash. `status.archiveError` records
  catalogue-archive failures without blocking the migration itself.
- **Observed run snapshot:** `status.attempt` stores the immutable inputs that
  named and built the active (or most recently finished) Job:
  `tag`, `migrationTag`, `migrationsHash`, `deployId`, `migraineImage`,
  `jobName`, and `jobUID`. `status.jobName` and `status.observedJobUID` mirror
  the active attempt for compatibility with pre-`attempt` releases.
- **Failed-run no-retry guard:** an unchanged `Failed` release with reason
  `MigrationFailed` is compared against `status.attempt`, not against
  last-success fields. The controller neither re-adopts the same failed Job nor
  enters a `Running`/`Failed` hot loop. If the recorded Job is `NotFound` or its
  name now resolves to a Job with a different UID, the controller increments
  `migraine_release_recovery_total{namespace, name}` and enters the normal
  Job-creation path. It creates a fresh Job when the deterministic name is
  free; if a replacement Job already occupies that name, the replacement is
  adopted (and its new UID recorded) only after passing the same owner-UID and
  full run-fingerprint check as any other `AlreadyExists` Job. Otherwise the
  reconcile fails closed with `MigrationJobReplaced`.

### Desired state changes while a Job is `Running`

1. The active Job is **never interrupted** by a spec or ConfigMap edit.
2. Its eventual result is recorded against `status.attempt` — the old inputs —
   never against the newer desired state.
3. If the Job succeeded and desired inputs now differ, the last-success fields
   advance to the old attempt's values, and the release transitions to
   `Pending` (`Reason=MigrationQueued`). On the next reconcile the controller
   creates the new Job, so parallel migrations for one release are impossible.
4. `status.lastTransitionTime` changes only when `status.phase` actually
   changes; condition `lastTransitionTime` is preserved across periodic
   10-second status refreshes when `status`, `reason`, and `message` are
   unchanged.

## Job identity, adoption, and catalogue validation

- **Job naming:** the Job name mixes the release name with
  `tag | migrationTag | migrationsHash | deployId | migraineImage`. The full
  fingerprint is stored in the Job annotation
  `migraine.gorangers.dev/run-fingerprint` so a short-name collision can never
  silently adopt a different run.
- **Adoption vs UID replacement:** on `AlreadyExists` during Job creation, the
  controller adopts a Job (including a replacement Job encountered during
  Failed recovery) only if its controller `ownerReference` matches this
  release's UID (accepting `v1`, `v1alpha1`, and `v1beta1` owner versions so
  Jobs created by `v1.6.0` remain adoptable) **and** the run-fingerprint
  annotation matches. The replacement's new UID is then recorded in
  `status.attempt.jobUID` and `status.observedJobUID`. An owner or fingerprint
  mismatch sets `Ready=False`, reason `MigrationJobReplaced`, and fails closed.
  Separately, **while a release is `Running`**, a live Job whose name matches
  `status.attempt.jobName` but whose UID differs from `status.observedJobUID`
  is never adopted or allowed to write an outcome: `reconcileRunningJob`
  immediately fails closed with `MigrationJobReplaced` without entering the
  Failed-recovery path.
- **ConfigMap source safety and per-attempt snapshots:** a `source.configMapRef`
  catalogue (`migrations.tar.b64`) is read once per run, and that exact payload
  is hashed (`migrationsHash`), validated, and used for both the history
  archive and the migration Job. Only regular files and directories with clean
  relative paths are accepted; absolute paths, `..` traversal, backslashes,
  symlinks, hardlinks, and device/FIFO entries are rejected up front. Before
  creating a Job, the controller writes the validated bytes to an owned,
  immutable per-attempt snapshot ConfigMap (`<jobName>-source`, independent of
  `historyLimit`) and mounts that snapshot rather than the mutable source.
  Snapshot creation and post-crash adoption are deterministic and verify the
  release owner UID, full run fingerprint, `immutable=true`, and exact payload.
  Superseded snapshots are pruned when a subsequent attempt starts, and source
  edits after Job creation never change the bytes the Pod extracts.

## Deploy ID (`spec.deployIdFrom`)

Re-running an older CI pipeline for a rollback reuses the same `tag`,
`migrationTag`, and `migrationsHash` as the earlier baseline deploy. Without a
nonce, the deterministic Job name would collide with the baseline's completed
Job, which the operator would adopt as a no-op — leaving the database forward
of the desired state.

Point `spec.deployIdFrom.configMapKeyRef` at a per-deploy nonce (for example
`${CI_PIPELINE_ID}-${CI_JOB_ID}`). The nonce is mixed into the Job name hash and
recorded in `status.attempt.deployId`, forcing a fresh Job for every CI run.
Changes to `tagFrom`, `migrationTagFrom`, `deployIdFrom`, or
`source.configMapRef` ConfigMaps all enqueue a reconcile immediately.
`deployIdFrom` is optional: when unset or resolving to an empty value, the
operator hashes without a nonce (pre-v0.8.4 behavior).

## Strict CLI execution and `migraine repair`

The migration container runs non-interactively:

```text
migraine apply --yes -d /work/migrations [--tag <migrationTag>]
```

- **Strict integrity by default:** `apply` verifies every recorded file hash
  (`h2` SHA-256, plus legacy `h1` read compatibility), rejects missing or
  stale hashes, orphan files, missing files, and duplicate names before
  planning, and never rewrites `changelog.yml` during `apply`. Run
  `migraine fmt` in the service repository before building the image or
  ConfigMap artifact.
- **Rollback preflight:** `--tag <earlier-tag>` resolves every required `.down.sql`
  (reviewed archive from the default `/work/history` directory first, database
  snapshot second) before making the first change. Missing, empty, or
  comment-only DOWN files abort before the schema is touched.
- **Non-transactional failures and `migraine repair`:** for unwrapped SQL,
  migraine commits a marker to `migraine_repair_operations` before running the
  statement and deletes it only after revision bookkeeping succeeds. A crash or
  error leaves the marker behind, and subsequent `apply` runs refuse to plan
  (the Job fails with `MigrationFailed`). The operator never bypasses or
  auto-resolves this guard. Recover by:
  1. Checking `pg_stat_activity` for a still-running orphaned backend.
  2. Inspecting the database and listing markers with `migraine repair list`.
  3. Resolving each marker by UUID with `migraine repair resolve --id <uuid>
     --outcome completed|not-completed` (use `--yes` for non-interactive runs).
  4. Re-running the deploy; completed revisions are skipped.

## Deletion and force-delete risk

Every reconciled release carries the finalizer
`migraine.gorangers.dev/migration-protection`. Deleting a release whose
recorded `status.attempt` Job (or legacy `status.jobName`) is still active and
owned by that release is accepted by the API server but held with
`Ready=False`, reason `DeletionPending`; the Job keeps running and the delete
completes once the Job reaches a terminal state. The hold checks the actual
active owned Job rather than `status.phase` alone, so a transient resolution
error cannot release an in-flight migration. If the Job state cannot be read
due to an API error, deletion errs on the side of holding.

Annotating the release with `migraine.gorangers.dev/force-delete=true` releases
the finalizer immediately. Kubernetes then garbage-collects the Job and kills
`migraine` mid-apply — the exact partial-apply hazard the finalizer prevents.
Only the literal string `true` forces deletion; any other value fails closed.
After a forced delete, check `pg_stat_activity`, `migraine_revisions`, and
`migraine_repair_operations` before running anything else against that database.

## Compatibility and versioning policy

| Pair | Supported contract in this release |
|---|---|
| CRD `v1` ↔ `v1alpha1` / `v1beta1` | `migraine.gorangers.dev/v1` is the storage version and conversion hub. `v1alpha1` and `v1beta1` remain served spokes; conversion preserves every spec and status field, including explicit zero pointers and `status.attempt`. |
| Served-version deprecation | Dropping `v1alpha1` or `v1beta1` is reserved for a future major release; both are retained throughout the v1 line. New manifests should use `v1`. |
| Operator ↔ migraine CLI image | Set `spec.migraineImage` to a released CLI version (not a floating tag in production) that includes strict `apply` integrity and `migraine repair` support. Older CLI images still run, but strict hash enforcement and the repair journal are CLI-side guarantees. |
| Owner references ↔ `v1.6.0` Jobs | Jobs and archives created by `v1.6.0` (`v1alpha1` owner references) are adopted and archived safely after upgrading to the `v1` controller. |
| Kubernetes / PostgreSQL | Kubernetes 1.27+ (uses `batch.kubernetes.io/job-name` pod labels with legacy fallback); PostgreSQL versions supported by the selected migraine CLI image. |

## Guarantee-to-test evidence

Validated on 2026-12-17 against Operator `d25fdd8` and CLI `a7d1d4d`. Unit
and envtest rows run via `make test` (which also runs
`hack/test-kustomize.sh` and `hack/verify-docs.sh`); Kind rows run via
`make test-e2e` in an isolated Kind cluster (4 of 4 specs plus the joint
PostgreSQL smoke and apply/rollback/source workflows passed). Additional
webhook validation, archive retention/TTL, and failed-Job recovery tests are
covered by `make test`.

| ID | Contract | Limitations | Owner | Test command | Test name | Docs | Status |
|---|---|---|---|---|---|---|---|
| OP-RESTART-10 | Controller restart mid-run adopts the owned Job by full run fingerprint without duplicating it; missing Job is recreated; mismatched live UID fails closed | Requires matching owner UID and run-fingerprint annotation; real-PostgreSQL check is JOINT-RESTART-21 | migraine-operator | `go test ./internal/controller -run 'TestReconcile_RestartMidJob_\|TestReconcile_RaceStaleCache_AdoptsExistingJob\|TestReconcile_AdoptsJobWithMatchingOwnerAndFingerprint\|TestReconcile_RefusesAdoptionOn\|TestRunningJobReplacedUIDFailsClosed' -count=1` | `TestReconcile_RestartMidJob_AdoptsExistingJob`, `TestReconcile_RestartMidJob_RecreatesIfJobMissing`, `TestReconcile_RaceStaleCache_AdoptsExistingJob`, `TestReconcile_AdoptsJobWithMatchingOwnerAndFingerprint`, `TestRunningJobReplacedUIDFailsClosed` | [Job identity](#job-identity-adoption-and-catalogue-validation) | VERIFIED |
| OP-DESIRED-11 | Spec/ConfigMap edits never interrupt a `Running` Job; outcome binds to `status.attempt`; changed desired runs sequentially; Failed never overwrites last-success fields; immutable per-attempt source snapshot | Source edits after Job creation never change the mounted snapshot | migraine-operator | `go test ./internal/controller -run 'TestRunningJobCompletionUsesAttemptNotChangedDesired\|TestOldJobSuccessDoesNotMarkNewTagApplied\|TestChangedDesiredStartsAfterOldJobSuccess\|TestRunningDesiredChangeDoesNotDeleteJob\|TestFailedDoesNotReplaceLastSuccessfulCatalogue\|TestFailedChangedMigrationTagDoesNotLoop\|TestRunningTagFromResolutionErrorKeepsRunningAndQueuesChangedDesired\|TestReconcile_SourceMutationAtJobStartUsesValidatedBytes\|TestReconcile_ConfigMapSourceSnapshotIsImmutableAndMounted' -count=1` | `TestRunningJobCompletionUsesAttemptNotChangedDesired`, `TestOldJobSuccessDoesNotMarkNewTagApplied`, `TestChangedDesiredStartsAfterOldJobSuccess`, `TestRunningDesiredChangeDoesNotDeleteJob`, `TestFailedDoesNotReplaceLastSuccessfulCatalogue`, `TestFailedChangedMigrationTagDoesNotLoop`, `TestRunningTagFromResolutionErrorKeepsRunningAndQueuesChangedDesired`, `TestReconcile_SourceMutationAtJobStartUsesValidatedBytes`, `TestReconcile_ConfigMapSourceSnapshotIsImmutableAndMounted` | [Last success vs attempt](#last-successful-result-vs-statusattempt) | VERIFIED |
| OP-DELETE-12 | Finalizer holds deletion while the owned active Job runs (including during temporary tag resolution errors) and fails closed on API errors; only literal `force-delete=true` releases it | Forced delete can kill `migraine` mid-apply; inspect `pg_stat_activity`, `migraine_revisions`, and `migraine_repair_operations` | migraine-operator | `go test ./internal/controller -run 'TestReconcile_DeletionBlockedWhileMigrationRunning\|TestDeletionHoldDependsOnActiveOwnedJobNotPhase\|TestReconcile_ForceAnnotation\|TestFinalizer_HoldsDeletionForAttemptJobWhenLegacyJobNameDiffers' -count=1` | `TestReconcile_DeletionBlockedWhileMigrationRunning`, `TestDeletionHoldDependsOnActiveOwnedJobNotPhase`, `TestReconcile_ForceAnnotationReleasesStuckMigration`, `TestReconcile_ForceAnnotationFailsClosedOnJunkValue` | [Deletion and force-delete](#deletion-and-force-delete-risk) | VERIFIED |
| OP-CONV-13 | `v1` storage/hub conversion preserves every spec/status field, explicit zero pointers (`HistoryLimit`), `ArchiveError`, and `status.attempt` across `v1alpha1` and `v1beta1` | Alpha/beta remain served throughout the v1 line | migraine-operator | `go test ./api/v1alpha1 ./api/v1beta1 -run 'TestConvert_\|TestMigraineReleaseConversionRoundTrip' -count=1` | `TestConvert_v1alpha1_To_V1_RoundTrip`, `TestMigraineReleaseConversionRoundTrip`, `TestConvert_V1Beta1_V1_RoundTrip`, `TestConvert_V1Alpha1_V1_V1Beta1_CrossSpokeRoundTrip` | [Compatibility](#compatibility-and-versioning-policy) | VERIFIED |
| OP-HA-14 | Single elected leader; non-leader `webhookcert.Syncer` updates TLS/CA on every replica; concurrent TLS handshakes survive rotation; Kind verifies two-replica rotation and leader-loss survival | Real-PostgreSQL admission continuity under migration load is JOINT-HA-23 | migraine-operator | `go test ./internal/webhookcert ./internal/controller -run 'TestSyncer\|TestWriteCertFiles\|TestStoreConcurrentTLSHandshakesDuringRotation\|TestNonLeaderWebhookCertRotation' -count=1` + `make test-e2e KIND=./bin/kind` | `TestSyncerRotationUpdatesCertFiles`, `TestStoreConcurrentTLSHandshakesDuringRotation`, `TestNonLeaderWebhookCertRotation`, `e2e:should rotate webhook certificates on both replicas and survive leader loss without restart` | [Production guide](production.md#3-high-availability-and-webhook-certificate-rotation) | VERIFIED |
| OP-UPGRADE-15 | Upgrade from `v1.6.0` preserves alpha/beta Applied/Running/Failed resources, UIDs, finalizers, and in-flight Jobs without loss | Joint CLI tracking-schema upgrade on a live DB is JOINT-UPGRADE-22 | migraine-operator | `make test-e2e KIND=./bin/kind` + `go test ./internal/controller -run 'TestLegacyRunningJob' -count=1` | `e2e:upgrades v1alpha1/v1beta1 resources and an active migration to the v1 hub without state loss`, `TestLegacyRunningJobCompletion_ChangedDesiredDoesNotMarkNewTagApplied`, `TestLegacyRunningJobTerminal_MissingObservedUID_FailsClosed` | [Upgrade guide](upgrade.md#2-upgrade-crds-then-the-controller) | VERIFIED |
| OP-SEC-16 | Namespaced RBAC/cache scoping; restricted-PSA Jobs without SA token or `chmod 777`; DSN only via `SecretKeyRef`; tar traversal/symlink rejection | End-to-end DSN scan of collected Kind artifacts is JOINT-SECRETS-24 | migraine-operator | `go test ./cmd ./internal/controller -run 'TestNamespaced\|TestParseWatchNamespaces\|TestManagerOptionsWatchNamespaces\|TestJobSecurity_\|TestArchiveValidation' -count=1` + `make test-e2e KIND=./bin/kind` | `TestNamespacedWatchScope`, `TestNamespacedRBACRender`, `TestJobSecurity_PodAndContainerContexts`, `TestJobSecurity_DSNOnlyFromSecretRef`, `TestArchiveValidation`, `e2e:should run hardened image and ConfigMap migration jobs under restricted PSA` | [Production installation](production.md#2-choose-an-installation-mode-rbac) | VERIFIED |
| OP-OBS-17 | Phase metrics, Running elapsed seconds, recovery counter, `ImagePullError`/`SchedulingStalled`/`MigrationRunningLong` (>30 min, reported not killed)/`MigrationTimeout`; stable `lastTransitionTime` | No automatic kill without `spec.jobActiveDeadlineSeconds`; scale budgets are JOINT-PERF-25 | migraine-operator | `go test ./internal/controller -run 'TestReconcile_RunningMigrationExportsElapsedSeconds\|TestReconcile_CompletedMigrationClearsElapsedSeconds\|TestEarlyResolutionFailureUpdatesPhaseMetric\|TestClassifyRunningJob_\|TestReconcile_LongRunningMigrationIsReported\|TestLastTransitionTimeStableWithinSamePhase\|TestSetCondition_' -count=1` | `TestReconcile_RunningMigrationExportsElapsedSeconds`, `TestReconcile_CompletedMigrationClearsElapsedSeconds`, `TestEarlyResolutionFailureUpdatesPhaseMetric`, `TestClassifyRunningJob_ImagePullError`, `TestClassifyRunningJob_SchedulingStalled`, `TestReconcile_LongRunningMigrationIsReported`, `TestLastTransitionTimeStableWithinSamePhase` | [Troubleshooting](troubleshooting.md#metrics-and-alerts) | VERIFIED |

### Joint Kind + real PostgreSQL scenarios (not yet verified)

The Operator e2e suite retains fast stub-image lifecycle checks alongside the
real-PostgreSQL harness and normal-path apply/rollback/source workflows
(JOINT-HARNESS-18 and JOINT-FLOWS-19 are **VERIFIED**). The remaining joint
scenarios below stay **PENDING** and must not be treated as release evidence
until their tests land and pass in Joint Tasks 4–5:

| ID | Contract | Limitations | Owner | Test command | Test name | Docs | Status |
|---|---|---|---|---|---|---|---|
| JOINT-HARNESS-18 | Apply one revision against real PostgreSQL in Kind and verify the table plus `migraine_revisions` | Requires a pinned local CLI image (`MIGRAINE_CLI_ROOT` or pre-loaded image) and an isolated Kind cluster | migraine-operator | `make test-e2e E2E_FOCUS=TestHarnessAppliesOneRevision` | `e2e:TestHarnessAppliesOneRevision` | [Production guide](production.md) | VERIFIED |
| JOINT-FLOWS-19 | Fresh/no-op/sequential apply, rollback from history vs snapshot, mixed/empty DOWN refusal, unknown tag and catalogue mismatch refusal, image and ConfigMap sources against real schema; repeated rollback with a new deploy ID creates a new Job | Requires `historyLimit > 0` for history-sourced rollback (otherwise falls back to the recorded snapshot); rollback refusals leave the last successful tag and archive intact | migraine-operator | `make test-e2e E2E_FOCUS='Apply\|Rollback\|Sources\|Catalogue'` | `e2e:TestApplyFreshNoOpAndSequentialReleases`, `e2e:TestRollbackFromHistoryAndRepeatedDeploy`, `e2e:TestRollbackFromSnapshot`, `e2e:TestCatalogueRollbackRefusals`, `e2e:TestSourcesImageAndConfigMap` | [Strict CLI execution](#strict-cli-execution-and-migraine-repair) | VERIFIED |
| JOINT-FAULT-20 | Connection loss and non-transactional partial apply + `repair` against real PostgreSQL | Planned in Joint Task 4 | migraine-operator | `make test-e2e E2E_FOCUS='FaultInjection\|Recovery'` | `fault_injection_test.go`, `recovery_test.go` (Joint Task 4) | [Repair workflow](#strict-cli-execution-and-migraine-repair) | PENDING |
| JOINT-RESTART-21 | Operator crash after Job create, Job deletion, and desired change during real PostgreSQL runs without duplicate Jobs | Planned in Joint Task 4 | migraine-operator | `make test-e2e E2E_FOCUS='Recovery\|Finalizer'` | `recovery_test.go`, `finalizer_test.go` (Joint Task 4) | [Job identity](#job-identity-adoption-and-catalogue-validation) | PENDING |
| JOINT-UPGRADE-22 | Upgrade Operator `v1.6.0` + previous CLI tracking schema on an existing PostgreSQL database | Planned in Joint Task 4 | migraine-operator | `make test-e2e E2E_FOCUS='Upgrade'` | `upgrade_test.go` (Joint Task 4) | [Upgrade guide](upgrade.md) | PENDING |
| JOINT-HA-23 | HA admission/conversion during leader loss and certificate rotation with a live PostgreSQL migration | Planned in Joint Task 4 | migraine-operator | `make test-e2e E2E_FOCUS='HA'` | `ha_test.go` (Joint Task 4) | [Production guide](production.md#3-high-availability-and-webhook-certificate-rotation) | PENDING |
| JOINT-SECRETS-24 | DSN redaction across Pod args, logs, status, events, and collected failure artifacts | Planned in Joint Tasks 2–4 | migraine-operator | `make test-e2e` | DSN artifact scan in joint harness (Joint Tasks 2–4) | [Production guide](production.md) | PENDING |
| JOINT-PERF-25 | 100/500/1000-revision catalogue order and completeness; long-migration observability | Planned in Joint Task 5; budgets set after baseline | migraine-operator | `make test-e2e E2E_FOCUS='LargeCatalogue\|LongMigration'` | `TestLargeCataloguePreservesOrderAndCompleteness`, `TestLongMigrationKeepsRunningStatusObservable` (Joint Task 5) | [Capacity](capacity.md#what-was-measured) | PENDING |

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
  `sourceIdentity` (resolved image + path for image sources), `jobName`, and
  `jobUID`. `status.jobName` and `status.observedJobUID` mirror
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
  `tag | migrationTag | migrationsHash | deployId | migraineImage | sourceIdentity`.
  Changing `source.image` or `source.path` with the same deploy tag produces a
  new Job rather than a no-op. The full
  fingerprint is stored in the Job annotation
  `migraine.gorangers.dev/run-fingerprint` so a short-name collision can never
  silently adopt a different run.
- **Digest-pinned source:** `source.image` accepts a bare repository or a
  repository pinned by SHA-256. The digest participates in `sourceIdentity`.
  A legacy Applied status without an attempt cannot prove a pinned catalogue
  was applied, so first use of a digest with that status schedules a Job.
  Review the target schema before switching. Admission rejects invalid digest
  references; reconciliation also checks stored inputs before creating a Job.
- **Adoption vs UID replacement:** on `AlreadyExists` during Job creation, the
  controller adopts a Job (including a replacement Job encountered during
  Failed recovery) only if its controller `ownerReference` matches this
  release's UID (accepting `v1`, `v1alpha1`, and `v1beta1` owner versions so
  Jobs created by `v1.6.0` remain adoptable), the run-fingerprint annotation
  matches, **and** the expected Job/Pod execution specification matches
  (compared semantically on every controller-owned field so API-server
  defaults do not cause false mismatches, while altered commands, args,
  images, volumes, or security contexts fail closed). The replacement's new UID is then recorded in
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
`deployIdFrom` is optional: when unset, the operator hashes without a nonce
(pre-v0.8.4 behavior). Once configured, a ConfigMap read error or a missing
or empty key **fails closed**: the release transitions to `Failed` with
`Reason=ConfigMapNotFound`, preserves the existing `status.attempt` (including
a `Failed` run with a non-empty `deployId`), and never creates or retries a
Job without the nonce. A `Running` release keeps observing its active Job and
never re-creates a missing Job from an unresolved nonce.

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
| Served-version deprecation | Dropping `v1alpha1` or `v1beta1` is reserved for a future major release; both are retained throughout the Operator `v2` line, with validating/defaulting admission enforced on all three served versions. New manifests should use `v1`. |
| Operator ↔ migraine CLI image | Set `spec.migraineImage` to a released CLI version (not a floating tag in production) that includes strict `apply` integrity and `migraine repair` support. Older CLI images still run, but strict hash enforcement and the repair journal are CLI-side guarantees. |
| Owner references ↔ `v1.6.0` Jobs | Jobs and archives created by `v1.6.0` (`v1alpha1` owner references) are adopted and archived safely after upgrading to the `v1` controller. |
| Kubernetes / PostgreSQL | Kubernetes 1.27+ (uses `batch.kubernetes.io/job-name` pod labels with legacy fallback); PostgreSQL versions supported by the selected migraine CLI image. |

## Guarantee-to-test evidence

Re-validated during the final joint Gate E wave (2026-12-19) against CLI
`51962d1` and the Gate E Operator candidate. The current `Makefile` and
`test-e2e.yml` pin CLI `v2.0.0-rc.2` (`5f16242`). Unit and envtest rows run via `make test` (which also runs
`hack/test-kustomize.sh`, including served-version webhook rule checks, and
`hack/verify-docs.sh`); Kind rows run via `make test-e2e` in an isolated Kind
cluster covering the Ginkgo lifecycle/upgrade/webhook-rotation specs plus the
standalone PostgreSQL smoke, apply/rollback/source flows (including same-tag
image/path identity changes), admission validation/defaulting across `v1`,
`v1alpha1`, and `v1beta1`, fault injection + `repair`, crash/Job recovery,
finalizers, HA during a live migration, scale budgets, and the previous CLI
tracking-schema upgrade. Admission bridging, semantic Job-spec adoption, and
fail-closed `deployIdFrom` regressions are covered by `make test`.
Repository secret hygiene is gated separately by `make scan-secrets` and
`make test-gitleaks` (pinned Gitleaks `v8.30.1` over `--all` history and the
staged Git index blobs plus non-ignored untracked files, with redacted
JSON/SARIF reports and negative fixtures).

| ID | Contract | Limitations | Owner | Test command | Test name | Docs | Status |
|---|---|---|---|---|---|---|---|
| OP-RESTART-10 | Controller restart mid-run adopts the owned Job by owner UID, full run fingerprint, and semantic Job/Pod spec match (tolerating API-server defaults) without duplicating it; missing Job is recreated; altered spec or mismatched live UID fails closed | Requires matching owner UID, run-fingerprint annotation, and expected Job/Pod spec; real-PostgreSQL check is JOINT-RESTART-21 | migraine-operator | `go test ./internal/controller -run 'TestReconcile_RestartMidJob_\|TestReconcile_RaceStaleCache_AdoptsExistingJob\|TestReconcile_AdoptsJobWithMatchingOwnerAndFingerprint\|TestReconcile_RefusesAdoptionOn\|TestRunningJobReplacedUIDFailsClosed\|TestReconcile_AdoptsExpectedJobWithAPIServerDefaults' -count=1` | `TestReconcile_RestartMidJob_AdoptsExistingJob`, `TestReconcile_RestartMidJob_RecreatesIfJobMissing`, `TestReconcile_RaceStaleCache_AdoptsExistingJob`, `TestReconcile_AdoptsJobWithMatchingOwnerAndFingerprint`, `TestReconcile_RefusesAdoptionOnAlteredPodSpec`, `TestReconcile_AdoptsExpectedJobWithAPIServerDefaults`, `TestRunningJobReplacedUIDFailsClosed` | [Job identity](#job-identity-adoption-and-catalogue-validation) | VERIFIED |
| OP-DESIRED-11 | Spec/ConfigMap edits never interrupt a `Running` Job; outcome binds to `status.attempt` (including `sourceIdentity`); changed desired runs sequentially; Failed never overwrites last-success fields; immutable per-attempt source snapshot; configured `deployIdFrom` read error or missing/empty key fails closed (`Failed`/`ConfigMapNotFound`) preserving the Failed attempt without creating a Job | Source edits after Job creation never change the mounted snapshot | migraine-operator | `go test ./internal/controller -run 'TestRunningJobCompletionUsesAttemptNotChangedDesired\|TestOldJobSuccessDoesNotMarkNewTagApplied\|TestChangedDesiredStartsAfterOldJobSuccess\|TestRunningDesiredChangeDoesNotDeleteJob\|TestFailedDoesNotReplaceLastSuccessfulCatalogue\|TestFailedChangedMigrationTagDoesNotLoop\|TestRunningTagFromResolutionErrorKeepsRunningAndQueuesChangedDesired\|TestReconcile_SourceMutationAtJobStartUsesValidatedBytes\|TestReconcile_ConfigMapSourceSnapshotIsImmutableAndMounted\|TestResolveDeployID_FailsClosedOnMissingOrEmptyKey\|TestReconcile_FailedDeployIDConfigMapErrorOrEmptyKeyFailsClosed\|TestReconcile_RunningDeployIDResolutionFailureDoesNotRecreateDeletedJob\|TestReconcile_ImageSourceChangeWithSameTagCreatesNewJob\|TestReconcile_FailedImageSourceChangeCreatesNewJob' -count=1` | `TestRunningJobCompletionUsesAttemptNotChangedDesired`, `TestOldJobSuccessDoesNotMarkNewTagApplied`, `TestChangedDesiredStartsAfterOldJobSuccess`, `TestRunningDesiredChangeDoesNotDeleteJob`, `TestFailedDoesNotReplaceLastSuccessfulCatalogue`, `TestFailedChangedMigrationTagDoesNotLoop`, `TestRunningTagFromResolutionErrorKeepsRunningAndQueuesChangedDesired`, `TestReconcile_SourceMutationAtJobStartUsesValidatedBytes`, `TestReconcile_ConfigMapSourceSnapshotIsImmutableAndMounted`, `TestResolveDeployID_FailsClosedOnMissingOrEmptyKey`, `TestReconcile_FailedDeployIDConfigMapErrorOrEmptyKeyFailsClosed`, `TestReconcile_RunningDeployIDResolutionFailureDoesNotRecreateDeletedJob`, `TestReconcile_ImageSourceChangeWithSameTagCreatesNewJob`, `TestReconcile_FailedImageSourceChangeCreatesNewJob` | [Last success vs attempt](#last-successful-result-vs-statusattempt) | VERIFIED |
| OP-DELETE-12 | Finalizer holds deletion while the owned active Job runs (including during temporary tag resolution errors) and fails closed on API errors; only literal `force-delete=true` releases it | Forced delete can kill `migraine` mid-apply; inspect `pg_stat_activity`, `migraine_revisions`, and `migraine_repair_operations` | migraine-operator | `go test ./internal/controller -run 'TestReconcile_DeletionBlockedWhileMigrationRunning\|TestDeletionHoldDependsOnActiveOwnedJobNotPhase\|TestReconcile_ForceAnnotation\|TestFinalizer_HoldsDeletionForAttemptJobWhenLegacyJobNameDiffers' -count=1` | `TestReconcile_DeletionBlockedWhileMigrationRunning`, `TestDeletionHoldDependsOnActiveOwnedJobNotPhase`, `TestReconcile_ForceAnnotationReleasesStuckMigration`, `TestReconcile_ForceAnnotationFailsClosedOnJunkValue` | [Deletion and force-delete](#deletion-and-force-delete-risk) | VERIFIED |
| OP-CONV-13 | `v1` storage/hub conversion preserves every spec/status field, explicit zero pointers (`HistoryLimit`), `ArchiveError`, and `status.attempt` across `v1alpha1` and `v1beta1` | Alpha/beta remain served throughout the v1 line | migraine-operator | `go test ./api/v1alpha1 ./api/v1beta1 -run 'TestConvert_\|TestMigraineReleaseConversionRoundTrip' -count=1` | `TestConvert_v1alpha1_To_V1_RoundTrip`, `TestMigraineReleaseConversionRoundTrip`, `TestConvert_V1Beta1_V1_RoundTrip`, `TestConvert_V1Alpha1_V1_V1Beta1_CrossSpokeRoundTrip` | [Compatibility](#compatibility-and-versioning-policy) | VERIFIED |
| OP-HA-14 | Single elected leader; non-leader `webhookcert.Syncer` updates TLS/CA on every replica; concurrent TLS handshakes survive rotation; Kind verifies two-replica rotation and leader-loss survival | Real-PostgreSQL admission continuity under migration load is JOINT-HA-23 | migraine-operator | `go test ./internal/webhookcert ./internal/controller -run 'TestSyncer\|TestWriteCertFiles\|TestStoreConcurrentTLSHandshakesDuringRotation\|TestNonLeaderWebhookCertRotation' -count=1` + `make test-e2e KIND=./bin/kind` | `TestSyncerRotationUpdatesCertFiles`, `TestStoreConcurrentTLSHandshakesDuringRotation`, `TestNonLeaderWebhookCertRotation`, `e2e:should rotate webhook certificates on both replicas and survive leader loss without restart` | [Production guide](production.md#3-high-availability-and-webhook-certificate-rotation) | VERIFIED |
| OP-UPGRADE-15 | Upgrade from `v1.6.0` preserves alpha/beta Applied/Running/Failed resources, UIDs, finalizers, and in-flight Jobs without loss | Joint CLI tracking-schema upgrade on a live DB is JOINT-UPGRADE-22 | migraine-operator | `make test-e2e KIND=./bin/kind` + `go test ./internal/controller -run 'TestLegacyRunningJob' -count=1` | `e2e:upgrades v1alpha1/v1beta1 resources and an active migration to the v1 hub without state loss`, `TestLegacyRunningJobCompletion_ChangedDesiredDoesNotMarkNewTagApplied`, `TestLegacyRunningJobTerminal_MissingObservedUID_FailsClosed` | [Upgrade guide](upgrade.md#2-upgrade-crds-then-the-controller) | VERIFIED |
| OP-SEC-16 | Namespaced RBAC/cache scoping; restricted-PSA Jobs without SA token or `chmod 777`; DSN only via `SecretKeyRef`; tar traversal/symlink rejection | End-to-end DSN scan of collected Kind artifacts is JOINT-SECRETS-24 | migraine-operator | `go test ./cmd ./internal/controller -run 'TestNamespaced\|TestParseWatchNamespaces\|TestManagerOptionsWatchNamespaces\|TestJobSecurity_\|TestArchiveValidation' -count=1` + `make test-e2e KIND=./bin/kind` | `TestNamespacedWatchScope`, `TestNamespacedRBACRender`, `TestJobSecurity_PodAndContainerContexts`, `TestJobSecurity_DSNOnlyFromSecretRef`, `TestArchiveValidation`, `e2e:should run hardened image and ConfigMap migration jobs under restricted PSA` | [Production installation](production.md#2-choose-an-installation-mode-rbac) | VERIFIED |
| OP-OBS-17 | Phase metrics, Running elapsed seconds, recovery counter, `ImagePullError`/`SchedulingStalled`/`MigrationRunningLong` (>30 min, reported not killed)/`MigrationTimeout`; stable `lastTransitionTime` | No automatic kill without `spec.jobActiveDeadlineSeconds`; scale budgets are JOINT-PERF-25 | migraine-operator | `go test ./internal/controller -run 'TestReconcile_RunningMigrationExportsElapsedSeconds\|TestReconcile_CompletedMigrationClearsElapsedSeconds\|TestEarlyResolutionFailureUpdatesPhaseMetric\|TestClassifyRunningJob_\|TestReconcile_LongRunningMigrationIsReported\|TestLastTransitionTimeStableWithinSamePhase\|TestSetCondition_' -count=1` | `TestReconcile_RunningMigrationExportsElapsedSeconds`, `TestReconcile_CompletedMigrationClearsElapsedSeconds`, `TestEarlyResolutionFailureUpdatesPhaseMetric`, `TestClassifyRunningJob_ImagePullError`, `TestClassifyRunningJob_SchedulingStalled`, `TestReconcile_LongRunningMigrationIsReported`, `TestLastTransitionTimeStableWithinSamePhase` | [Troubleshooting](troubleshooting.md#metrics-and-alerts) | VERIFIED |

### Joint Kind + real PostgreSQL scenarios

The Operator e2e suite retains fast stub-image lifecycle checks alongside the
real-PostgreSQL harness and normal-path apply/rollback/source workflows
(JOINT-HARNESS-18 through JOINT-PERF-25 are **VERIFIED**; the 31-minute
`MigrationRunningLong` opt-in run is separated from the default 50-minute suite).

| ID | Contract | Limitations | Owner | Test command | Test name | Docs | Status |
|---|---|---|---|---|---|---|---|
| JOINT-HARNESS-18 | Apply one revision against real PostgreSQL in Kind and verify the table plus `migraine_revisions` | Requires a pinned local CLI image (`MIGRAINE_CLI_ROOT` or pre-loaded image) and an isolated Kind cluster | migraine-operator | `make test-e2e E2E_FOCUS=TestHarnessAppliesOneRevision` | `e2e:TestHarnessAppliesOneRevision` | [Production guide](production.md) | VERIFIED |
| JOINT-FLOWS-19 | Fresh/no-op/sequential apply, rollback from history vs snapshot, mixed/empty DOWN refusal, unknown tag and catalogue mismatch refusal, image and ConfigMap sources against real schema; same-tag image/path changes and repeated rollback with a new deploy ID create a new Job; admission/defaulting verified through `v1`, `v1alpha1`, and `v1beta1` | Requires `historyLimit > 0` for history-sourced rollback (otherwise falls back to the recorded snapshot); rollback refusals leave the last successful tag and archive intact | migraine-operator | `make test-e2e E2E_FOCUS='Apply\|Rollback\|Sources\|Catalogue\|Admission'` | `e2e:TestApplyFreshNoOpAndSequentialReleases`, `e2e:TestRollbackFromHistoryAndRepeatedDeploy`, `e2e:TestRollbackFromSnapshot`, `e2e:TestCatalogueRollbackRefusals`, `e2e:TestSourcesImageAndConfigMap`, `e2e:TestAdmissionValidatesAllServedVersions` | [Strict CLI execution](#strict-cli-execution-and-migraine-repair) | VERIFIED |
| JOINT-FAULT-20 | Connection loss before and after non-transactional UP (`CREATE INDEX CONCURRENTLY`) and after (`completed`) and before (`not-completed`) non-transactional DOWN (`DROP INDEX CONCURRENTLY`) against real PostgreSQL: `apply` is blocked, `migraine repair list` exposes the UUID marker, `not-completed`/`completed` reconcile the actual schema, and a subsequent normal apply safely resumes; transactional mid-set failure preserves the applied prefix and leaves no repair marker | Requires a dedicated `deployId` rotation for repeated rollback of the same tag; non-transactional SQL is never auto-replayed or auto-resolved by the operator | migraine, migraine-operator | `make test-e2e KIND=./bin/kind E2E_FOCUS='FaultInjection\|Recovery'` + `go test -tags=integration ./internal/usecases/apply -run TestApplyConnectionLossAroundNonTransactionalSQL -count=1` | `e2e:TestFaultInjectionNonTransactionalRecovery`, `e2e:TestRecoveryMidSetFailurePreservesPrefix`, `TestApplyConnectionLossAroundNonTransactionalSQL` | [Repair workflow](https://github.com/thegorangers/migraine/blob/master/docs/repair.md) | VERIFIED |
| JOINT-RESTART-21 | Operator leader-pod loss right after Job creation adopts the live Job by owner UID + run fingerprint without duplicating it; deleting a Running Job recreates it with a new UID; changing desired state during Running serializes the new release after the old Job completes; normal and mistyped force-delete holds protect the active Job, while literal `force-delete=true` releases it mid-apply | `Pending`/`MigrationQueued` between an old Job finishing and the next Job starting is a transient write and is not asserted by polling; forced delete can kill `migraine` mid-apply | migraine-operator | `make test-e2e KIND=./bin/kind E2E_FOCUS='Recovery\|Finalizer'` | `e2e:TestRecoveryOperatorCrashDeletedJobAndDesiredChange`, `e2e:TestFinalizerProtectsRunningMigrationAndForceDelete` | [Job identity](#job-identity-adoption-and-catalogue-validation) | VERIFIED |
| JOINT-UPGRADE-22 | Upgrade Operator `v1.6.0` → candidate across `v1alpha1`/`v1beta1` Applied/Running/Failed resources, plus upgrade of the previous CLI `v1.3.0` tracking schema on a live PostgreSQL DB: existing revision rows stay intact, the candidate CLI creates `migraine_repair_operations`, and a subsequent rollback resolves DOWN from history | The legacy `v1.3.0` catalogue omits top-level `version:` (tag supplied via `migrationTagFrom`); historical `v1.6.0` alpha→beta conversion loss of `historyLimit` cannot be reconstructed | migraine-operator | `make test-e2e KIND=./bin/kind MIGRAINE_CLI_ROOT=/path/to/migraine E2E_FOCUS='Upgrade\|upgrades'` | `e2e:upgrades v1alpha1/v1beta1 resources and an active migration to the v1 hub without state loss`, `e2e:TestUpgradePreviousCLITrackingSchema` | [Upgrade guide](upgrade.md#2-upgrade-crds-then-the-controller) | VERIFIED |
| JOINT-HA-23 | Two operator replicas keep admission/conversion available during webhook certificate rotation and leader-pod deletion while a real PostgreSQL migration is Running; the surviving replica does not restart and the in-flight Job keeps its UID without duplication | Cert rotation and leader deletion run sequentially within the migration window rather than at the exact same instant | migraine-operator | `make test-e2e KIND=./bin/kind E2E_FOCUS='HA'` | `e2e:TestHAAdmissionAndLeaderLossDuringMigration` | [Production guide](production.md#3-high-availability-and-webhook-certificate-rotation) | VERIFIED |
| JOINT-SECRETS-24 | DSN and password are absent from Pod args, migration/operator logs, release YAML/status, Kubernetes Events, and `repair list`/`repair resolve` output across normal, refusal, and failure-injection runs; raw failure diagnostics are written only to local `0600` files under the harness `TMPDIR` | Cluster-side collected Kind artifacts are limited to the raw release, Pod, Event, and log outputs scanned by `assertNoDSNLeak` | migraine-operator | `make test-e2e KIND=./bin/kind` | `e2e:TestFaultInjectionNonTransactionalRecovery`, `e2e:TestRecoveryOperatorCrashDeletedJobAndDesiredChange`, `e2e:TestFinalizerProtectsRunningMigrationAndForceDelete`, `e2e:TestHAAdmissionAndLeaderLossDuringMigration`, `e2e:TestUpgradePreviousCLITrackingSchema` | [Production guide](production.md#2-choose-an-installation-mode-rbac) | VERIFIED |
| JOINT-PERF-25 | 100/500/1000-revision catalogue order and completeness via ConfigMap (SSA, 100) and OCI image sources; three-run baseline with variance-derived duration and mean `MigraineRelease` reconcile-latency budgets (`controller_runtime_reconcile_time_seconds_sum/count`), fail-closed enforcement, negative budget sensitivity and three approved-budget confirmation runs; real 31-minute `MigrationRunningLong` (>30m) observability without kill, Job recreation or `startTime` mutation | 500/1000-revision base64 archives exceed the 1 MiB ConfigMap ceiling and require OCI images; 100-revision archives exceed the 256 KiB client-side `kubectl apply` annotation limit and use Server-Side Apply; only explicit `E2E_PERF_BUDGET_FILE=off` opts out of budget enforcement; the real 31-minute opt-in (`E2E_LONG_MIGRATION=1`, ~32.8 min) runs focused so the default 50-minute suite only runs the short Running probe | migraine, migraine-operator | `make test-e2e KIND=./bin/kind E2E_FOCUS='LargeCatalogue\|LongMigration'` + `make test-e2e KIND=./bin/kind E2E_LONG_MIGRATION=1 E2E_FOCUS=TestLongMigrationKeepsRunningStatusObservable` + `go test -tags=integration ./internal/usecases/apply -run 'TestApplyLargeCatalogue\|TestApplyAdvisoryLockWait' -count=1` | `e2e:TestLargeCataloguePreservesOrderAndCompleteness`, `e2e:TestLongMigrationKeepsRunningStatusObservable`, `TestApplyLargeCataloguePreservesOrderAndCompleteness`, `TestApplyAdvisoryLockWaitCompletesWithoutKill` | [Performance baseline](performance-baseline.md) | VERIFIED |

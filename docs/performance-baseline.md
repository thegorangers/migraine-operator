# Performance baseline: large catalogues and long-running migrations

> **Measurement record (historical commits):** the numbers below were captured
> on Operator commit `1b811f1` and migraine CLI commit `69d0d86`. The current
> Operator CI pins CLI `v2.0.0-rc.2` at commit `5f16242` (`Makefile`
> `MIGRAINE_CLI_REF`); re-run the same harness when changing the reconciler or
> CLI rather than treating these figures as a live benchmark of every commit.

This document records the measured baseline for `JOINT-PERF-25` (Joint Task 5)
and the variance-based regression budgets enforced by
`test/e2e/performance_test.go`. Budgets are derived from repeated runs on a
pinned environment; no production timeout or threshold was tuned to make a
single measurement pass.

## Pinned environment

- **Host:** 20-core Intel i9-13900H laptop, 14 GiB RAM, Docker 29.2.1.
- **Cluster:** Kind v0.30.0, Kubernetes `v1.34.0` (`kindest/node:v1.34.0`),
  isolated cluster per run with a dedicated `KUBECONFIG` file.
- **Database:** `postgres:16-alpine` per test namespace (requests `50m` CPU /
  `128Mi` memory, `EmptyDir` storage).
- **CLI under test:** `migraine` commit `69d0d863bb84f53da7178816b96ccc7587532fd6`
  (`migraine-e2e-cli:69d0d863`, statically linked against `alpine:3.21`).
- **Operator under test:** commit `1b811f1a6a80ac22aedf54ae2f16b82e689e3110`
  plus `test/e2e/performance_test.go`. Production `runningLongThreshold`
  remains the constant `30 * time.Minute` in
  `internal/controller/migrainerelease_controller.go`; no variable, ldflags
  override, or test hook was added.

## Synthetic workload and transport limits

Each revision `NNNN_scale_NNNN` inserts `(seq, revision_name)` into
`perf_scale_order` inside its own PostgreSQL transaction (revision `0001`
creates the table first). Verification checks:

1. every row `seq = 1..N` exists with no gaps or reordering;
2. all `N` active rows of `migraine_revisions` appear in exact changelog order
   with strictly increasing `created_at` and matching `h2:` checksums;
3. the migration Job logs exactly `N` `Migration applied successfully` lines.

### Why 500 and 1000 revisions use an OCI image source

`buildCatalogueArchive` packs an uncompressed tar (512-byte header + one 512-byte
block per file) and base64-encodes it:

| Revisions | Tar bytes | Base64 bytes | Transport | Additional Kubernetes limit observed |
|---:|---:|---:|---|---|
| 100 | 222,208 (217.0 KiB) | 296,280 (289.3 KiB) | ConfigMap (Server-Side Apply) + OCI image | Fits the 1 MiB ConfigMap limit, but exceeds the 256 KiB `kubectl.kubernetes.io/last-applied-configuration` annotation limit of client-side `kubectl apply`; the test uses `--server-side`. |
| 500 | 1,102,848 (1.05 MiB) | 1,470,464 (1.40 MiB) | OCI image (`copy-migrations` initContainer) | Exceeds the 1 MiB ConfigMap ceiling. |
| 1000 | 2,203,648 (2.10 MiB) | 2,938,200 (2.80 MiB) | OCI image (`copy-migrations` initContainer) | Exceeds the 1 MiB ConfigMap ceiling. |

## What is measured

`TestLargeCataloguePreservesOrderAndCompleteness` emits one `PERF_SCALE <json>`
record per case (`configmap-100`, `image-100`, `image-500`, `image-1000`):

- **End-to-end apply (`endToEndSec`):** wall clock from `kubectl apply` of the
  `MigraineRelease` until a fresh Job attempt reports `PhaseApplied`.
- **Job duration (`jobSec`):** `job.status.completionTime - job.status.startTime`.
- **Image build + Kind load (`imageBuildLoadMs`):** local `docker build` and
  `kind load docker-image` for the OCI catalogue image.
- **Post-apply Operator RSS (`managerRssMiB`):** `process_resident_memory_bytes`
  from the controller-runtime `/metrics` endpoint, read once after the release
  reaches `Applied` (enabled via a test-only patch of the Kind Deployment;
  production manifests keep metrics disabled). This is a post-apply RSS sample,
  **not** peak memory.
- **Post-apply PostgreSQL memory (`postgresRssMiB`):** cgroup v2
  `memory.current` (fallback to cgroup v1 `memory.usage_in_bytes`) read after
  `Applied`; likewise a post-apply RSS sample rather than a peak.
- **Reconciles, reconcile latency and API requests:** deltas of
  `controller_runtime_reconcile_total`, `controller_runtime_reconcile_time_seconds_sum`
  and `controller_runtime_reconcile_time_seconds_count` — all strictly filtered
  to `controller="migrainerelease"` (controller-runtime v0.23.3) — scraped
  before and after the apply. Mean reconcile latency is
  `1000 * Δsum / Δcount` in milliseconds. `rest_client_requests_total` carries
  no controller label, so it is a manager-wide upper bound that also includes
  background leader-election Lease renewals.
- **Fail-closed enforcement:** the budget gate runs in enforcement mode by
  default. Only an explicit `E2E_PERF_BUDGET_FILE=off` selects measurement-only
  mode; a missing or unreadable file, malformed JSON, a missing case, or a
  missing/nonpositive/non-finite duration or latency budget aborts the run.
  `TestPerfUnitBudgetFailClosed` covers deleted files, wrong paths, missing
  cases and invalid values.

### CLI integration benchmarks

In the CLI repository (`internal/usecases/apply/performance_integration_test.go`,
`//go:build integration`, testcontainers `postgres:16-alpine`):

```bash
go test -tags=integration -run TestApplyLargeCataloguePreservesOrderAndCompleteness ./internal/usecases/apply -v
go test -tags=integration -run TestApplyAdvisoryLockWaitCompletesWithoutKill ./internal/usecases/apply -v
go test -tags=integration -run '^$' -bench BenchmarkApplyLargeCatalogue -benchtime=3x ./internal/usecases/apply
```

`TestApplyLargeCataloguePreservesOrderAndCompleteness` resets the `public`
schema (`DROP SCHEMA public CASCADE; CREATE SCHEMA public`) before every
size so 100, 500 and 1000 are isolated **fresh-schema** applies rather than
mixing a fresh-schema 100 with incremental 500/1000 runs. Fresh-schema
testcontainers runs on the pinned host measured 160.8 ms (100), 2475.4 ms (500)
and 9161.6 ms (1000); the schema-reset `BenchmarkApplyLargeCatalogue`
(~195 ms / ~3.4 s / ~8.3 s per iteration) is consistent with those numbers.

`TestApplyAdvisoryLockWaitCompletesWithoutKill` holds the session advisory lock
`7392040847`, confirms a second `apply` is queued on the ungranted lock row in
`pg_locks`, releases the lock after 3 seconds, and verifies the waiter resumes
and applies the catalogue in order without being killed. (Note: for a 64-bit
`pg_advisory_lock(bigint)` PostgreSQL splits the key into `classid`/`objid` and
leaves `pg_locks.key` NULL.)

## Budget derivation and sensitivity

For each case and metric (end-to-end seconds, Job seconds, mean reconcile
latency ms) over the three baseline runs $x_1, x_2, x_3$:

- median $M = \mathrm{median}(x)$, $\mathrm{MAD} = \mathrm{median}(|x_i - M|)$,
  robust spread $\hat{\sigma} = 1.4826 \cdot \mathrm{MAD}$;
- duration budget $B = \lceil_{5\mathrm{s}}\bigl(\max(\max(x),\; 1.5 M) + 5\hat{\sigma}\bigr)$;
- mean reconcile latency budget uses the same formula rounded up to the next
  **5 ms** (`meanReconcileLatencyMs`).

$\max(\max(x), 1.5 M)$ keeps the budget above both the slowest observed run and
a 50% headroom over the median — a pure 25% floor proved too tight (5 s) when
integer-second Job timestamps had zero MAD; $5\hat{\sigma}$ adds five robust
standard deviations of observed noise. Budgets are stored in
`test/e2e/testdata/performance-budgets.json` and enforced by `assertPerfBudget`.
`E2E_PERF_BUDGET_OVERRIDE=<case>:<seconds>` injects an artificially small
end-to-end budget for negative sensitivity verification.

### Baseline results (Fix Round 1 runs `r1`, `r2`, `r3`)

All three runs passed every functional assertion: exact `1..N` row order, all
`N` active `migraine_revisions` in changelog order with advancing `created_at`
and matching `h2:` checksums, and `N` `Migration applied successfully` log lines.

| Case | End-to-end runs (s) | End-to-end median / spread / MAD | E2E budget | Job runs (s) | Job median / spread / MAD | Job budget |
|---|---|---|---|---|---|---|
| `configmap-100` | 10.32, 10.46, 12.55 | 10.46 s / [10.32, 12.55] / 0.14 s | 20 s | 9, 5, 5 | 5 s / [5, 9] / 0 s | 10 s |
| `image-100` | 4.26, 4.25, 4.23 | 4.25 s / [4.23, 4.26] / 0.01 s | 10 s | 4, 4, 4 | 4 s / [4, 4] / 0 s | 10 s |
| `image-500` | 8.39, 8.35, 8.33 | 8.35 s / [8.33, 8.39] / 0.02 s | 15 s | 7, 7, 7 | 7 s / [7, 7] / 0 s | 15 s |
| `image-1000` | 12.47, 14.54, 14.49 | 14.49 s / [12.47, 14.54] / 0.05 s | 25 s | 12, 12, 13 | 12 s / [12, 13] / 0 s | 20 s |

Mean `MigraineRelease` reconcile latency (`1000 * Δreconcile_time_seconds_sum / Δcount`,
filtered strictly to `controller="migrainerelease"`):

| Case | Mean reconcile latency runs (ms) | Median / spread / MAD | Latency budget |
|---|---|---|---|
| `configmap-100` | 56.43, 66.07, 62.43 | 62.43 ms / [56.43, 66.07] / 3.64 ms | 125 ms |
| `image-100` | 11.06, 11.73, 10.61 | 11.06 ms / [10.61, 11.73] / 0.45 ms | 20 ms |
| `image-500` | 11.08, 10.94, 9.53 | 10.94 ms / [9.53, 11.08] / 0.15 ms | 20 ms |
| `image-1000` | 12.03, 12.24, 11.79 | 12.03 ms / [11.79, 12.24] / 0.21 ms | 20 ms |

The higher `configmap-100` reconcile mean reflects the operator reading and
hashing the ~289 KiB base64 ConfigMap archive on reconcile; OCI-image sources
keep reconcile latency near 10–12 ms.

Secondary metrics (median across the three runs, range in parentheses). RSS
columns are **post-apply** readings taken after `Applied`, not peak memory:

| Case | Archive build (ms) | Image build + Kind load (ms) | Post-apply manager RSS (MiB) | Post-apply PostgreSQL RSS (MiB) | Reconciles | API requests |
|---|---|---|---|---|---|---|
| `configmap-100` | 1.96 (1.62–2.19) | — | 43.72 (42.14–45.06) | 70.49 (64.97–70.99) | 6 | 39 (24–40) |
| `image-100` | 2.49 (2.23–2.65) | 576.07 (552.75–1587.38) | 45.05 (42.58–46.06) | 70.57 (69.55–70.89) | 6 | 12 |
| `image-500` | 11.15 (6.30–13.02) | 680.50 (638.65–1843.43) | 43.10 (42.41–44.10) | 70.81 (70.59–71.25) | 8 | 17 |
| `image-1000` | 23.55 (21.97–24.39) | 827.96 (797.80–2217.74) | 43.10 (42.84–44.10) | 71.16 (70.15–71.39) | 8 | 22 |

### Negative budget sensitivity and fail-closed checks

- `TestPerfUnitBudgetFailClosed` verifies that deleted files, wrong paths,
  malformed JSON, missing required cases, and zero/negative/NaN budgets are
  rejected, while only explicit `E2E_PERF_BUDGET_FILE=off` opts out.
- Focused Kind runs against the committed budget gate (exit 2 in all three):
  - nonexistent `E2E_PERF_BUDGET_FILE` path → failed at load with
    `performance budget gate is fail-closed` before any migration ran;
  - budget file missing `image-500` → failed validation with
    `missing performance budget for required case image-500`;
  - `image-100.meanReconcileLatencyMs = 0.001` → applied cleanly, then failed
    the latency gate: `image-100 mean reconcile latency 34.81ms exceeded budget
    0.00ms`.
- `E2E_PERF_BUDGET_OVERRIDE='image-100:0.05'` → applied cleanly, then failed
  the duration gate: `image-100 end-to-end apply 8.38s exceeded budget 0.05s`.

### Approved-budget confirmation runs (Fix Round 1 runs `c1`, `c2`, `c3`)

Three consecutive runs of
`E2E_FOCUS='TestLargeCataloguePreservesOrderAndCompleteness|TestLongMigrationKeepsRunningStatusObservable'`
with the committed budget file all passed every functional, latency and
duration budget assertion:

| Run | Scale + short long-migration wall time | Mean reconcile latency range (ConfigMap-100 / OCI cases) | Result |
|---|---|---|---|
| `c1` | 281.39 s (`TestLongMigrationKeepsRunningStatusObservable` 82.30 s) | 64.39 ms / 11.57–12.30 ms | PASS |
| `c2` | 286.13 s (`TestLongMigrationKeepsRunningStatusObservable` 83.20 s) | 55.63 ms / 10.14–15.24 ms | PASS |
| `c3` | 279.27 s (`TestLongMigrationKeepsRunningStatusObservable` 82.55 s) | 64.49 ms / 11.50–12.69 ms | PASS |

### Full normal e2e suite (50-minute timeout check)

A full unfocused `make test-e2e` (all Ginkgo specs plus every standalone Go
e2e and unit test, with the default short long-migration probe) completed in
**1966.6 s (~32.8 minutes)**, comfortably inside the 50-minute `go test`
timeout. All four scale cases passed their duration and reconcile-latency
budgets inside that run (`configmap-100` 8.37 s / 62.0 ms; `image-100` 4.27 s /
14.37 ms; `image-500` 8.36 s / 10.36 ms; `image-1000` 14.54 s / 8.78 ms). The
only failure in that invocation was `TestUpgradePreviousCLITrackingSchema`'s
guard requiring `MIGRAINE_CLI_ROOT` to be set. A follow-up full run with
`MIGRAINE_CLI_ROOT` set was interrupted by host disk exhaustion
(`link: mapping output file failed: no space left on device` with <1 GB free
before cleanup); no unrelated Docker volumes, images or caches were pruned.

### Real 31-minute `MigrationRunningLong` evidence (opt-in run `r4c`)

Run with `E2E_LONG_MIGRATION=1 E2E_FOCUS='TestLongMigrationKeepsRunningStatusObservable'`:

- **Result:** PASS — `ok github.com/thegorangers/migraine-operator/test/e2e 1967.897s`
  (`TestLongMigrationKeepsRunningStatusObservable` 1967.89 s, ~32.8 minutes,
  inside the 50-minute focused timeout).
- **Observed transition:** `MigrationRunningLong observed after 30m11.298739642s
  on the unmodified Job startTime` (`Ready=False`, message `Migration Job
  long-migration-migrate-ffe72e3e21 has been running for over 30m0s...`).
- **Before the threshold:** every poll reported `Reason=MigrationRunning` with
  no `over 30m0s` message. Throughout all 31 minutes the Job kept the same UID
  and `status.startTime`, zero failed containers, and no deletion/recreation;
  after `pg_sleep(1860)` returned naturally the release transitioned to
  `Applied` with `long_running_probe` and revision `0001_slow_table` present.

Two earlier 31-minute attempts (`r2`, `r3`) already observed the live
`MigrationRunningLong` transition at 30m01s, but failed on test-side polling
races at the exact 30m boundary (a 15s sleep crossing the threshold and calling
`g.Expect` with the outer `FailNow` handler inside `Eventually` before the next
10s requeue). Both were fixed in the test only; the controller code and the
30-minute production constant were never changed.

## Long-running migration observability (`MigrationRunningLong`)

`runningLongThreshold` is a production constant of 30 minutes. Patching a live
Job's `status.startTime` is rejected by Kubernetes (`422 startTime cannot be
removed for unsuspended job`), and forging timestamps would invalidate the
evidence. Instead, `TestLongMigrationKeepsRunningStatusObservable` has two modes:

1. **Default (full 50-minute e2e suite):** runs a real `pg_sleep(20)` migration,
   verifies `PhaseRunning` with `Ready=False, Reason=MigrationRunning`, checks
   that `job.status.startTime` and Job UID stay unchanged with no forced kill,
   and confirms natural completion to `Applied`.
2. **Opt-in focused run (`E2E_LONG_MIGRATION=1`):** runs a real
   `SELECT pg_sleep(1860)` (31 minutes) against PostgreSQL. Throughout the wait
   the test polls the release and Job every 5–15 seconds, asserting the same
   Job UID and unmodified `status.startTime`, zero failed pods, and
   `Reason=MigrationRunning` before the 30-minute mark. After 30 minutes it
   requires `Ready=False, Reason=MigrationRunningLong` (message `... running
   for over 30m0s ...`) within 90 seconds, and then waits for the migration to
   finish naturally at ~31 minutes with `PhaseApplied` and the table present.

The opt-in run takes ~32 minutes end-to-end and fits the 50-minute `go test`
timeout when focused (`E2E_FOCUS='TestLongMigrationKeepsRunningStatusObservable'`),
while the default full suite is not extended by the 31-minute wait.

### Reproducing the focused runs

GitHub Actions uses `test/e2e/testdata/performance-budgets-ci.json` for shared
runners. The first full remote run measured image-source mean reconcile latency
of 20.38 ms against the local 20 ms budget, while schema and completeness checks
passed. The CI-only image latency budget is 35 ms, derived as 1.5 times that worst
observation and rounded up to 5 ms. Duration and ConfigMap budgets are unchanged.
Subsequent CI runs must recalibrate this file from observed shared-runner data;
the local 20-core baseline remains unchanged.

```bash
# Scale + short long-migration observability (fits the normal suite):
make test-e2e KIND=./bin/kind MIGRAINE_CLI_ROOT=/path/to/migraine \
  MIGRAINE_CLI_REF=69d0d863bb84f53da7178816b96ccc7587532fd6 \
  E2E_FOCUS='LargeCatalogue|LongMigration'

# Real 31-minute MigrationRunningLong evidence (dedicated KUBECONFIG if another
# Kind run is active on the same host):
E2E_LONG_MIGRATION=1 E2E_FOCUS='TestLongMigrationKeepsRunningStatusObservable' \
  make test-e2e KIND=./bin/kind MIGRAINE_CLI_ROOT=/path/to/migraine \
  MIGRAINE_CLI_REF=69d0d863bb84f53da7178816b96ccc7587532fd6
```

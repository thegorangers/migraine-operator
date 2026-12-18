# Performance baseline: large catalogues and long-running migrations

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
- **Operator Pod RSS (`managerRssMiB`):** `process_resident_memory_bytes` from
  the controller-runtime `/metrics` endpoint (enabled via a test-only patch of
  the Kind Deployment; production manifests keep metrics disabled).
- **PostgreSQL Pod memory (`postgresRssMiB`):** cgroup v2 `memory.current`
  (fallback to cgroup v1 `memory.usage_in_bytes`).
- **Reconciles and API requests:** deltas of `controller_runtime_reconcile_total`
  (`controller="migrainerelease"`) and `rest_client_requests_total` scraped
  before and after the apply. The latter covers all manager REST clients in
  the window, including background leader-election Lease renewals, so it is a
  conservative upper bound on migration-driven API traffic.

### CLI integration benchmarks

In the CLI repository (`internal/usecases/apply/performance_integration_test.go`,
`//go:build integration`, testcontainers `postgres:16-alpine`):

```bash
go test -tags=integration -run TestApplyLargeCataloguePreservesOrderAndCompleteness ./internal/usecases/apply -v
go test -tags=integration -run TestApplyAdvisoryLockWaitCompletesWithoutKill ./internal/usecases/apply -v
go test -tags=integration -run '^$' -bench BenchmarkApplyLargeCatalogue -benchtime=3x ./internal/usecases/apply
```

`TestApplyAdvisoryLockWaitCompletesWithoutKill` holds the session advisory lock
`7392040847`, confirms a second `apply` is queued on the ungranted lock row in
`pg_locks`, releases the lock after 3 seconds, and verifies the waiter resumes
and applies the catalogue in order without being killed. (Note: for a 64-bit
`pg_advisory_lock(bigint)` PostgreSQL splits the key into `classid`/`objid` and
leaves `pg_locks.key` NULL.)

## Budget derivation and sensitivity

For each case and duration metric over the three baseline runs $x_1, x_2, x_3$:

- median $M = \mathrm{median}(x)$, $\mathrm{MAD} = \mathrm{median}(|x_i - M|)$,
  robust spread $\hat{\sigma} = 1.4826 \cdot \mathrm{MAD}$;
- budget $B = \lceil_{5\mathrm{s}}\bigl(\max(\max(x),\; 1.5 M) + 5\hat{\sigma}\bigr)$.

$\max(\max(x), 1.5 M)$ keeps the budget above both the slowest observed run and
a 50% headroom over the median — a pure 25% floor proved too tight (5 s) when
integer-second Job timestamps had zero MAD; $5\hat{\sigma}$ adds five robust
standard deviations of observed noise, and rounding up to 5 seconds avoids false
millisecond precision. Budgets are stored in
`test/e2e/testdata/performance-budgets.json` and enforced by `assertPerfBudget`.
`E2E_PERF_BUDGET_FILE=off` runs measurement-only mode;
`E2E_PERF_BUDGET_OVERRIDE=<case>:<seconds>` injects an artificially small budget
for negative sensitivity verification.

### Baseline results (runs `r3`, `r4`, `r5`)

All three runs passed every functional assertion: exact `1..N` row order, all
`N` active `migraine_revisions` in changelog order with advancing `created_at`
and matching `h2:` checksums, and `N` `Migration applied successfully` log lines.

| Case | End-to-end runs (s) | End-to-end median / spread / MAD | End-to-end budget | Job runs (s) | Job median / spread / MAD | Job budget |
|---|---|---|---|---|---|---|
| `configmap-100` | 10.41, 10.46, 10.39 | 10.41 s / [10.39, 10.46] / 0.01 s | 20 s | 10, 5, 4 | 5 s / [4, 10] / 1 s | 20 s |
| `image-100` | 4.28, 4.23, 4.25 | 4.25 s / [4.23, 4.28] / 0.03 s | 10 s | 4, 4, 4 | 4 s / [4, 4] / 0 s | 10 s |
| `image-500` | 8.41, 8.36, 8.34 | 8.36 s / [8.34, 8.41] / 0.02 s | 15 s | 7, 7, 6 | 7 s / [6, 7] / 0 s | 15 s |
| `image-1000` | 14.53, 14.50, 14.53 | 14.53 s / [14.50, 14.53] / 0.00 s | 25 s | 13, 13, 13 | 13 s / [13, 13] / 0 s | 20 s |

Secondary metrics (median across the three runs, range in parentheses):

| Case | Archive build (ms) | Image build + Kind load (ms) | Manager RSS (MiB) | PostgreSQL RSS (MiB) | Reconciles | API requests |
|---|---|---|---|---|---|---|
| `configmap-100` | 1.95 (1.24–2.15) | — | 44.81 (43.14–45.10) | 70.36 (68.37–70.41) | 6 | 37 (25–40) |
| `image-100` | 1.82 (1.27–1.96) | 569.65 (569.41–1602.85) | 45.26 (43.48–45.29) | 68.66 (68.56–70.38) | 6 | 13 |
| `image-500` | 10.23 (6.74–11.81) | 674.39 (648.62–1672.36) | 43.92 (43.51–46.04) | 70.16 (68.27–70.21) | 8 | 17 (16–18) |
| `image-1000` | 20.47 (9.65–21.79) | 875.20 (820.36–1876.81) | 44.70 (44.45–45.09) | 70.99 (67.30–71.20) | 8 | 23 (22–23) |

### Negative budget sensitivity

With `E2E_PERF_BUDGET_OVERRIDE='image-100:0.05'` the focused run applied the
catalogue and passed every PostgreSQL/DSN assertion, then failed with exit 2:
`image-100 end-to-end apply 8.38s exceeded budget 0.05s`. This confirms the
budget gate fails on a real overrun rather than masking regressions.

### Approved-budget confirmation runs (runs `c1`, `c2`, `c3`)

Three consecutive runs of
`E2E_FOCUS='TestLargeCataloguePreservesOrderAndCompleteness|TestLongMigrationKeepsRunningStatusObservable'`
with the committed budget file all passed every functional and budget
assertion:

| Run | Scale + short long-migration wall time | Result |
|---|---|---|
| `c1` | 281.84 s (`TestLongMigrationKeepsRunningStatusObservable` 82.69 s) | PASS |
| `c2` | 281.63 s (`TestLongMigrationKeepsRunningStatusObservable` 82.49 s) | PASS |
| `c3` | 285.66 s (`TestLongMigrationKeepsRunningStatusObservable` 85.41 s) | PASS |

### Real 31-minute `MigrationRunningLong` evidence (opt-in run `r4c`)

Run with `E2E_LONG_MIGRATION=1 E2E_FOCUS='TestLongMigrationKeepsRunningStatusObservable'`:

- **Result:** PASS — `ok github.com/thegorangers/migraine-operator/test/e2e 1967.897s`
  (`TestLongMigrationKeepsRunningStatusObservable` 1967.89 s, ~32.8 minutes,
  inside the 40-minute focused timeout).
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

1. **Default (full 40-minute e2e suite):** runs a real `pg_sleep(20)` migration,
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

The opt-in run takes ~32 minutes end-to-end and fits the 40-minute `go test`
timeout when focused (`E2E_FOCUS='TestLongMigrationKeepsRunningStatusObservable'`),
while the default full suite is not extended by the 31-minute wait.

### Reproducing the focused runs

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

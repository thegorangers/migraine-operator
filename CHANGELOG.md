# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v0.10.0] - 2026-05-17

### Added

- **`Status.ObservedJobUID`** (additive `v1alpha1` field, `types.UID`) — UID-based Job liveness. Distinguishes "Job same as the one I created" from "Job replaced via name-collision race."
  - **Backward compat:** MigraineReleases created before v0.10.0 have `ObservedJobUID == ""` until they reconcile once on the new controller. During that window, recovery falls back to name-only matching (sufficient for the common `kubectl delete job` case). After the first reconcile populates the field, UID-mismatch detection becomes active.
- **Three new `status.conditions[].reason` values** for `Ready=False` while Running:
  - `ImagePullError` — pod waiting on `ImagePullBackOff` / `ErrImagePull` / `RegistryUnavailable` (main or init container).
  - `SchedulingStalled` — Pending pod with no container statuses populated for >5 min (scheduling failures, NodeAffinity, resource starvation).
  - `MigrationTimeout` — Job past `activeDeadlineSeconds` but not yet Complete/Failed.
- **Prometheus counter** `migraine_release_recovery_total{namespace, name}` — incremented in the Failed-state recovery branch. Exposed via the controller-runtime metrics endpoint.
- **CRD `printcolumn`** `Reason` — `kubectl get migrainerelease` now shows the failure reason inline (alongside the existing Tag/Current/Phase/Age columns).

### Fixed

- **Failed-state stuck-forever bug.** When a `Failed`-phase MigraineRelease's Job was manually deleted (e.g. by an operator cleaning up after fixing an external dependency like a missing pull-secret), the reconciler used to no-op forever until `tag` / `migrationTag` / `migrationsHash` changed. The recovery branch now re-creates the Job whenever the recorded `JobName` is `NotFound` in the cluster, or whenever a live Job by that name has a UID differing from `Status.ObservedJobUID` (name-collision race). Existing skip-if-unchanged semantics are preserved when the Job is alive.

### Internal

- New `pod_inspect.go` helpers: `podImagePullStuck`, `podSchedulingStalled`, `jobPastDeadline`. All exercised by `pod_inspect_test.go` (8 test cases).
- New `classify_test.go` (5 test cases) covering the four reason branches + legacy `job-name` label fallback.
- New `metrics.go` — Prometheus collector registration.
- Pod listing prefers modern `batch.kubernetes.io/job-name` label (k8s ≥1.27); falls back to legacy `job-name` for older clusters.

### RBAC

- Operator ClusterRole now also grants `pods` get/list/watch (cluster-scoped, consistent with existing jobs/secrets/configmaps access). Required by the pod-state reason classifier.

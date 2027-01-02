# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Pin migration catalogue images by digest.** Set `spec.source.image` to
  `repository@sha256:<64 lowercase hex digits>` to use that exact image.
  A bare repository still uses the resolved tag. Both forms require `spec.tag`
  or `spec.tagFrom` for release identity. Changing the digest queues a new
  migration Job even when the tag stays the same. If a Job is running, the
  Operator waits for it to finish before starting the next one.
- **CRD `migraine.gorangers.dev/v1` storage version and conversion hub.**
  `api/v1` is now the storage version and conversion hub for `MigraineRelease`;
  `v1alpha1` and `v1beta1` remain served and round-trip through `/convert`
  without losing spec or status fields, including explicit zero values
  (`historyLimit: 0`, `jobTTLSecondsAfterFinished: 0`) and `status.attempt`.
  Controller, defaulting/validating webhooks, and the scheme now use `api/v1`.
  Switching the CRD storage version requires a **major** release under the
  published semver policy in `RELEASE.md`; the candidate will be tagged
  `v2.0.0-rc.1` (stable `v2.0.0`), with upgrade from `v1.6.0` verified.
- **Immutable migration attempts and validated source snapshots.** Every run
  records an immutable `status.attempt` input snapshot and full run
  fingerprint; source archives/ConfigMaps are validated against the expected
  content before a Job adopts them, and in-flight Jobs keep their original
  observed inputs if desired state changes.
- **Least-privilege namespaced installation.** `make deploy-namespaced
  WATCH_NAMESPACES=...` and `config/components/namespaced` restrict informer
  caches/watches to the watched namespaces, render namespace-scoped
  `Role`/`RoleBinding` working permissions there, and reduce the manager
  ClusterRole to CRD and webhook-configuration rules only (no Secret reads).
- **Per-replica HA webhook certificate rotation.** All manager replicas rotate
  webhook certificates through a transactional, snapshot-served cert syncer
  (`internal/webhookcert`), avoiding webhook outages during leader failover
  or rolling updates.
- **Pre-publication release-candidate verification.** `make release-dry-run`
  and `hack/verify-release-candidate.sh` build both images (`migraine-operator`
  and `migrainectl`) and the `migrainectl` archive from a clean source archive,
  generate SPDX SBOMs and SLSA provenance, sign checksums/SBOMs/provenance, and
  verify the candidate in an isolated Kind cluster without pushing anything.
  CI gates releases on this check plus govulncheck and Trivy (`fs` and built
  image scans), and pins the distroless base image by digest.
- **Post-release signature verification.** `release-verify.yml` runs after
  every successful Release — including release candidates — and cryptographically
  verifies the cosign keyless signature, SLSA v1 provenance attestation, and
  SPDX SBOM attestation (matching the release SBOM asset and subject digest)
  on both the operator and migrainectl images, plus the signed `checksums.txt`.
  The `release-bundle` job now publishes the digest-pinned `install.yaml` and
  SBOM assets to the GitHub release.
- **Compatibility policy and clean-room operations docs.** Added
  `docs/compatibility.md` (CLI ↔ Operator ↔ CRD `v1` ↔ Kubernetes/PostgreSQL
  matrix, semver and support windows, backup boundary) and expanded the
  install/upgrade/troubleshooting guides with ConfigMap archive packaging,
  local Kind image loading, and least-privilege namespaced RBAC verification.

### Changed

- **Migration Pod and RBAC hardening.** Migration Jobs run with
  `runAsNonRoot`, `readOnlyRootFilesystem`, `allowPrivilegeEscalation: false`,
  all Linux capabilities dropped, `seccompProfile: RuntimeDefault`, and
  `automountServiceAccountToken: false`; EmptyDir root `chmod` is skipped.
  Failed release conditions and test output redact sensitive values.
- **Scale and performance verification.** Added real-PostgreSQL Kind e2e for
  100/500/1000-revision catalogues, long-running migrations (`RunningLong`),
  fail-closed latency budgets, and upgrade/fault-injection recovery coverage.

### Fixed

- **Reconcile state machine and legacy upgrade recovery.** Failed or early
  config/tag errors keep accurate phases and preserve the last successful
  fields; a verified terminal legacy (`v1.6.0`) Job is deleted before retrying
  desired state, replaced Job UIDs fail closed, and recovery from early config
  errors works after a prior success.
- **Tag names no longer reach a shell uninterpolated in the release-verify
  workflow.** Git ref names are passed through `env:` and validated against a
  strict semver shape before use in shell commands.
- **Local Kind smoke run for unpublished candidates.** The candidate smoke
  script runs the tarball-loaded immutable tag (a Docker-archive import
  re-serializes the manifest digest, and a private registry rejects anonymous
  pulls by digest) while still asserting that the rendered bundle pins the
  exact verified `@sha256:` candidate digest.
- **A release candidate no longer moves `:latest`.** Both image builds add
  `latest` only when the version has no hyphen, and the GitHub Release is
  marked `prerelease` for hyphenated tags, so an RC never becomes the default
  install.
- **CLI compatibility.** Kind and PostgreSQL tests build Migraine CLI
  `v2.0.0-rc.2` from public commit `5f16242` without a personal access token.
- **Job adoption during upgrades.** The controller treats an omitted ConfigMap
  volume mode and the Kubernetes default `0644` as equivalent. It still rejects
  a changed mode or a different ConfigMap.
- **Build requirements.** Building from source requires Go 1.27 or later.
  The preferred toolchain is Go 1.27.5. The Operator uses controller-runtime
  `v0.25.3` with Kubernetes modules `v0.37.4`.
- **Release verification.** Maintainers can run `Release verify` from `main`
  for an existing release tag without republishing it. The workflow checks
  both image digests and verifies the Operator digest in `install.yaml`.
- **Public-readiness documentation and licensing.** Corrected support-window
  and asset-version references for the `v2.0.0-rc.1` candidate across
  `SECURITY.md`, `README.md`, `RELEASE.md`, `ROADMAP.md`, and `docs/`; removed
  broken links to internal design notes; documented `migrainectl` archive
  naming and pre-apply `install.yaml` verification; marked historical
  migration/performance guides; and added the canonical Apache-2.0 `LICENSE`
  file matching the existing source headers and OCI image labels.

### Security

- **Least-privilege webhook RBAC and rendered-manifest Trivy scanning.**
  Admission webhook-configuration `update`/`patch` permissions are now split
  from cert-controller's informer `list`/`watch` and restricted via
  `resourceNames` to the two operator-owned webhook configurations in both
  cluster-wide and namespaced modes. CI scans rendered Kustomize overlays and
  the `Dockerfile` with Trivy instead of standalone patch fragments, using a
  narrow, expiring (`2027-01-18`) Rego `--ignore-policy` for the Trivy v0.70.0
  `KSV-0114` `resourceNames` blind spot; `make test-trivy` verifies other
  ClusterRoles and findings remain fatal.
- **Full-history and current-tree secret scanning.** Integrated pinned,
  SHA-256-checksum-verified Gitleaks `v8.30.1` (official CLI, no Gitleaks
  Action license dependency) via `make scan-secrets` and
  `.github/workflows/gitleaks.yml` (`fetch-depth: 0`, `--redact=100` JSON and
  SARIF artifacts uploaded on every outcome). Scans fail closed on PRs, pushes
  to `main`, and release-candidate verification. `make test-gitleaks` (also run
  by `make test`) proves detection of history-only, working-tree, and staged
  leaks and verifies reports never contain the raw token. No `.gitleaksignore`
  or allowlist suppressions are configured.
- **Release bundle pins the exact single-`@` operator image reference.** The
  `release` job exports the full `ko` stdout reference (`repo@sha256:<index-digest>`)
  as `operator_image_ref` / `OPERATOR_IMAGE_REF`, and `release-bundle` plus
  `make release-dry-run` render through `hack/render-release-bundle.sh`
  (`make build-installer IMG="$OPERATOR_IMAGE_REF"`) instead of prepending the
  repository a second time. Doubled prefixes and bare digests are rejected.

## [v1.6.0] - 2026-09-04

### Added

- **Archived catalogues can be bounded by age, not just by count.**
  `spec.catalogueTTLSeconds` evicts archives older than the given age. It
  closes a gap `historyLimit` cannot: the count limit only trips when a new
  archive arrives, so a service that stops deploying keeps whatever it had
  indefinitely.

  Unset by default, deliberately — a default would silently discard the down
  migrations of a service that deploys rarely, and the first anyone would learn
  of it is a rollback with nothing to read. The two bounds are independent:
  whichever would remove an archive first does.

  The archive matching `status.migrationsHash` is exempt from both. It is the
  down migrations for the schema in the database right now, and after a
  rollback it is often the oldest object in the set.

  The `ownerReference` on the release was already there and is unchanged:
  deleting a release collects its archives. It bounds nothing while the release
  is alive, which is what these two limits are for.

### Fixed

- **The metrics manifests described a service the operator does not run.** The
  manager serves `/metrics` over plain HTTP — it builds its metrics server with
  controller-runtime's defaults and never enables `SecureServing` or an
  authn/authz filter; the flag's own help says so. The manifests meanwhile
  configured `:8443`, a port named `https`, and a ServiceMonitor with
  `scheme: https`, a bearer token and `insecureSkipVerify: true`. Anyone who
  enabled the Prometheus overlay would have had Prometheus open a TLS handshake
  against an HTTP listener, and every scrape would have failed.

  That `insecureSkipVerify: true` was not weak security, it was decoration on a
  mismatch, and the `TODO(user)` above it pointed at a cert-manager patch for a
  mode this operator does not run. Manifests now match the code: `:8080`, a port
  named `metrics`, and a ServiceMonitor with no scheme, token or TLS block. The
  NetworkPolicy moves to the same port.

  `config/prometheus/monitor_tls_patch.yaml` and
  `config/default/cert_metrics_manager_patch.yaml` are removed along with the
  commented cert-manager wiring for metrics certificates — all of it belonged to
  the unused mode.

  Access control is the NetworkPolicy, which admits only namespaces labelled
  `metrics: enabled`. `docs/troubleshooting.md` records that this is deliberate,
  and names the two cases where it is not enough: a CNI that does not enforce
  NetworkPolicy, and a policy requiring encryption in transit — where the answer
  is a service mesh, not a certificate for the operator to manage.

### Changed

- **CI fails when the generated manifests fall behind the code they come
  from.** `config/crd`, `config/rbac` and `config/webhook` are generated from
  the kubebuilder markers, and `api/*/zz_generated.deepcopy.go` from the types.
  All four are committed, so all four can drift — a marker edited without a
  regeneration ships RBAC that does not match what the controller asks for.
  The workflow now regenerates and fails on any difference, the same check that
  already guards the sqlc output in the migraine repository.

  `go mod tidy` becomes a gate here too. It ran and the job moved on, which
  proves nothing; it now fails on the diff.

- **A broken release backs off instead of polling every ten seconds forever.**
  Every failure branch returned `ctrl.Result{RequeueAfter: 10s}, nil`. Because
  the error was not returned, controller-runtime's rate limiter never engaged:
  a release that could not resolve its tag re-read its Secret and its
  ConfigMaps six times a minute, indefinitely, and the load was linear in the
  number of broken releases.

  Failures that are failures — tag resolution, computing the migrations hash —
  now return the error and let the workqueue back the retries off. Failures
  that are not failures do not retry at all: an empty `migrationTag` means CI
  has not written the key yet, and the operator already watches those
  ConfigMaps, so the write is what resumes the release.

  The two remaining timers stay, and now say why in the code: a Job in flight
  is polled because the running-long reason and the elapsed-seconds gauge are
  only refreshed on a tick.

  `MigrationTagEmpty` becomes a constant alongside the other reasons instead of
  a bare string in the reconciler.

- **The manager's resource numbers are measured rather than scaffolded.** They
  were kubebuilder's defaults, `TODO(user)` comment included: requests
  10m/64Mi, limits 500m/128Mi.

  Resident memory is dominated by the informer caches and grows with the number
  of MigraineReleases and the Jobs and Pods they own — about 22Mi with none,
  38Mi at 250, and past 128Mi at 500, still climbing when the run ended. A mass
  delete adds roughly 40% on top of steady state. The memory limit moves to
  512Mi, about four times the 500-release figure, because an OOMKill here stops
  reconciling every release in the cluster.

  The CPU limit is removed rather than raised. A burst creating 500 releases
  averaged 181m against the old 500m ceiling, and the manager serves the
  conversion and validating webhooks — throttling those does not slow a
  reconcile, it fails an admission request. Requests become 50m/128Mi.

  Method, numbers and reproduction steps are in `docs/capacity.md`, so the
  figures can be re-derived when the reconciler's watches change.

### Added

- **Migrations are now observable, and the operator ships its own alerts.** The
  only custom metric was a counter of Job re-creations: "this migration has
  been running for forty minutes" could not be expressed as a query, so the
  only detector for the failure that matters most was a person noticing. Four
  metrics, labelled by namespace and release:

  | Metric | Type | What it answers |
  |---|---|---|
  | `migraine_release_phase` | gauge | Which phase is this release in right now |
  | `migraine_release_migration_running_seconds` | gauge | How long has the current migration been going |
  | `migraine_release_migration_total` | counter | How often do migrations succeed and fail here |
  | `migraine_release_migration_duration_seconds` | histogram | How long do migrations take |

  `migraine_release_phase` sets exactly one phase to 1 and clears the rest, so
  a rule like "Failed for 15m" cannot fire on a release that has since
  recovered. The running-seconds gauge is reset to 0 the moment a Job reaches a
  terminal state — a gauge left at its last value keeps an alert firing
  forever. Every series for a release is dropped when its finalizer is
  released, so nothing outlives the object it describes.

  `config/prometheus/alerts.yaml` ships a `PrometheusRule` with five alerts —
  migration stuck, migration failed, release stuck Pending, recovery churn, and
  operator not scraped — each carrying a `runbook_url` into
  `docs/troubleshooting.md`. It renders through the existing
  `config/prometheus` kustomization alongside the ServiceMonitor.

- **A migration that will not finish now becomes visible, and can be bounded.**
  A migration blocked on a database lock ran indefinitely and the only detector
  was a person noticing. Two changes, deliberately separate:

  A Job still running after 30 minutes is now reported as `Ready=False` with
  reason `MigrationRunningLong`, naming the Job and pointing at
  `pg_stat_activity`. Nothing is terminated — the migration keeps running.
  Reporting is on for every release, because noticing a wedged migration should
  not require a decision in advance.

  `spec.jobActiveDeadlineSeconds` bounds how long a migration may run before
  Kubernetes terminates it. It is unset by default and stays that way:
  terminating a migration partway through leaves the database wherever the
  interrupted transaction stopped, so a deadline that is merely too short
  causes the damage it was meant to prevent.

### Fixed

- **`MigrationTimeout` was unreachable.** `jobPastDeadline` has existed since
  v0.10.0 and the reconciler called it, but no field ever set the Job's
  `activeDeadlineSeconds` it reads — the branch could not fire for any Job this
  operator created, and the troubleshooting table documented a remediation for
  a state that could not occur. `spec.jobActiveDeadlineSeconds` above is what
  makes the reason reachable; the table now says so.

- **Migration Jobs now request resources, so the scheduler stops treating them
  as disposable.** Every container the operator created — the migration itself
  and the init containers that unpack the catalogue — was built with no
  resource requests at all. That put the pod in QoS class BestEffort: the
  kubelet evicts those first under node pressure, killing migraine mid-apply,
  and a namespace whose ResourceQuota mandates requests refused to schedule the
  pod at all, hanging the release with no obvious cause.

  The migration container now requests `100m` CPU and `128Mi` memory by
  default; init containers request `10m` and `32Mi`. Override with the new
  `spec.jobResources`:

  ```yaml
  spec:
    jobResources:
      requests: { cpu: 250m, memory: 512Mi }
      limits:   { memory: 1Gi }
  ```

  The defaults set **no limits**, deliberately. Requests are what buy
  scheduling protection; a memory limit can only turn an unexpectedly large
  migration into an OOMKill partway through, and a CPU limit throttles a
  transaction while it holds locks. Set limits explicitly when a ResourceQuota
  requires them or the migration's appetite is known.

  `spec.jobResources` is merged over the defaults per quantity, not wholesale:
  setting only a limit keeps the default requests rather than silently
  returning the pod to BestEffort. It applies to the migration container only —
  init containers untar a file and keep their own footprint, since the
  scheduler takes the maximum of init requests and would otherwise raise the
  pod's scheduling bar for work that never needs it.

- **Deleting a MigraineRelease no longer kills a migration mid-apply.** The
  migration Job carries an ownerReference back to its release, so
  `kubectl delete migrainerelease` cascade-deleted the Job through the garbage
  collector — interrupting migraine partway through and leaving the database
  wherever the interrupted transaction stopped. It was the one routine operator
  action that corrupted data.

  Releases now carry the finalizer `migraine.gorangers.dev/migration-protection`,
  added before any Job can be created. While a migration is in flight the delete
  is held, the release reports `Ready=False` with reason `DeletionPending`, and
  the Job is left alone. Once the Job reaches a terminal state the finalizer is
  removed and the delete completes on its own.

  Nothing waits when there is nothing to protect: a release with no recorded
  Job, or one whose Job has already finished or vanished, is deleted in the
  same reconcile.

  A migration wedged on a database lock would otherwise make the release
  undeletable forever, so there is a way out:

  ```
  kubectl annotate migrainerelease <name> migraine.gorangers.dev/force-delete=true
  ```

  This kills the migration mid-apply — the exact harm the finalizer exists to
  prevent — so it is for a migration you have already decided to abandon. Only
  the literal `true` forces; any other value, including a typo, keeps the
  protection on.

## [v1.5.1] - 2026-08-30

### Changed

- Internal planning documents (`docs/plans/`) were removed from the repository
  and from its history: they described the fleet this operator was built for,
  which does not belong in a public repository. They are now ignored so they
  cannot return. Three files that had to survive — the fixture README, the
  troubleshooting table, and the release checklist — were reworded to describe
  what they mean rather than naming internal systems.

  This release exists because that rewrite changed every commit SHA. The
  artifacts published for v1.5.0 refer to commits that no longer exist, so
  their provenance cannot be checked against this repository; v1.5.1 is
  identical in behaviour and is signed against history that does.

## [v1.5.0] - 2026-08-28

### Added

- **The catalogue a release applies is kept, so a rollback can read it.**
  Undoing a migration needs the file that introduced it, and that file arrived
  in a release later than the one being rolled back to — the artifact being
  deployed cannot contain it. Each reconcile archives the catalogue it can see
  into a ConfigMap keyed by content hash and owned by the release, and mounts it
  extracted at `/work/history` on every run. The operator cannot tell a rollback
  from a forward apply — direction is decided by migraine from the state of the
  database — so it supplies the data and lets migraine decide whether the data
  is needed.

- **`spec.historyLimit`**, defaulting to 3. The archive matching the applied
  catalogue is never evicted: after a rollback it is among the oldest objects,
  and dropping it would remove the history for the version now in the database.
  `0` disables archiving.

- **`status.archiveError`** says why the catalogue could not be archived, and is
  empty when it could. Archiving is not a precondition for migrating, so a
  failure is logged and the release proceeds — which is how a malformed archive
  name once failed on every release for as long as nobody read the log.

### Changed

- **RBAC now includes `create` and `delete` on ConfigMaps.** This is a
  ClusterRole, so the permission is cluster-wide; RBAC cannot narrow `create` to
  a name pattern. A deliberate cost, not an oversight.

### Fixed

- **The migraine image is part of a migration Job's identity.** The Job name
  decided whether the controller started a run or adopted the one already
  there, and the image running the migration was not in it — so upgrading
  migraine never retried a failed migration. Observed in the cluster: a release
  sat in Failed across an image upgrade until the Job was deleted by hand.

- **Content hashes are no longer truncated into archive names.** Two catalogues
  whose hashes began alike collided into one archive and silently overwrote each
  other — the exact failure keying by hash exists to prevent.

- **The algorithm prefix is stripped before a hash becomes a name.** Hashes
  arrive as `sha256:…`, and a colon is legal in neither an object name nor a
  label value; every archive creation failed validation until this was fixed.

- **Eviction keeps `historyLimit` archives, not one fewer**, and runs for
  releases in `Failed` too, which otherwise kept their archives forever.


### Security

- **Pinned the build toolchain to `go1.25.12`.** `go.mod` declared
  `go 1.25.0` and every workflow resolves its Go version via
  `go-version-file: go.mod`, so the operator image was built with a toolchain
  carrying 20 reachable stdlib advisories (`crypto/x509`, `crypto/tls`,
  `net/http`, `net/url`, `net/textproto`, `mime`, `html/template`, `os`,
  `net`). Added as a separate `toolchain` directive to leave the `go`
  directive — and thus the minimum Go version — untouched.
- **`golang.org/x/net` v0.49.0 → v0.56.0** — GO-2026-5026 and GO-2026-4918.
- **`golang.org/x/text` v0.33.0 → v0.39.0+ (landed on v0.40.0)** —
  GO-2026-5970, infinite loop on invalid input in `norm.Form`.
- `golang.org/x/sys`, `golang.org/x/term`, `golang.org/x/tools` and
  `golang.org/x/sync` moved as compatible upgrades required by the above.

`govulncheck ./...` now reports no vulnerabilities.

### Added

- **Zero-downtime upgrades** by default: Deployment uses `RollingUpdate`
  strategy (`maxSurge: 1, maxUnavailable: 0`) and the readiness probe is
  gated on the webhook server's `StartedChecker` — new pods must have a
  bound webhook listener before they replace old pods. Closes the
  rolling-update overlap window.
- **Opt-in HA via kustomize component**
  `config/components/high-availability/` — adds a `PodDisruptionBudget`
  with `minAvailable: 1`, bumps replicas to 2, and applies a soft
  `podAntiAffinity` (hostname topology). See README "Production deployment".
- **Webhook leader-gating regression test**
  (`internal/controller/webhook_ha_test.go`) proves non-leader replicas
  continue serving admission requests during leader failover.
- **`internal/webhookcert/` package** extracted from `cmd/main.go` —
  shared cert generation between the operator and HA test suite.
- **migrainectl v0.1.0** — new out-of-band CLI binary for cluster operations.
  Ships the `helm-storage` toolkit (`get`, `patch`, `fix-apiversion`) for
  rewriting Helm v3 release storage Secrets after a CRD API-group rename
  (replaces the ad-hoc Python script previously circulated for the
  `migraine.thegorangers.com` → `migraine.gorangers.dev` cutover). See
  [docs/migrainectl/README.md](docs/migrainectl/README.md) and
  [docs/runbooks/crd-group-rename.md](docs/runbooks/crd-group-rename.md).
  Version-locked to migraine-operator releases; independent
  `migrainectl/vX.Y.Z` tag scheme planned for v0.2.

## [v1.2.0] - 2026-05-20

### Added

- **Release images are cosign-signed.** `release.yml` now keyless-signs the published multi-arch image via Sigstore (GitHub Actions OIDC → Fulcio → Rekor) — no long-lived signing key. It also attaches a **signed SPDX SBOM attestation**. Verification commands are in `RELEASE.md`.

## [v1.1.0] - 2026-05-20

### Changed

- **Webhook serving cert is now operator-managed.** v1.0 required `cert-manager` to be installed in the cluster; v1.1 drops that hard dependency. The operator embeds `open-policy-agent/cert-controller` and generates a self-signed CA + serving cert on startup, persists them in a `webhook-server-cert` Secret (now shipped empty in `config/webhook/`), writes them to `/tmp/k8s-webhook-server/serving-certs`, and injects the matching CA bundle into the validating + mutating webhook configs and the CRD conversion stanza.
- **Bundle no longer hardcodes post-namePrefix values.** `config/certmanager/` is removed; `cert-manager.io/inject-ca-from` annotations are gone from `config/crd/patches/conversion_webhook.yaml` and `config/default/`. Service/Secret/webhook-config names are passed to the operator via `WEBHOOK_SECRET_NAME`, `WEBHOOK_SERVICE_NAME`, `MUTATING_WEBHOOK_NAME`, `VALIDATING_WEBHOOK_NAME` env vars (downward API for `POD_NAMESPACE`) — downstream consumers who change `namespace`/`namePrefix` set these envs in the Deployment patch rather than editing strings in the bundle.

### Removed

- `cert-manager` is no longer a runtime dependency. Existing v1.0 installs continue to work but may keep an orphaned `Issuer`+`Certificate`; delete those by hand or via `kubectl delete -k config/certmanager/` against the v1.0 bundle.

### ⚠ Upgrade notes — read before applying v1.1

The webhook serving cert + CA bundle injection is done by the operator pod itself. Implications:

1. The pod needs RBAC for `secrets:get;create;update`, `mutatingwebhookconfigurations`/`validatingwebhookconfigurations:patch`, and `customresourcedefinitions:patch`. The `manager-role` ClusterRole in `config/rbac/role.yaml` covers all of these (regenerated from kubebuilder markers).
2. The webhook config + CRD conversion stanza no longer carry `caBundle` in the kustomize bundle — they're empty until the operator pod runs once. The webhook is functional only **after** the operator pod is Ready.
3. Existing v1.0 clusters: after upgrading the operator Deployment, the operator will overwrite the `webhook-server-cert` Secret with its own CA + cert. The first reconcile re-injects the new CA bundle; brief webhook unavailability (~5s) is expected during the swap. If you cannot tolerate that window, scale down to 0, delete `webhook-server-cert`, and bring back up.

### Required RBAC (regenerated)

- `""/secrets`: get, list, watch, create, update, patch
- `admissionregistration.k8s.io/{mutating,validating}webhookconfigurations`: get, list, watch, update, patch
- `apiextensions.k8s.io/customresourcedefinitions`: get, list, watch, update, patch

## [v1.0.0] - 2026-05-19

### Added

- **CRD `v1beta1`** added as the storage version of `migrainereleases.migraine.thegorangers.com`. Schema is structurally identical to `v1alpha1` at this release; future additive fields will land here first.
- **Conversion webhook** translates between `v1alpha1` ⇄ `v1beta1` on every read/write. Hub on `v1beta1`. Round-trip is lossless (verified by unit test).
- **Validating admission webhook** rejects: mutually-exclusive `spec.source.{image, configMapRef}`, mutually-exclusive `spec.{tag, tagFrom}`, missing `spec.dsn.secretRef.{name, key}`. `ValidateUpdate` additionally enforces immutability of `spec.dsn.secretRef.name` (key rotation within the same Secret remains allowed).
- **Defaulting admission webhook** fills `spec.source.path = "/migrations"` when source is an image and path is unset, mirroring the kubebuilder default marker so older API clients receive defaults server-side.
- **Leader election** wired in the manager (`--leader-elect`, default on in the bundled `manager.yaml`). Stable `LeaderElectionID = migraine-operator.thegorangers.com`. Default `replicas: 1`; documented how to scale to 2 for hot-standby HA.

### Changed

- **`LeaderElectionID`** changed from the kubebuilder-scaffolded UUID `3499e133.thegorangers.com` to `migraine-operator.thegorangers.com`. Operators upgrading mid-flight with multi-replica HA enabled should expect a one-time lease re-acquisition (≤15s) during the rolling restart.

### ⚠ Upgrade notes — read before applying v1.0

The conversion webhook is a **hard dependency** of the operator's data plane: once the new CRD lands, every read/write of any served version of `MigraineRelease` (including objects already in etcd) goes through the webhook. CRD conversion webhooks always fail closed; an unreachable webhook freezes the data plane until it recovers.

**Apply order on upgrade:**

1. Install/verify [cert-manager](https://cert-manager.io/) in the cluster.
2. Apply the new operator Deployment + webhook Service + cert-manager Certificate (e.g. `kubectl apply -k config/default`). Wait for the webhook pod to become Ready and the `webhook-server-cert` Secret to be populated.
3. The new CRD with `v1beta1` storage and the conversion-webhook stanza is part of the same kustomize bundle; if you split the application, **apply the operator + webhook BEFORE the new CRD**.

If you operate in an air-gapped environment or use a non-cert-manager TLS issuer, point `config/certmanager/certificate.yaml` at your own Issuer/ClusterIssuer.

### Fixed

- **`config/manager/manager.yaml` no longer hardcodes `command: [/manager]`.** The release pipeline builds images with ko (`ENTRYPOINT=/ko-app/cmd`), while the local `make docker-build` Dockerfile sets `ENTRYPOINT=/manager`. The hardcoded command override crashed every released image when deployed via the bundle (`exec: "/manager": stat /manager: no such file or directory`). Both image types now run via their own ENTRYPOINT; only `args:` are preserved. Caught by rc1 smoke against the published image before tagging v1.0.0.
- **Webhook serving certificate `dnsNames` now match the prefixed Service.** The initial v1.0 candidate shipped `Certificate.spec.dnsNames` as `webhook-service.system.svc{,.cluster.local}` — kustomize namePrefix/namespace transformers do not rewrite values inside free-form string lists, so cert-manager issued a Secret whose SAN didn't match the actual `migraine-operator-webhook-service.migraine-operator-system.svc` Service. Every conversion call failed with `tls: failed to verify certificate`, freezing the data plane. Found via manual kind smoke before the v1.0.0 tag. Bundle is now hardcoded to the prefixed names; see Known limitations.

### Known limitations

- CA-injection annotations (`cert-manager.io/inject-ca-from`) in `config/crd/patches/conversion_webhook.yaml` and `config/default/webhook_cainjection_patch.yaml`, **and `Certificate.spec.dnsNames` in `config/certmanager/certificate.yaml`**, hardcode the post-namePrefix values (`migraine-operator-system/migraine-operator-serving-cert` and `migraine-operator-webhook-service.migraine-operator-system.svc{,.cluster.local}`). Downstream consumers who change `namespace` or `namePrefix` in `config/default/kustomization.yaml` must also patch these strings. Tracked for v1.1: migrate to kustomize `replacements:` for full namespace/namePrefix portability.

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

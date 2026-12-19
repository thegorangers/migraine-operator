# Security Policy

## Supported Versions

`migraine-operator` follows the support window in
[`docs/compatibility.md`](docs/compatibility.md):

| Version | Supported | Window |
| --- | --- | --- |
| Current release line (`v2.0.0-rc.1` candidate, then `v2.0.x`) | :white_check_mark: | Full support; the release candidate receives fixes until superseded |
| Immediately preceding minor (`v1.6.x`) | :white_check_mark: (critical/high only) | 30 days after `v2.0.0` ships |
| Older releases (`< v1.6.0`, early access) | :x: | Please upgrade |

Served CRD versions (`v1`, `v1beta1`, `v1alpha1`) remain supported for the
entire Operator `v2` line; removing a served version requires a future major
release. Validating and defaulting admission webhooks cover all three served
versions and fail closed (`failurePolicy: Fail`).

## Reporting a Vulnerability

Please report security issues **privately** by emailing
**security@gorangers.dev**.

Do **not** open public GitHub issues, discussions, or pull requests for
suspected vulnerabilities.

What to expect:

- **Acknowledgement** within 48 hours of receipt.
- A coordinated fix and release timeline communicated back to you.
- **Public disclosure** after a fixed release ships, plus a **30-day grace
  period** to give operators time to upgrade.
- Credit in release notes if you wish (or anonymous disclosure if you prefer).

When reporting, please include:

- Affected version(s) / commit SHA.
- A minimal reproduction (CRD YAML, RBAC config, observed behavior).
- Impact assessment as you understand it.

## Scope

In scope for this repository:

- The controller reconcile logic (`MigraineRelease` controller).
- CRD validation/defaulting admission webhooks and the `/convert` conversion
  webhook (both fail closed with `failurePolicy: Fail`).
- `Job` spec construction — image, args, env, volume mounts, security context,
  service account references.
- The RBAC manifests shipped under `config/rbac/` and any chart/install
  templates published from this repo.
- Operator-managed secret/configmap handling (DSN secret references,
  migrations tar in ConfigMap, etc.).

Out of scope (report upstream, not here):

- Kubernetes API server, kubelet, or container-runtime vulnerabilities.
- `migraine` CLI vulnerabilities — those live in the `migraine` repository
  (same disclosure address: security@gorangers.dev).
- `migraine-postgresql-grammar` parser vulnerabilities — separate repository.
- Correctness or safety of *your* migration SQL. Destructive DDL in your
  `.up.sql` / `.down.sql` is your responsibility, not the operator's.
- Vulnerabilities in third-party Helm charts, sidecars, or storage backends
  you compose around the operator.

## Privilege Footprint

Reviewers and operators should be aware that `migraine-operator` runs with
**cluster-scoped RBAC**. The shipped `ClusterRole` grants access to:

- `migrainereleases` (the operator's own CRD) — full control.
- `jobs` (batch/v1) — create/get/list/watch/delete in target namespaces.
- `pods` and `pods/log` — read access to inspect migration Job pods.
- `secrets` — read access, to resolve DSN secret references that
  `MigraineRelease` points at.
- `configmaps` — read access, to load the migrations tar referenced by the
  release.

The default cluster-wide install (`config/default`) binds a `ClusterRole`.
Multi-tenant clusters should use the **namespaced (least-privilege)** install
(`make deploy-namespaced WATCH_NAMESPACES=app,team-a` or the
`config/components/namespaced` component): it narrows working resources and
the informer cache to the watched namespaces and grants the controller **no**
Secret read verbs at all — the controller never reads your database DSN
Secret, which is injected into the migration container by kubelet via
`secretKeyRef`. Only the operator-namespace `Role` for the webhook serving
cert Secret and the cluster-scoped CRD/webhook-configuration rules required
for CA-bundle injection remain. In both modes, admission webhook-configuration
`update`/`patch` verbs are restricted via `resourceNames` to the two
operator-owned webhook configurations (`migraine-operator-mutating-webhook-configuration`
and `migraine-operator-validating-webhook-configuration`); only informer
`get`/`list`/`watch` is unscoped. See
[`docs/production.md`](docs/production.md#2-choose-an-installation-mode-rbac).

## Automated Security Gates

- **Secret scanning:** Gitleaks `v8.30.1` (installed with pinned SHA-256
  checksum verification, without the licensed Gitleaks Action) scans the full
  Git history (`--all`, `fetch-depth: 0`) and the exact staged Git index blobs
  (plus non-ignored untracked files) on every pull request and push to `main`,
  and before a release candidate is built.
  Reports are uploaded as redacted (`--redact=100`) JSON and SARIF artifacts;
  any finding fails the job. Run locally with `make scan-secrets` and verify
  detection with `make test-gitleaks`.
- **Dependencies, manifests, and images:** `govulncheck` (`make scan-deps`)
  and Trivy fail on CRITICAL/HIGH findings. Trivy scans dependencies and
  secrets on the source tree, and misconfigurations on the **rendered**
  cluster-wide, namespaced, and HA manifests plus the `Dockerfile`
  (`make scan-manifests`). Trivy v0.70.0's `KSV-0114` check does not evaluate
  `resourceNames`, so `hack/trivy-ignore.rego` carries a narrow, owner-documented
  exception (expires `2027-01-18`) limited to the `migraine-operator-manager-role`
  `resourceNames`-scoped CA-injection rule; `make test-trivy` proves other
  ClusterRoles, unscoped writes, unrelated findings, and expired exceptions
  remain fatal. Dependency/image exceptions live in `.trivyignore`.
- **Artifact integrity:** published images, SBOMs, SLSA provenance, and
  `checksums.txt` (covering `install.yaml` and CLI archives) are keyless-signed
  and verified post-release by `release-verify.yml`. See
  [`docs/release-verification.md`](docs/release-verification.md).

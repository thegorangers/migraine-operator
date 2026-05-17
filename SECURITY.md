# Security Policy

## Supported Versions

Only the following versions of `migraine-operator` receive security fixes:

| Version       | Supported          |
| ------------- | ------------------ |
| v1.0.x        | :white_check_mark: |
| v0.11.x (EA)  | :white_check_mark: |
| < 0.11        | :x:                |

Older releases will not be patched. Please upgrade.

## Reporting a Vulnerability

Please report security issues **privately** by emailing
**security@thegorangers.com**.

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
- CRD validation and (once introduced) admission webhooks.
- `Job` spec construction — image, args, env, volume mounts, security context,
  service account references.
- The RBAC manifests shipped under `config/rbac/` and any chart/install
  templates published from this repo.
- Operator-managed secret/configmap handling (DSN secret references,
  migrations tar in ConfigMap, etc.).

Out of scope (report upstream, not here):

- Kubernetes API server, kubelet, or container-runtime vulnerabilities.
- `migraine` CLI vulnerabilities — those live in the `migraine` repository
  (same disclosure address: security@thegorangers.com).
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

This is a meaningful privilege footprint: a compromise of the operator's
service account is approximately equivalent to read access to all secrets in
the namespaces it watches, plus the ability to create arbitrary `Job`s in
those namespaces. Operators deploying this in multi-tenant clusters should
scope the install to a dedicated namespace set and consider running the
controller with a `Role`/`RoleBinding` pair instead of the default
cluster-scoped binding where feasible.

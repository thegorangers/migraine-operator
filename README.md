# migraine-operator

**English** · [Русский](README.ru.md)

Kubernetes operator that applies database migrations as part of a deploy, and
can undo them when you deploy backwards.

It runs the [migraine](https://github.com/thegorangers/migraine) CLI in a Job,
reports the result as a standard Kubernetes condition — so Flux and ArgoCD wait
for it like any other resource — and keeps the migration files of the version it
applied, which is what makes a rollback possible at all.

PostgreSQL only, matching migraine itself.

## Why an operator, and not a Job

The usual way to migrate in Kubernetes is a `Job` or an `initContainer` beside
the deployment. That works until the day you need one of these:

**Rolling back needs a file the new release does not have.** To undo
`0007_add_orders`, you need `0007_add_orders.down.sql` — and it arrived in the
release you are rolling back *from*, not the one you are rolling back *to*. The
artifact being deployed cannot contain it. The operator archives each catalogue
it applies and mounts the archive back into the next run, so the down migration
is there when it is needed.

**A migration must not be interrupted.** Deleting a release used to
cascade-delete its Job through the owner reference, killing migraine
mid-apply. A release now carries a finalizer while a migration is in flight:
the delete is held, the release reports `DeletionPending`, and the finalizer
comes off by itself once the Job is terminal.

**A retry has to actually re-run.** Job names are derived from the deploy's
identity, so a re-run of an old pipeline — the ordinary way a rollback is
triggered — produces a fresh Job instead of adopting the completed one and
declaring success.

**The deploy has to wait for the truth.** `status.conditions[Ready]` is a plain
`metav1.Condition`, which Flux kstatus and ArgoCD 2.6+ read natively. No custom
health check, no sleep, no "the migration probably finished by now".

## How it works

```mermaid
flowchart LR
    CI["CI deploy job"] -->|writes tag, migrationTag, deployId| CM["ConfigMap"]
    CI -->|uploads migrations/| SRC["migrations ConfigMap"]
    CM --> OP["migraine-operator"]
    SRC --> OP
    OP -->|archives the catalogue| ARC["catalogue archive<br/>(ConfigMap, owned by the release)"]
    OP -->|creates| JOB["Job: migraine apply --tag"]
    ARC -->|mounted at /work/history| JOB
    JOB -->|up or down, decided from DB state| DB[("PostgreSQL")]
    JOB --> ST["status.conditions[Ready]"]
    ST --> GITOPS["Flux / ArgoCD"]
```

1. You declare a `MigraineRelease` pointing at the ConfigMaps CI writes.
2. CI's deploy job writes the image tag, the migration tag and a per-deploy
   nonce, and uploads the migration directory.
3. The operator notices the change, archives the catalogue it can see, and
   creates a Job running `migraine apply --tag <migrationTag>`.
4. migraine decides the direction from the database, not from a flag: if the
   database holds revisions newer than the target tag, it rolls them back;
   otherwise it applies what is pending.
5. The Job's outcome becomes the release's phase and `Ready` condition.

The operator never decides forward-or-backward itself. It supplies the data —
the current catalogue, the archived ones, the tag — and lets the tool that can
read the database decide. That split is why a rollback needs no special command
and no separate CRD.

## What you get

**Rollback by deploying the old tag.** No `migrate down 3`, no counting
versions. Deploy `v0.0.1` over `v0.0.2` and everything recorded under a newer
tag is undone, in reverse order. A down migration that can run in a transaction
commits together with its own bookkeeping; one that cannot — `DROP INDEX
CONCURRENTLY` — is required to be idempotent instead, which `migraine lint`
enforces, so a failure between the two halves is replayable rather than a
dead end.

**Down migrations that survive the release that removed them.** Every applied
catalogue is archived into a ConfigMap keyed by content hash, owned by the
release, and mounted — extracted by an init container — at `/work/history`
whenever an archive exists. `spec.historyLimit` bounds
the set by count, `spec.catalogueTTLSeconds` by age; the archive matching what
is actually in the database is exempt from both, because after a rollback it is
often the oldest one and dropping it would throw away the history for the schema
you are running.

**A migration file that changed under you stops the deploy.** From migraine
1.4.0 the CLI verifies the migration directory against `changelog.yml` before
applying and refuses when a recorded hash no longer matches its file — the one
state that is always a mistake. Nothing rewrites the changelog in the pod. This
is a property of the CLI image, not of the operator: on an older `migraineImage`
you get the older behaviour, where phase 1 reconciled the directory into the
changelog instead.

**Migrations that are not evicted first.** Migration containers request CPU and
memory, so they are not `BestEffort`, and they are accepted by namespaces whose
`ResourceQuota` mandates requests. `spec.jobResources` overrides per quantity,
so setting only a limit does not silently drop the defaults. The defaults carry
no limits on purpose: a limit here can only turn a large migration into an
OOMKill partway through.

**A wedged migration you can still get rid of.** If a migration is stuck on a
lock, the finalizer would make the release undeletable, so
`migraine.gorangers.dev/force-delete=true` releases the hold — the literal
string only, so a typo fails closed.

## How it compares

Honest framing: this operator exists because the fleet it was written for
deploys PostgreSQL services from GitLab CI into Flux-managed clusters, and
wanted rollback to be "deploy the previous tag". If your constraints differ, one
of the alternatives below is very likely the better answer. For the CLI-level
comparison — drivers, schema languages, linting — see
[migraine's comparison doc](https://github.com/thegorangers/migraine/blob/master/docs/comparison.md),
which is more thorough and equally biased.

| | migraine-operator | Atlas Operator | SchemaHero | Flyway / Liquibase / golang-migrate as a Job |
|---|---|---|---|---|
| Model | Versioned SQL, applied by tag | Versioned (`AtlasMigration`) **and** declarative (`AtlasSchema`) | Declarative table definitions | Versioned SQL |
| Databases | PostgreSQL | 12+ engines | Several engines | Many (JDBC / driver-dependent) |
| Rollback | Deploy the older tag; down migrations read from the archived catalogue | Not a rollback model — you roll forward, or apply a new desired state | Roll forward by changing the desired state | Manual, if the tool supports down at all |
| Where migrations come from | ConfigMap uploaded by CI, or copied out of the app image | ConfigMap, or a remote directory in Atlas Cloud | CRDs in the cluster | Baked into the image |
| Integrity of the directory | Per-file hashes in `changelog.yml`, verified before applying | `atlas.sum` over the directory | n/a (no files) | Flyway/Liquibase checksums; none in golang-migrate |
| In-flight protection | Finalizer holds deletion; force-delete annotation as the escape hatch | — | — | Whatever you write yourself |
| GitOps health | `status.conditions[Ready]`, read natively by Flux and ArgoCD | Same idea, via its own conditions | Same idea | You write the health check |
| Hosted service | None | Atlas Cloud (paid tiers) | None | Vendor platforms (paid) |

**Pick the Atlas Operator instead** when you want more than one database engine,
a declarative "here is the schema I want, compute the diff" workflow, its
schema-analysis linters, or the approval flows and migration history that Atlas
Cloud provides. It is the more complete product, and the closest thing to a
direct comparison.

**Pick SchemaHero** when you want schema as Kubernetes objects and never want to
write SQL migrations at all.

**Keep your Flyway or Liquibase Job** when it works, your team knows it, and you
have never needed a rollback that outlives the release that introduced the
change. That last clause is the whole reason this operator has an archive.

**What this operator does not do:** multiple engines, schema diffing, a UI,
approval workflows, or drift detection. It applies files, in order, by tag, and
tells Kubernetes whether that worked.

## Quick start

### Prerequisites

- Kubernetes 1.27+

That's it. From v1.1 the operator manages its own webhook serving cert + CA bundle injection internally (via embedded `open-policy-agent/cert-controller`). No `cert-manager` dependency.

### Install CRDs

    kubectl apply -k config/crd

### Deploy operator

    make deploy IMG=ghcr.io/thegorangers/migraine-operator:latest

### Create a MigraineRelease

    kubectl apply -f config/samples/migraine_v1alpha1_migrainerelease.yaml

### Check status

    kubectl get migrainereleases

## CRD versions

The operator currently serves two CRD versions:

- `migraine.gorangers.dev/v1beta1` — storage version since v1.0. Spec is identical to v1alpha1 today; future additive fields will land here first.
- `migraine.gorangers.dev/v1alpha1` — still served for back-compat. Reads transparently round-trip through the conversion webhook.

Pin to `v1beta1` in new manifests. Existing v1alpha1 resources keep working without modification.

## GitOps integration

### Flux CD

Works out of the box. Flux kstatus natively reads `status.conditions` — no extra configuration needed.

### ArgoCD

ArgoCD 2.6+ automatically reads standard `status.conditions` (`metav1.Condition`). No custom health check needed.

## Rollback-retry safety

When rollback is performed by **re-running** an older CI pipeline (same commit/tag as the previous baseline deploy), the Job name is derived from `sha256(tag | migrationTag | migrationsHash | deployId | migraineImage)`. Without `deployId`, the retry would compute the same hash as the baseline completed Job and the operator would adopt it instead of re-running migraine — leaving the DB forward of the desired state. Wiring `deployIdFrom` to a per-job nonce (new `CI_JOB_ID` on every retry) forces a fresh Job and lets migraine execute the `down_sql` rollback.

`migraineImage` is part of that identity too: without it, upgrading the CLI image is invisible to the controller, which finds a Job with the same name, adopts the failed run made by the previous image and never retries with the new one.

`deployIdFrom` is optional for backward compatibility: if unset or the ConfigMap key is missing, the operator falls back to the pre-v0.8.4 behavior.

## Production deployment

### Default (single replica, zero-downtime upgrades)

`kubectl apply -k config/default` deploys migraine-operator with `replicas: 1`
and a `RollingUpdate` strategy (`maxSurge: 1, maxUnavailable: 0`). On chart
upgrade, the new pod must pass readiness (which now includes the webhook
server's `StartedChecker`) before the old pod terminates — the webhook
Service endpoint set covers both pods during the overlap, so admission
traffic is never refused. Single-replica installs survive most operational
needs.

### Opt-in HA (multi-replica + PodDisruptionBudget + anti-affinity)

The `high-availability` kustomize Component layers onto the base manifests.
It is meant to be added *at the same level* as the resources it modifies —
i.e. inside your own overlay that owns `namePrefix` and `namespace`. Example:

```yaml
# my-overlay/kustomization.yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization

namespace: migraine-operator-system
namePrefix: migraine-operator-

resources:
  - https://github.com/thegorangers/migraine-operator/config/crd?ref=v1.4.0
  - https://github.com/thegorangers/migraine-operator/config/rbac?ref=v1.4.0
  - https://github.com/thegorangers/migraine-operator/config/manager?ref=v1.4.0
  - https://github.com/thegorangers/migraine-operator/config/webhook?ref=v1.4.0

components:
  - https://github.com/thegorangers/migraine-operator/config/components/high-availability?ref=v1.4.0
```

Effect: `replicas: 2`, `PodDisruptionBudget` with `minAvailable: 1`, soft
`podAntiAffinity` (hostname topology, preferred), all rendered under your
overlay's `namePrefix`. Webhook Service balances across both pods; leader
election keeps one active reconciler. `kubectl drain` of either node
succeeds (PDB allows 1 of 2 to evict).

> **Note on overlay structure:** simply composing
> `resources: [.../config/default]` + `components: [...high-availability]`
> at one level produces a PDB without the inner namespace's `namePrefix`
> (because Kustomize transformers run only on the layer that declared them).
> The selector matches regardless — PodDisruptionBudget selectors are
> label-based — but the resource name is cosmetically inconsistent.
> Prefer the overlay pattern shown above where your overlay owns
> `namePrefix`/`namespace` and lists `config/crd`, `config/rbac`,
> `config/manager`, `config/webhook` directly.

**When to enable HA:**
- Frequent node rotations (autoscaler-managed pools, k8s patch cadence ≥ weekly)
- Frequent operator deployments where a 30-60s admission gap would block them
- SLO that requires admission availability ≥ 99.95%

**When NOT to enable:**
- Dev/staging clusters
- Single-node clusters (the soft anti-affinity still allows both replicas to
  schedule, but PDB `minAvailable=1` will block `kubectl drain` of the only node)
- Resource-constrained environments — multi-replica doubles CPU/RAM cost for
  failover only (it is NOT horizontal scaling — see below)

### Leader election rationale

Multi-replica is **failover, not horizontal scaling**. Exactly one replica is
the active reconciler at any time (via a `coordination.k8s.io/v1` Lease named
`migraine-operator.gorangers.dev`). The others stand by and take over within
~15-30s if the leader becomes unresponsive.

- **HPA is not supported** — the lease has a hard ceiling of one active worker.
  Extra HPA replicas only increase resource cost and lease-renewal contention.
- **Webhook serves on all replicas** — admission requests need <10s response
  time; gating webhooks behind leader election would block admissions during
  failover. controller-runtime intentionally does NOT leader-gate webhook
  servers. (Regression test: `internal/controller/webhook_ha_test.go`.)
- **cert-controller IS leader-gated** — only the leader provisions and rotates
  the webhook serving cert. Non-leaders pick up rotated certs via the projected
  Secret mount + `fsnotify` (kubelet refresh ~60s default).

### HA troubleshooting

**Stale lease after an ungraceful crash.** If the operator was force-killed
and no replica is taking over, the lease may be held by a dead identity for
the full lease duration (~30s). To force re-election:

```bash
kubectl -n migraine-operator-system delete lease migraine-operator.gorangers.dev
```

Wait 30s before manually deleting; controller-runtime usually recovers on its own.

**Webhook 503 on non-leader after cert rotation.** Rare but possible: kubelet's
projected-Secret refresh is ~60s by default, so a non-leader can serve the
previous cert briefly after rotation. If admission against one specific replica
keeps failing, delete that pod to force a re-mount:

```bash
kubectl -n migraine-operator-system delete pod <pod-name>
```

**Split-brain (two leaders).** Impossible while the lease coordinator
(kube-apiserver + etcd) is reachable. If you observe two pods claiming
leadership, etcd has lost quorum — escalate to cluster admin, not to migraine.


## CRD reference

### Spec

| Field | Description |
|-------|-------------|
| `tagFrom` | ConfigMap key holding the image tag, written by CI |
| `migrationTagFrom` | ConfigMap key holding the migration tag — the value `apply --tag` receives. This is what makes rollback possible |
| `deployIdFrom` | ConfigMap key holding a per-deploy nonce (e.g. `${CI_PIPELINE_ID}-${CI_JOB_ID}`). Mixed into the Job name so a CI retry produces a fresh Job. Optional; an empty value keeps pre-v0.8.4 hashing |
| `source.configMapRef` | ConfigMap holding the migration directory (tar + base64, uploaded by CI) |
| `source.image` + `source.path` | Alternative: copy the directory out of the application image |
| `dsn.secretRef` | Secret holding the database connection string |
| `migraineImage` | migraine CLI image, default `ghcr.io/thegorangers/migraine:alpine` — a floating tag, so the CLI version follows migraine's releases unless you pin it. Part of the Job's identity, so changing it re-runs rather than adopting the old Job |
| `imagePullSecrets` | Registry credentials |
| `historyLimit` | How many archived catalogues to keep, default 3. `0` disables archiving — and with it, rollbacks that need a file the current release does not carry |
| `catalogueTTLSeconds` | Evict archives older than this. Unset by default: a default would silently discard the down migrations of a service that deploys rarely |
| `jobResources` | Overrides the migration container's requests/limits, merged per quantity |
| `jobTTLSecondsAfterFinished` | TTL for finished migration Jobs |
| `jobActiveDeadlineSeconds` | Wall-clock deadline for a migration Job |

### Status

| Field | Description |
|-------|-------------|
| `phase` | `Pending` → `Running` → `Applied` / `Failed` |
| `conditions[Ready]` | Standard condition, read by Flux kstatus and ArgoCD |
| `currentTag` | Last processed image tag |
| `currentMigrationTag` | Last processed migration tag |
| `migrationsHash` | SHA-256 of the migrations ConfigMap last processed |
| `jobName` / `observedJobUID` | The migration Job this status describes |
| `archiveError` | Why the catalogue could not be archived; empty when it could. Archiving is not a precondition for migrating, so the release proceeds either way — which is exactly why this field has to be readable |

## Troubleshooting

### MigrationTagEmpty

`phase=Failed`, reason `MigrationTagEmpty`: `migrationTagFrom` is configured, but
the ConfigMap key is missing or empty.

**Fix:** the migration tag comes from `migrations/VERSION` in the service
repository — a single line such as `v0.0.1`. Add it and redeploy. (CI still
falls back to a legacy `version:` key in `changelog.yml`, but that form is
deprecated and no service in the fleet uses it.)

### Stuck in Pending

The operator has not created a Job — usually because the migrations ConfigMap
does not exist yet.

**Fix:** run a CI deploy, which uploads it.

### Migration Job failed

```bash
kubectl logs -n <namespace> job/<jobname> --all-containers
```

Common causes: SQL errors, an unreachable database, missing privileges — and,
since migraine 1.4.0, a migration file whose recorded hash no longer matches it.
That last one is not fixed here: run `migraine fmt` in the repository, read what
it reports, and redeploy.

### A rollback ran but took its SQL from the database, not the archive

The log line names the source: `source=history` means the archived catalogue was
read, `source=snapshot` means it fell back to the copy recorded at apply time.
Both work; a persistent `source=snapshot` means archiving is not doing its job —
check `status.archiveError` and `spec.historyLimit`.

## Development

### Prerequisites

- Go 1.25+ (see `go.mod`)
- kubebuilder v4.x
- Access to a Kubernetes cluster

### Build and test

    make manifests generate
    go test ./... -v

### Run locally

    make install   # Install CRDs
    make run       # Run the controller outside the cluster

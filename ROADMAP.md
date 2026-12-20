# Roadmap

What this operator is likely to grow next, and why. Items are grouped by the
question they answer, not by release — dates here would be fiction.

Every entry links to its issue. If an item has no issue, it is an idea, not a
plan.

## Landed in the v2 production-readiness line (CRD `v1`)

Ships as Operator `v2.0.0` (proposed release candidate: `v2.0.0-rc.1`).

- **CRD `v1` is the storage version and conversion hub.** `v1alpha1` and
  `v1beta1` remain served through the conversion webhook — with validating
  and defaulting admission enforced on all three served versions — and all
  spec and status fields (including explicit zero values and `status.attempt`,
  including `sourceIdentity`) round-trip.
- **Observed runs are separated from last success.** `status.attempt` records
  the immutable inputs and Job UID of the active or last run; `currentTag`,
  `currentMigrationTag`, and `migrationsHash` advance only on success.
- **Verified upgrades and HA.** The Kind e2e suite upgrades from `v1.6.0` with
  in-flight and failed `v1alpha1`/`v1beta1` releases, and exercises two-replica
  webhook certificate rotation and leader loss without pod restarts.
- **Least-privilege namespaced mode.** `config/components/namespaced` confines
  watches and working RBAC to selected namespaces; Secret access stays scoped
  to the operator's own webhook-certificate Role.

See [docs/guarantees.md](docs/guarantees.md) for the contract and test evidence.

## Non-goals

Naming these first, because a roadmap without them reads as "everything,
eventually":

- **More database engines.** migraine is PostgreSQL-only, and the operator
  cannot be broader than the CLI it runs.
- **Schema diffing.** Migrations are authored as SQL files by people. If you
  want "here is the desired schema, compute the difference", the
  [Atlas Operator](https://github.com/ariga/atlas-operator) and
  [SchemaHero](https://github.com/schemahero/schemahero) are built for it.
- **A UI or a hosted service.**
- **The operator connecting to your database.** Credentials reach the migration
  Job and nothing else. This is what makes several otherwise attractive features
  impossible here — see "Rejected" below — and the trade is deliberate.

## Human control over what gets applied

Today the operator applies whatever the deploy hands it. That is the right
default for dev, and a poor one for a production database.

**Approval bound to the plan's hash** ([#40](https://github.com/thegorangers/migraine-operator/issues/40)).
Borrowed from SchemaHero, whose `Migration` status carries both `PlanHash` and
`ApprovedPlanHash` and refuses to execute unless they match. The valuable part is
not the approve button — it is that an approval **expires when the plan
changes**, so nobody can approve a small migration and land a different one.
`status.migrationsHash` already fingerprints the migration catalogue for
ConfigMap sources, so the mechanism is small: an approval that names a
catalogue hash (and a CLI plan hash for image sources, where
`migrationsHash` is empty), and a gate that compares.

**Deploy policy as a field, not a CI variable**
([#41](https://github.com/thegorangers/migraine-operator/issues/41)). SchemaHero
puts `immediateDeploy` on the database. Here the equivalent rule lives in
`AUTO_DEPLOY_DEV` in GitLab CI — outside the cluster, invisible to anyone
reading the release. A field on the release makes the rule readable where it
takes effect.

**See the plan before it runs**
([#42](https://github.com/thegorangers/migraine-operator/issues/42)). The
migration plan is printed by the Job — which is to say, after the decision to
run it. `migraine diff` reads the database and writes nothing, so the operator
can surface a plan without inventing a format.

## Fitting into more clusters

**Pod placement for migration Jobs**
([#43](https://github.com/thegorangers/migraine-operator/issues/43)).
`spec.jobResources` exists; `nodeSelector`, `tolerations` and pod labels do not.
On a cluster with tainted node pools the Job pod stays unschedulable; after
five minutes the release reports `Phase=Running` with `Ready=False`, reason
`SchedulingStalled`, rather than sitting silently.

## Sharpening what is already here

- **A finalizer deletion e2e against a real PostgreSQL migration**
  ([#36](https://github.com/thegorangers/migraine-operator/issues/36)) — envtest
  covers the `DeletionPending` hold and force-delete escape hatch, and the
  upgrade e2e preserves finalizers and in-flight Jobs across Operator
  `v1.6.0` → `v2.0.0-rc.1` (CRD `v1`).
  Deleting a live release mid-migration against real PostgreSQL belongs in the
  joint CLI/Operator Kind suite.
- **Two release runs on one tag** ([#37](https://github.com/thegorangers/migraine-operator/issues/37)).
- **Deprecation timeline for `v1alpha1` and `v1beta1`** ([#25](https://github.com/thegorangers/migraine-operator/issues/25),
  [#26](https://github.com/thegorangers/migraine-operator/issues/26),
  [#27](https://github.com/thegorangers/migraine-operator/issues/27),
  [#28](https://github.com/thegorangers/migraine-operator/issues/28)) — both
  spokes now convert through the `v1` hub and remain served in this release;
  the published support window and eventual removal require a future major.

## Rejected, with the reason

**Database connectivity in status** (SchemaHero's `status.isConnected` /
`lastPing`). Tempting: a release says nothing about whether its DSN works until
a Job fails. But SchemaHero's operator connects to databases itself, which makes
a ping free for it. Here the credentials live only in the Job's pod, and giving
the operator a connection to save a status field is a bad trade. If the signal
is wanted, it should come out of the run that already has the credentials.

**Editing the generated DDL before it runs** (SchemaHero's `EditedDDL`). The SQL
here is written by a person in the first place; there is nothing generated to
correct.

**Batching several changes into one migration** (SchemaHero's `batchWindow`).
The unit of deploy is already one catalogue.

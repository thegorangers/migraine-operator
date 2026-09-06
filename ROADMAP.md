# Roadmap

What this operator is likely to grow next, and why. Items are grouped by the
question they answer, not by release — dates here would be fiction.

Every entry links to its issue. If an item has no issue, it is an idea, not a
plan.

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
`status.migrationsHash` already exists here and is exactly that hash, so the
mechanism is small: an approval that names a hash, and a gate that compares.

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
On a cluster with tainted node pools the Job simply does not schedule, and the
release sits in `Pending` with nothing explaining why.

## Sharpening what is already here

- **A finalizer test against a real migration, not an ImagePullBackOff**
  ([#36](https://github.com/thegorangers/migraine-operator/issues/36)) — the
  current e2e proves the hold exists, not that it holds a migration.
- **Two release runs on one tag** ([#37](https://github.com/thegorangers/migraine-operator/issues/37)).
- **CRD `v1beta1` → `v1`** ([#25](https://github.com/thegorangers/migraine-operator/issues/25),
  [#26](https://github.com/thegorangers/migraine-operator/issues/26),
  [#27](https://github.com/thegorangers/migraine-operator/issues/27),
  [#28](https://github.com/thegorangers/migraine-operator/issues/28)) — the API
  contract, and the deprecation timeline that has to accompany it.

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

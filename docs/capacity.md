# Capacity

The resource numbers in `config/manager/manager.yaml` come from the measurement
below rather than from the kubebuilder scaffold. Re-run it when the reconciler
starts or stops watching a resource kind, since the informer caches are what
the memory figure is made of.

## What was measured

A `kind` cluster with the CRDs installed, the manager built and run against it
out of cluster, and MigraineReleases created in batches. Each release reaches
`Running` and owns one Job, which in turn owns one Pod, so a release costs the
cache three objects rather than one. Resident memory was read from
`/proc/<pid>/status`, sampled every few seconds and taken as the maximum over a
30-second window after each batch had settled.

Running out of cluster measures the same caches an in-cluster manager holds;
the container adds nothing meaningful for a static Go binary.

## Memory

| MigraineReleases | Resident, settled |
|---|---|
| 0 | ~22 MiB |
| 25 | 22.8 MiB |
| 100 | 27.6 MiB |
| 250 | 38.0 MiB |
| 500 | 51.8 MiB |

Roughly 22 MiB of fixed cost plus 60–70 KiB per release, which is the release,
its Job and its Pod held in three caches.

Two numbers matter more than the table.

**Churn costs about 40% on top of steady state.** Deleting all 500 releases at
once took resident memory from 51.8 MiB to 71.9 MiB before it came back down.
A deploy that replaces every release at once is the same shape.

**500 releases exceeded the old 128Mi limit.** After a create/delete/create
cycle at 500, resident memory climbed past 128Mi to 133 MiB and had not
levelled off when the run ended. Go returns memory to the OS lazily, so a
manager that has once handled a burst keeps the footprint; in a container with
`limits.memory: 128Mi` that trajectory is an OOMKill, and an OOMKill here stops
reconciling every release in the cluster.

`limits.memory: 512Mi` is about four times the 500-release figure. The headroom
is deliberate: the cost of over-requesting is some reserved memory, and the
cost of under-limiting is the controller dying mid-reconcile.

## CPU

Creating 500 releases in one `kubectl apply` took 19.8 CPU-seconds over 109
seconds of wall clock — an average of **181 millicores**, against the scaffold's
`limits.cpu: 500m`.

That limit is removed rather than raised. The manager serves the conversion and
validating webhooks, and those are busiest exactly during a burst: throttling
them does not slow a reconcile down, it fails an admission request, which the
API server surfaces as a failure to read or write a MigraineRelease. The
request of `50m` is what the manager uses when nothing is happening, which is
what a request is for.

## Reproducing

```sh
kind create cluster --name migraine-capacity
make install

# The CRD ships with a conversion webhook pointing at a Service that does not
# exist out of cluster. The two versions are structurally identical, so the
# bench can convert without it:
kubectl patch crd migrainereleases.migraine.gorangers.dev --type=json \
  -p '[{"op":"replace","path":"/spec/conversion","value":{"strategy":"None"}}]'

go build -o bin/manager ./cmd
POD_NAMESPACE=default ./bin/manager --metrics-bind-address=:18080 &

kubectl create secret generic bench-dsn \
  --from-literal=dsn='postgres://u:p@localhost:5432/db?sslmode=disable'
# then apply N MigraineReleases referencing it, and sample
# /proc/<pid>/status for VmRSS.
```

The manager exits on its own after a while out of cluster: the cert rotator
cannot find the webhook configurations that only exist in a real deployment.
That is a property of the bench, not of the operator — do not read it as a
crash.

## API-server load and reconcile latency

Measured on the same bench, with 500 MigraineReleases all in `Running` — every
one of them holding a live Job, which is the worst case:

| | |
|---|---|
| Reconciles | 86.7/s — 0.173 per release per second |
| API requests | 86.7/s — one per reconcile |
| Mean reconcile | 12.2 ms |

Two things are worth reading off that table.

**One request per reconcile.** The informer caches absorb the reads; what
reaches the API server is essentially the status write. Adding watches costs
memory (above), not request volume.

**0.173/s per release, not 0.10.** The 10-second requeue alone would give 0.10.
The rest is the Job watch: every status update on a Job enqueues its release.
So the timer is not the dominant term — Job churn is.

That worst case does not describe a fleet at rest. A release that has finished
migrating returns no requeue at all — the reconciler's no-op branch exits with
an empty `ctrl.Result`, pinned by a unit test — so it costs nothing until
something changes. A mixed population of 300 `Running` and 200 `Applied`
measured 60.5 reconciles/s, about 8.5/s more than the 300 alone would explain;
that residual is the bench rather than the shape, because the Jobs of the
"applied" releases were still churning through image-pull failures and waking
their owners. Read it as an upper bound on an idle release, not a floor.

Nothing here is close to a limit: a kube-apiserver serves this without
noticing, and 87 requests per second from one controller is unremarkable. The
number that would matter is concurrent migrations, not total releases.

## Metric cardinality

At 500 releases the operator exports 2,500 series — five per release, since
only `phase` (four values) and `running_seconds` exist before a migration
finishes. The worst case per release, once one has both succeeded and failed at
least once:

| Metric | Series |
|---|---|
| `phase` | 4 |
| `migration_running_seconds` | 1 |
| `migration_total` | 2 |
| `migration_duration_seconds` | 24 |
| **Total** | **31** |

That is 15,500 series at 500 releases and 155,000 at 5,000 — comfortable for a
Prometheus of any size. The `duration` histogram dominates: nine buckets plus
`+Inf`, `_sum` and `_count`, doubled across the two results. Trim its buckets
first if cardinality ever becomes a concern.

## What is still not measured

Behaviour with several thousand releases. Everything above is linear in the
measured range, but nothing was run past 500.

For single-release catalogue sizes of 100, 500 and 1000 revisions and real
31-minute `MigrationRunningLong` observability, see
[Performance baseline](performance-baseline.md).

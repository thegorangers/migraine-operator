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

## What is still not measured

Reconcile latency and API-server load under a large release count. The
reconciler requeues every 10 seconds regardless of whether anything changed, so
request volume is linear in the number of releases; the point at which that
becomes visible to the API server has not been established.

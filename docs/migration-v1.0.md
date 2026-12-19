# Migrating to migraine-operator v1.3.0 (CRD group rename)

> **Historical scope:** this guide applies only to clusters still running
> pre-`v1.3.0` objects under `migraine.thegorangers.com`. Clusters already on
> `migraine.gorangers.dev` `v1.6.0` upgrading to the CRD `v1` storage release
> (`v2.0.0-rc.1` → `v2.0.0`) must follow [docs/upgrade.md](upgrade.md) instead;
> deployment names and flags in this v1.3.0-era recipe are historical.

**Breaking change:** v1.3.0 renames the K8s CRD API group from
`migraine.thegorangers.com` to `migraine.gorangers.dev`. The two groups
are separate CRDs from the Kubernetes API server's perspective — a
conversion webhook can bridge versions of one group, but not two
different groups. Existing `MigraineRelease` objects must therefore be
deleted under the old group and recreated under the new group.

This document is the cluster-agnostic upgrade recipe. Substitute the
placeholders below for your environment:

- `<your-operator-namespace>` — namespace the operator is deployed in
  (commonly `migraine-system`).
- `<your-flux-kustomization>` — Flux `Kustomization` (or ArgoCD
  `Application`) that reconciles the workloads holding
  `MigraineRelease` objects. If you do not use GitOps, ignore the
  suspend/resume steps and instead pause whatever pushes
  `MigraineRelease` manifests into the cluster.

If you have no existing `MigraineRelease` objects (fresh installs):
just install v1.3.0. No migration needed.

## Pre-flight

1. **Confirm no in-flight migrations.** Every `MigraineRelease` must be
   in a terminal state (`Ready` / `Succeeded` or equivalent for your
   operator's status convention). Aborting mid-migration loses status
   history.

   ```bash
   kubectl get migrainerelease -A -o wide
   ```

2. **Snapshot for rollback.** `kubectl get -o yaml` dumps include
   `status`, `resourceVersion`, `uid`, `creationTimestamp`,
   `managedFields` — none of which round-trip cleanly through
   `kubectl apply`. Strip them so the backup is replay-safe. Requires
   [`yq` v4](https://github.com/mikefarah/yq).

   ```bash
   mkdir -p /tmp/crd-rename-backup

   kubectl get migrainerelease -A -o yaml | yq '
     del(.items[].metadata.creationTimestamp,
         .items[].metadata.resourceVersion,
         .items[].metadata.uid,
         .items[].metadata.generation,
         .items[].metadata.managedFields,
         .items[].status)
   ' > /tmp/crd-rename-backup/backup-mr.yaml

   kubectl get crd migrainereleases.migraine.thegorangers.com -o yaml | yq '
     del(.metadata.creationTimestamp,
         .metadata.resourceVersion,
         .metadata.uid,
         .metadata.generation,
         .metadata.managedFields,
         .status)
   ' > /tmp/crd-rename-backup/backup-crd.yaml
   ```

   Sanity-check the backup is non-empty and replay-able:

   ```bash
   grep -c "kind: MigraineRelease" /tmp/crd-rename-backup/backup-mr.yaml
   # Should match: kubectl get migrainerelease -A --no-headers | wc -l

   kubectl apply --dry-run=client -f /tmp/crd-rename-backup/backup-crd.yaml
   # Expected: ".../migrainereleases.migraine.thegorangers.com created (dry run)"
   ```

## Cutover (order is critical)

1. **Suspend GitOps reconciliation** so it doesn't re-create old-group
   MRs after deletion (or recreate new-group MRs before the new CRD is
   established).

   ```bash
   flux suspend kustomization <your-flux-kustomization> -n flux-system
   ```

2. **Delete old `MigraineRelease` objects while the operator is still
   running.** Order matters: the operator's finalizer-removal loop must
   be alive to drain finalizers. Scaling the operator to zero first
   creates a deadlock (no controller to clear finalizers → every MR
   hangs in `Terminating`).

   ```bash
   kubectl delete migrainerelease --all -A \
     --cascade=foreground --wait=true --timeout=120s
   ```

   Verify drain:

   ```bash
   kubectl get migrainerelease -A
   # Expected: no resources
   ```

   If anything is still `Terminating` after the wait, hand-patch:

   ```bash
   kubectl get migrainerelease -A -o name | while read mr; do
     ns=$(echo "$mr" | awk -F/ '{print $1}')
     kubectl -n "$ns" patch "$mr" \
       -p '{"metadata":{"finalizers":[]}}' --type=merge
   done
   ```

3. **Scale the operator to zero** so it doesn't fight the CRD
   deletion or webhook-config replacement.

   ```bash
   kubectl scale deployment migraine-operator \
     -n <your-operator-namespace> --replicas=0
   kubectl wait --for=delete pod -l control-plane=controller-manager \
     -n <your-operator-namespace> --timeout=60s
   ```

4. **Delete the old CRD.**

   ```bash
   kubectl delete crd migrainereleases.migraine.thegorangers.com
   kubectl get crd | grep migraine
   # Expected: no output
   ```

5. **Install operator v1.3.0** — this creates the new CRD
   `migrainereleases.migraine.gorangers.dev`, new RBAC, and new webhook
   configurations. Apply via your usual deployment mechanism
   (kustomize/Helm/Terraform).

6. **Wait for the new CRD established + operator pod Ready + webhook
   serving.** Pod Ready ensures the webhook server inside the
   controller is listening.

   ```bash
   kubectl wait --for=condition=Established \
     crd/migrainereleases.migraine.gorangers.dev --timeout=60s
   kubectl wait --for=condition=Available \
     deployment/migraine-operator -n <your-operator-namespace> --timeout=120s
   kubectl wait --for=condition=Ready pod \
     -l control-plane=controller-manager \
     -n <your-operator-namespace> --timeout=120s
   ```

   Confirm webhook configs registered against the new group (don't
   rely on resource-name grep — the config name may not contain
   "migraine"):

   ```bash
   kubectl get validatingwebhookconfiguration -o json \
     | jq -r '.items[] | .webhooks[]
              | select(.rules[]?.apiGroups[]? == "migraine.gorangers.dev")
              | .name'
   kubectl get mutatingwebhookconfiguration -o json \
     | jq -r '.items[] | .webhooks[]
              | select(.rules[]?.apiGroups[]? == "migraine.gorangers.dev")
              | .name'
   # Expected: at least one webhook name printed for each.
   ```

   If either is empty, the new operator's webhook configs didn't
   register — resume in step 8 will fail with `failed calling
   webhook ... connection refused`. Re-apply the operator or check pod
   logs before continuing.

7. **Update your application manifests** to the new `apiVersion`.
   Replace every `apiVersion: migraine.thegorangers.com/v1alpha1` (or
   `/v1beta1`) with `apiVersion: migraine.gorangers.dev/v1alpha1` (or
   `/v1beta1`) in your Helm charts / kustomize bases / raw manifests.
   Commit and push.

8. **Resume GitOps reconciliation.** This recreates every
   `MigraineRelease` under the new group from your templates.

   ```bash
   flux resume kustomization <your-flux-kustomization> -n flux-system
   flux reconcile kustomization <your-flux-kustomization> -n flux-system --with-source
   ```

9. **Verify.**

   ```bash
   kubectl get migrainerelease.migraine.gorangers.dev -A -o wide
   # Expected: every release recreated; all eventually Ready.

   kubectl api-resources --api-group=migraine.thegorangers.com
   # Expected: empty

   kubectl api-resources --api-group=migraine.gorangers.dev
   # Expected: migrainereleases listed
   ```

## Rollback (only if a cutover step failed)

If any step above failed and the cluster is in a partial state, run
this in order. **Do not merge the new-`apiVersion` manifests change**
(or revert it if already merged); suspend GitOps first if needed.

1. **Roll the operator image back to v1.2.x** via your deployment
   mechanism.

2. **Re-create the old CRD and MRs** from the cleaned backup:

   ```bash
   kubectl apply -f /tmp/crd-rename-backup/backup-crd.yaml
   kubectl wait --for=condition=Established \
     crd/migrainereleases.migraine.thegorangers.com --timeout=60s
   kubectl apply -f /tmp/crd-rename-backup/backup-mr.yaml
   ```

3. **Resume GitOps** (only after operator + CRD + MRs are all back):

   ```bash
   flux resume kustomization <your-flux-kustomization> -n flux-system
   flux reconcile kustomization <your-flux-kustomization> -n flux-system --with-source
   ```

4. **Verify** the cluster matches its pre-cutover state:

   ```bash
   kubectl get migrainerelease.migraine.thegorangers.com -A
   ```

If rollback itself fails, the cluster is wedged. Capture operator pod
logs and the full output of every cutover command that ran, and file
an issue against
[`thegorangers/migraine-operator`](https://github.com/thegorangers/migraine-operator/issues).
This recipe accepts the loss of `MigraineRelease` status history; full
unwedging from a partial state is manual.

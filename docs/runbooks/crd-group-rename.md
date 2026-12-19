# Runbook: CRD API-group rename — Helm storage rewrite

## When to use

After any release of `migraine-operator` (or any other operator whose chart
renders a CRD) that **renames the CRD API group**, e.g. operator v1.3's
`migraine.thegorangers.com` → `migraine.gorangers.dev` cutover.

> **Not needed for Operator `v2.0.0`:** the move from CRD `v1alpha1`/`v1beta1`
> to `v1` stays inside the same API group (`migraine.gorangers.dev`) and is
> bridged by the operator's `/convert` webhook; Helm storage Secrets do not
> need a group rewrite for that upgrade.

Symptom: `helm upgrade <release>` fails with

```
no matches for kind "MigraineRelease" in version "migraine.thegorangers.com/v1alpha1"
```

even though the chart template now renders the new group. Helm reads the
last-applied manifest from the storage Secret
`sh.helm.release.v1.<release>.v<rev>`, and that blob still references the old
group.

## Procedure

1. Confirm the new CRD is installed and Established in the cluster.
2. Preview the rewrite (mind the
   [dry-run secret-leak warning](../migrainectl/README.md#warning-dry-run-secret-leak)):

   ```bash
   umask 077
   migrainectl helm-storage fix-apiversion \
     --all-namespaces \
     --from migraine.thegorangers.com \
     --to   migraine.gorangers.dev \
     --dry-run > /tmp/rewrite-preview.diff
   ```

3. Inspect `/tmp/rewrite-preview.diff`. Each release's manifest diff should
   show `-apiVersion: migraine.thegorangers.com/...` lines paired with
   `+apiVersion: migraine.gorangers.dev/...` lines and nothing else.

4. Apply for real:

   ```bash
   migrainectl helm-storage fix-apiversion \
     --all-namespaces \
     --from migraine.thegorangers.com \
     --to   migraine.gorangers.dev
   ```

5. Verify with `helm upgrade <release>` on a representative service (or
   `flux reconcile helmrelease <release>` under GitOps). Should succeed; no
   `no matches for kind` error.

6. Re-run `fix-apiversion` — exit 0 with `skip: already migrated` for every
   release, confirming idempotency.

## What could go wrong

- **Admission webhook blocks the Update.** Some clusters install
  Kyverno/Gatekeeper policies marking `type=helm.sh/release.v1` Secrets as
  immutable. Temporarily exempt the namespace, run `fix-apiversion`,
  re-enable the policy.
- **Quoted apiVersion variant in a custom chart.** `fix-apiversion` applies
  both quoted and unquoted forms; charts using exotic YAML quoting may need
  `helm-storage patch --replace` with the exact literal instead.
- **Ambiguous `deployed` revisions.** If a release somehow has two
  `deployed` Secrets, the tool refuses and asks for `--revision`. Inspect
  with `kubectl get secret -n NS -l owner=helm,name=RELEASE` and decide
  which revision is canonical before retrying.
- **RBAC.** `--all-namespaces` needs a cluster-scoped binding granting
  `secrets: get,list,update`. See
  [docs/migrainectl/README.md#rbac](../migrainectl/README.md#rbac).

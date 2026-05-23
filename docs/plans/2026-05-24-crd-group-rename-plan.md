# CRD API group rename — implementation plan

> **For Claude:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Rename the K8s CRD API group from `migraine.thegorangers.com` to `migraine.gorangers.dev` across the migraine-operator, fuud/infra (chart + app manifests), and migraine CLI docs, then perform a hard-cutover maintenance window in the fuud dev cluster.

**Architecture:** Per the approved [design doc](2026-05-24-crd-group-rename-design.md) — Strategy A (hard cutover, no parallel-CRD shim). Operator ships clean v1.3.0 with only the new group; existing dev-cluster `MigraineRelease` CRs are deleted and recreated from chart templates after the operator is upgraded. Single internal consumer (the fuud dev cluster) so no migration window needed for external users.

**Tech Stack:** kubebuilder v4, controller-runtime, Helm, Terraform, Flux v2, kubectl.

**Execution order is critical:**
1. Operator PR (master/main) → tag `v1.3.0` → release pipeline publishes signed image.
2. fuud/infra MR prepared but **NOT merged**.
3. Maintenance window: pre-flight → suspend Flux → delete old CRs/CRD → terraform apply (deploys new operator + new CRD) → merge fuud/infra MR → resume Flux → verify.
4. migraine CLI doc tweak PR (any time after step 1).

---

## Task 1: Operator code + manifest changes

**Repo:** `/home/nik/go/src/github.com/thegorangers/migraine-operator`. Default branch `main`.

**Branch:**
```bash
cd /home/nik/go/src/github.com/thegorangers/migraine-operator
git checkout main && git pull --ff-only
git checkout -b feat/crd-group-rename
```

### Step 1.1: Survey every reference

Run from operator repo root:
```bash
grep -rn "thegorangers\.com" --include="*.go" --include="*.yaml" --include="*.yml" PROJECT *.md
```

Note the result — every hit (except Go import paths `github.com/thegorangers/...`) must be touched. Go import paths reflect the GitHub org and **stay unchanged**.

### Step 1.2: PROJECT file

**File:** `PROJECT`

Replace **every** `domain: thegorangers.com` with `domain: gorangers.dev`. There are 3 instances (top-level + 2 resource entries).

### Step 1.3: Go group-version annotations

**Files:**
- `api/v1alpha1/groupversion_info.go`
- `api/v1beta1/groupversion_info.go`

In each file, replace:
- `// +groupName=migraine.thegorangers.com` → `// +groupName=migraine.gorangers.dev`
- `Group: "migraine.thegorangers.com"` → `Group: "migraine.gorangers.dev"`

### Step 1.4: Webhook annotations

**File:** `internal/webhook/v1beta1/migrainerelease_webhook.go`

Replace in the `+kubebuilder:webhook` comment markers:
- `path=/validate-migraine-thegorangers-com-v1beta1-migrainerelease` → `path=/validate-migraine-gorangers-dev-v1beta1-migrainerelease`
- `path=/mutate-migraine-thegorangers-com-v1beta1-migrainerelease` → `path=/mutate-migraine-gorangers-dev-v1beta1-migrainerelease`
- `groups=migraine.thegorangers.com` → `groups=migraine.gorangers.dev` (both validating + mutating annotations)

### Step 1.5: Authored RBAC manifests only

`config/rbac/role.yaml` is **regenerated** by `make manifests` from
`+kubebuilder:rbac` markers in Go code — do NOT hand-edit it now; Step
1.7 regenerates it from the renamed `PROJECT` + groupversion_info.go.

The three role files below ARE authored once by `kubebuilder create api`
and remain static — hand-edit them now:

- `config/rbac/migrainerelease_admin_role.yaml`
- `config/rbac/migrainerelease_editor_role.yaml`
- `config/rbac/migrainerelease_viewer_role.yaml`

Replace every `migraine.thegorangers.com` (in `apiGroups:` lists and in
human-readable comment headers) with `migraine.gorangers.dev`.

### Step 1.6: CRD kustomization + base filename

**File:** `config/crd/kustomization.yaml`

Replace `bases/migraine.thegorangers.com_migrainereleases.yaml` → `bases/migraine.gorangers.dev_migrainereleases.yaml`.

**File rename:**
```bash
git mv config/crd/bases/migraine.thegorangers.com_migrainereleases.yaml config/crd/bases/migraine.gorangers.dev_migrainereleases.yaml
```

### Step 1.7a: Regenerate everything kubebuilder ships

Run from operator root:
```bash
make manifests generate
```

Expected: CRD base, RBAC (`role.yaml`), webhook configs regenerate with the new group.

### Step 1.7b: Audit for mixed-group residuals

After regen, run **all three** of these checks. Each must produce the expected output before moving on:

```bash
# 1. No stale references anywhere except Go import paths
grep -rn "thegorangers\.com" config/ api/ internal/ cmd/
# Expected: empty (or only Go import paths github.com/thegorangers/...)

# 2. Exactly ONE CRD base file, with the new name
ls config/crd/bases/
# Expected: exactly migraine.gorangers.dev_migrainereleases.yaml (no thegorangers.com file)

# 3. CRD body's group field is the new one
grep -h "^  group:" config/crd/bases/*.yaml
# Expected: every line shows `migraine.gorangers.dev`
```

If any check fails, `PROJECT` likely still has a `domain: thegorangers.com` reference (it has THREE — one top-level + one per resource entry). Fix `PROJECT`, re-run `make manifests generate`, re-audit.

### Step 1.8: Leader-election ID + label keys

**File:** `cmd/main.go`

Grep for `LeaderElectionID`. If it contains `thegorangers.com` (per the design doc — verify), replace with `migraine-operator.gorangers.dev`. If it does not, skip.

Also grep operator code for label/annotation keys of the form `migraine.thegorangers.com/`:
```bash
grep -rn 'migraine\.thegorangers\.com/' internal/ cmd/ config/
```
Replace each with `migraine.gorangers.dev/`.

### Step 1.9: README + RELEASE.md

**Files:** `README.md`, `RELEASE.md`

Replace every `migraine.thegorangers.com` reference with `migraine.gorangers.dev`. In `RELEASE.md`, add a callout under the v1.3.0 section:

```markdown
### Upgrading from v1.2.x

**Breaking:** v1.3.0 renames the CRD API group from
`migraine.thegorangers.com` to `migraine.gorangers.dev`. The two groups
are separate CRDs in Kubernetes; there is no conversion webhook across
groups. Existing `MigraineRelease` objects under the old group must be
deleted and recreated. See [`docs/migration-v1.0.md`](docs/migration-v1.0.md)
for the recipe.
```

### Step 1.10: Migration recipe doc

**File (new):** `docs/migration-v1.0.md`

Write the cluster-agnostic version of the cutover sequence from the design doc (§"Cutover sequence"). Substitute `<your-flux-kustomization>` / `<your-operator-namespace>` for fuud-specific names. Include rollback section.

### Step 1.11: Build + test locally

First grep for test-side group references and fix them:
```bash
grep -rn "thegorangers\.com" --include="*_test.go" .
# Expected: empty. If any hits, replace with migraine.gorangers.dev.
```

Then:
```bash
go build ./...
make test
```
Expected: both green. Conversion-webhook tests should still pass because they exercise within-group v1alpha1 ↔ v1beta1 conversion — neither side mentions the group string.

### Step 1.12: Commit

```bash
git add -A
git commit -m "feat!: rename CRD API group to migraine.gorangers.dev

The thegorangers.com domain does not exist; gorangers.dev is the real
domain we control. Renames the K8s CRD group across kubebuilder
PROJECT, both API versions, webhook annotations, RBAC, CRD base file,
and docs.

Go import paths (github.com/thegorangers/...) are unchanged — those
reflect the GitHub org, not the K8s domain.

BREAKING CHANGE: any cluster with existing MigraineRelease objects under
the old migraine.thegorangers.com group must delete them and recreate
them under migraine.gorangers.dev. See docs/migration-v1.0.md for the
upgrade recipe."
```

### Step 1.13: Push + PR + merge

```bash
git push -u origin feat/crd-group-rename
gh pr create --title "feat!: rename CRD API group to migraine.gorangers.dev" --body "$(cat <<'EOF'
## Summary

Implements [the approved design](docs/plans/2026-05-24-crd-group-rename-design.md): renames the K8s CRD API group from `migraine.thegorangers.com` (non-existent domain) to `migraine.gorangers.dev` (real, mailbox-verified).

## Breaking change

The two groups are separate CRDs in Kubernetes; conversion webhook only works across versions of one group, not across groups. Existing `MigraineRelease` objects under `migraine.thegorangers.com` must be deleted and recreated under `migraine.gorangers.dev`. See `docs/migration-v1.0.md`.

Internal-consumer-only: the only cluster running this operator today is the fuud dev cluster, where the cutover is handled in a coordinated maintenance window (see fuud/infra MR).

## Tag

After merge: `git tag v1.3.0 && git push origin v1.3.0` to trigger the release pipeline.
EOF
)"
```

After CI green + user approval:
```bash
gh pr merge <PR#> --squash --delete-branch
git checkout main && git pull --ff-only
```

### Step 1.14: Tag v1.3.0 and watch release

After PR is on `main`:
```bash
git tag v1.3.0 && git push origin v1.3.0
```

Wait for `gh run list --workflow=release.yml --limit=1` to be green. Verify the image:
```bash
docker manifest inspect ghcr.io/thegorangers/migraine-operator:1.3.0 >/dev/null && echo OK
```

---

## Task 2: fuud/infra MR (prepared, NOT merged)

**Repo:** `/home/nik/go/src/gitlab.com/fuud/infra` (GitLab). Default branch `main`.

**Branch:**
```bash
cd /home/nik/go/src/gitlab.com/fuud/infra
git checkout main && git pull --ff-only
git checkout -b feat/migraine-operator-v1.3-crd-rename
```

### Step 2.0: Verify no staging/prod cluster uses the chart

Per design §Risks: the chart bump is breaking for any environment
running it. Today only the fuud dev cluster runs the operator, but
**confirm before merging**:

```bash
export KUBECONFIG=/home/nik/go/src/gitlab.com/fuud/infra/terraform/environments/dev/kubeconfig-fuud-dev.yaml
kubectl get helmrelease -A | grep go-service
# Expected: dev consumers only.
# If you have staging/prod kubeconfigs, repeat with --context <staging>.
```

If a non-dev environment uses the chart, **stop** and re-scope the
cutover — strategy A assumes a single consumer.

### Step 2.1: Survey

```bash
grep -rn "migraine\.thegorangers\.com" .
```
Expected hits (per current audit):
- `helm-charts/go-service/templates/migrainerelease.yaml`
- `apps/dev/product-service/migrainerelease.yaml`
- `terraform/modules/platform/manifests/migraine-operator/crd.yaml`
- `terraform/modules/platform/manifests/migraine-operator/rbac.yaml`

### Step 2.2: Update chart template

**File:** `helm-charts/go-service/templates/migrainerelease.yaml`

Replace `apiVersion: migraine.thegorangers.com/v1alpha1` → `apiVersion: migraine.gorangers.dev/v1alpha1`.

### Step 2.3: Bump chart version

**File:** `helm-charts/go-service/Chart.yaml`

Find current version (likely `1.9.x`). Bump the **minor** segment (e.g. `1.9.5` → `1.10.0`). API-rendered group change is breaking for chart consumers — minor bump under SemVer 0.x / pre-1.0-chart conventions; or major under strict SemVer. **Pick minor** per the design doc.

### Step 2.4: Update standalone app manifest

**File:** `apps/dev/product-service/migrainerelease.yaml`

Replace `apiVersion: migraine.thegorangers.com/v1alpha1` → `apiVersion: migraine.gorangers.dev/v1alpha1`.

### Step 2.5: Update operator manifests in Terraform

**Files:**
- `terraform/modules/platform/manifests/migraine-operator/crd.yaml`
- `terraform/modules/platform/manifests/migraine-operator/rbac.yaml`

These are the raw operator manifests served by Terraform (not the kubebuilder-generated ones from the operator repo — Terraform pins a specific snapshot).

**Use the re-snapshot path. Hand-edits silently miss CRD schema refinements that ship between operator versions.**

But **kustomize bundle ≠ flat CRD/RBAC**: the kustomize output for `config/crd` and `config/rbac` may include kustomize-injected labels/annotations, auth-proxy roles, webhook patches, and unresolved `$(SERVICE_NAMESPACE)`-style vars. The existing `terraform/modules/platform/manifests/migraine-operator/*.yaml` snapshots were likely narrower (just the CRD + the operator role).

**Step 2.5a: Inspect the bundle before snapshotting.**

From the operator repo (already on `main` after v1.3.0 tag):
```bash
cd /home/nik/go/src/github.com/thegorangers/migraine-operator
kubectl kustomize config/crd  | yq '.kind' | sort -u
kubectl kustomize config/rbac | yq '.kind' | sort -u
```

Compare against the kinds currently in `infra/terraform/modules/platform/manifests/migraine-operator/{crd,rbac}.yaml`:
```bash
yq '.kind' /home/nik/go/src/gitlab.com/fuud/infra/terraform/modules/platform/manifests/migraine-operator/crd.yaml  | sort -u
yq '.kind' /home/nik/go/src/gitlab.com/fuud/infra/terraform/modules/platform/manifests/migraine-operator/rbac.yaml | sort -u
```

**Step 2.5b: Snapshot to match the existing shape.**

If kinds match exactly, use the bundle verbatim:
```bash
kubectl kustomize config/crd  > /tmp/migraine-operator-crd.yaml
kubectl kustomize config/rbac > /tmp/migraine-operator-rbac.yaml
```

If the bundle has EXTRA kinds (e.g. auth-proxy ClusterRoleBinding, webhook patches, kustomize-injected ConfigMaps), narrow to the kinds the existing snapshots used:
```bash
# Example: keep only CRD
kubectl kustomize config/crd | yq 'select(.kind == "CustomResourceDefinition")' > /tmp/migraine-operator-crd.yaml
# Example: keep only the operator's Role/RoleBinding (skip auth-proxy)
kubectl kustomize config/rbac | yq 'select(.kind | test("^(ClusterRole|ClusterRoleBinding|Role|RoleBinding|ServiceAccount)$")) | select((.metadata.name // "") | test("auth-proxy") | not)' > /tmp/migraine-operator-rbac.yaml
```

Guard against the silent-empty case (yq selectors that match nothing produce a 0-byte file):
```bash
[ -s /tmp/migraine-operator-crd.yaml ]  || { echo "empty CRD snapshot — yq filter dropped everything"; exit 1; }
[ -s /tmp/migraine-operator-rbac.yaml ] || { echo "empty RBAC snapshot — yq filter dropped everything"; exit 1; }
```

Also grep for unresolved kustomize vars before copying:
```bash
grep -E '\$\([A-Z_]+\)' /tmp/migraine-operator-{crd,rbac}.yaml || echo "OK: no unresolved vars"
```
If unresolved vars are present, hand-substitute or strip the offending block — DO NOT push unresolved `$(VAR)` strings into the Terraform manifest.

**Step 2.5c: Copy into infra + diff.**
```bash
cp /tmp/migraine-operator-crd.yaml  /home/nik/go/src/gitlab.com/fuud/infra/terraform/modules/platform/manifests/migraine-operator/crd.yaml
cp /tmp/migraine-operator-rbac.yaml /home/nik/go/src/gitlab.com/fuud/infra/terraform/modules/platform/manifests/migraine-operator/rbac.yaml
cd /home/nik/go/src/gitlab.com/fuud/infra
git diff terraform/modules/platform/manifests/migraine-operator/
```

Expected diff vs the prior snapshot: every `migraine.thegorangers.com` → `migraine.gorangers.dev`, plus any genuine CRD-schema additions between v1.2.0 and v1.3.0 (likely none). Anything else (new ClusterRoleBindings, sidecar service accounts, unresolved vars) means the snapshot was too wide — narrow per 2.5b.

### Step 2.6: Bump operator image tag in Terraform

Find the operator image reference (likely under `terraform/modules/platform/migraine-operator.tf` or similar):
```bash
grep -rn "migraine-operator:1\.2" terraform/
```
Replace `1.2.0` → `1.3.0`.

### Step 2.7: terraform plan (advisory only — do NOT save the plan file)

```bash
cd terraform/environments/dev
export KUBECONFIG=/home/nik/go/src/gitlab.com/fuud/infra/terraform/environments/dev/kubeconfig-fuud-dev.yaml
source .env
terraform plan      # no -out=. The maintenance window re-plans immediately before apply.
```

Read the plan output. Expected:
- Operator deployment image updated to v1.3.0
- Old CRD (`migraine.thegorangers.com_migrainereleases`) replaced by new CRD (`migraine.gorangers.dev_migrainereleases`)
- RBAC objects updated

**Why no `-out=`:** Terraform saved-plan files go stale when underlying state changes (which it does any time anyone runs another `terraform apply` on the platform). The authoritative plan is the one generated INSIDE the maintenance window at Step 3.6. Re-planning is cheap.

**Do not apply** — apply is step 6 of the maintenance window.

### Step 2.8: Commit + push (open MR, but DO NOT MERGE)

```bash
git add -A
git commit -m "feat: bump migraine-operator to v1.3.0 + rename CRD group

Per docs/plans (in migraine-operator) 2026-05-24-crd-group-rename-design.md.
Hard cutover from migraine.thegorangers.com to migraine.gorangers.dev.

Coordinated with operator v1.3.0 release. DO NOT MERGE outside of the
maintenance window — Flux reconciles on merge, which is effectively
step 8 of the cutover.

go-service chart bumped to <new-minor> — chart consumers see a
breaking change in MigraineRelease apiVersion."

git push -u origin feat/migraine-operator-v1.3-crd-rename
```

Open the MR. `glab` (GitLab CLI) is convenient if installed:
```bash
command -v glab >/dev/null && \
  glab mr create --title "feat: migraine-operator v1.3 + CRD group rename" \
    --description "Coordinated cutover — see operator design doc. DO NOT MERGE until maintenance window starts." \
    --draft \
  || echo "glab not installed — use the GitLab web UI: paste the push URL from above and create a Draft MR there."
```

Mark the MR as **Draft** until the maintenance window starts (prevents accidental Flux trigger).

---

## Task 3: Maintenance window runbook

**Prerequisite:** Task 1 merged + `v1.3.0` released; Task 2 MR open as Draft.

Open the runbook in `/home/nik/go/src/github.com/thegorangers/migraine-operator/docs/migration-v1.0.md` for reference; substitute fuud-specific names below.

### Step 3.1: Pre-flight + apply-clean backup

```bash
export KUBECONFIG=/home/nik/go/src/gitlab.com/fuud/infra/terraform/environments/dev/kubeconfig-fuud-dev.yaml

# Every MR in terminal state?
kubectl get migrainerelease -A -o wide
# Expected: every MR shows Ready or Succeeded.

# Snapshot for rollback. `kubectl get -o yaml` dumps include status,
# resourceVersion, uid, creationTimestamp, managedFields — none of
# which round-trip cleanly through `kubectl apply -f`. Strip them so
# the backup is replay-safe. Requires `yq` v4 (https://github.com/mikefarah/yq).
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

Sanity check the backup:
```bash
grep -c "kind: MigraineRelease" /tmp/crd-rename-backup/backup-mr.yaml
# Expected: count matches `kubectl get migrainerelease -A --no-headers | wc -l`

# Replay-rehearsal (dry-run):
kubectl apply --dry-run=client -f /tmp/crd-rename-backup/backup-crd.yaml
# Expected: ".../migrainereleases.migraine.thegorangers.com created (dry run)"
```

### Step 3.2: Suspend Flux apps reconciliation

```bash
flux suspend kustomization apps -n flux-system
flux get kustomization apps -n flux-system
# Expected: Suspended=True
```

### Step 3.3: Delete old MRs (operator still running, so finalizers drain)

**Order matters:** delete MRs WITH the operator alive so its finalizer-removal loop runs. Scaling to 0 first creates a deadlock — no controller to remove finalizers, every MR hangs `Terminating`.

```bash
kubectl delete migrainerelease --all -A --cascade=foreground --wait=true --timeout=120s
```

Verify drain:
```bash
kubectl get migrainerelease -A
# Expected: no resources

# If any MR is still Terminating after the 120s wait, hand-patch:
kubectl get migrainerelease -A -o name | while read mr; do
  ns=$(echo "$mr" | awk -F/ '{print $1}')
  kubectl -n "$ns" patch "$mr" -p '{"metadata":{"finalizers":[]}}' --type=merge
done
```

### Step 3.4: Scale operator to 0

```bash
kubectl scale deployment migraine-operator -n migraine-system --replicas=0
kubectl wait --for=delete pod -l control-plane=controller-manager -n migraine-system --timeout=60s
```

### Step 3.5: Delete old CRD

```bash
kubectl delete crd migrainereleases.migraine.thegorangers.com
kubectl get crd | grep migraine
# Expected: no output
```

### Step 3.6: terraform apply (deploys new operator + new CRD)

**Re-plan inside the window — never reuse the Task 2.7 plan.**

```bash
cd /home/nik/go/src/gitlab.com/fuud/infra/terraform/environments/dev
source .env
terraform plan -out=/tmp/crd-rename.tfplan
# Eyeball the plan: same shape as Task 2.7 dry-run? (operator image v1.3.0, old CRD replaced by new CRD, RBAC updated). If anything unexpected, STOP — investigate before applying.
terraform apply /tmp/crd-rename.tfplan
```

Expected output: operator deployment image updated to v1.3.0, new CRD `migrainereleases.migraine.gorangers.dev` created, RBAC applied.

### Step 3.7: Wait for new operator + CRD Established + webhook serving

```bash
kubectl wait --for=condition=Established crd/migrainereleases.migraine.gorangers.dev --timeout=60s
kubectl wait --for=condition=Available deployment/migraine-operator -n migraine-system --timeout=120s
# Pod Ready ensures the webhook server inside the controller is listening.
kubectl wait --for=condition=Ready pod -l control-plane=controller-manager -n migraine-system --timeout=120s

# Webhook configs registered? Don't rely on resource-name grep — the
# configs may not have "migraine" in their name. Match on the rule's
# apiGroups instead.
kubectl get validatingwebhookconfiguration -o json \
  | jq -r '.items[] | .webhooks[] | select(.rules[]?.apiGroups[]? == "migraine.gorangers.dev") | .name'
# Expected: at least one webhook name printed.

kubectl get mutatingwebhookconfiguration -o json \
  | jq -r '.items[] | .webhooks[] | select(.rules[]?.apiGroups[]? == "migraine.gorangers.dev") | .name'
# Expected: at least one webhook name printed.

# If either is empty: the new operator's webhook configs didn't register —
# Flux resume in 3.9 will fail with `failed calling webhook ... connection
# refused`. Re-run terraform apply or check operator logs.
```

### Step 3.8: Merge fuud/infra MR

In the GitLab UI, mark the MR from Task 2 as **Ready** and merge it:
```bash
cd /home/nik/go/src/gitlab.com/fuud/infra
glab mr update <MR#> --ready
glab mr merge <MR#> --squash --remove-source-branch --yes
```

### Step 3.9: Resume Flux

```bash
flux resume kustomization apps -n flux-system
flux reconcile kustomization apps -n flux-system --with-source
```

Flux now reconciles every service's HelmRelease, which renders the new chart template (new `apiVersion`), which creates a new `MigraineRelease.migraine.gorangers.dev` per service.

### Step 3.10: Verify

```bash
kubectl get migrainerelease.migraine.gorangers.dev -A -o wide
# Expected: every service has its MR recreated; all eventually Ready.
```

Watch for ~3 minutes:
```bash
kubectl get migrainerelease.migraine.gorangers.dev -A --watch
```

Until every MR is in a terminal state. If any service's MR fails (e.g., migrations regression), investigate per `docs/troubleshooting.md` in the operator repo.

### Step 3.11: Sanity-check the dev cluster

```bash
# Old group should be gone:
kubectl api-resources --api-group=migraine.thegorangers.com
# Expected: no resources

# New group should be live:
kubectl api-resources --api-group=migraine.gorangers.dev
# Expected: migrainereleases listed
```

### Step 3.R: ROLLBACK (only run if some Step 3.x failed)

Use this if 3.6/3.7/3.8/3.9 fail and the cluster is in a partial state. Order matters:

```bash
# 1. Do NOT merge the fuud/infra MR (or revert it if already merged).
#    If merged, in GitLab UI: revert MR or push a revert commit, then
#    flux suspend & wait for state.

# 2. Roll operator image back to v1.2.0:
cd /home/nik/go/src/gitlab.com/fuud/infra/terraform/environments/dev
# Hand-edit the migraine-operator image tag back to "1.2.0" in the relevant .tf
# (or check out the prior commit of that file):
git checkout HEAD~1 -- ../../modules/platform/migraine-operator.tf  # adjust path
terraform plan -out=/tmp/crd-rollback.tfplan
terraform apply /tmp/crd-rollback.tfplan

# 3. Re-create old CRD and MRs from the cleaned backup:
kubectl apply -f /tmp/crd-rename-backup/backup-crd.yaml
kubectl wait --for=condition=Established crd/migrainereleases.migraine.thegorangers.com --timeout=60s
kubectl apply -f /tmp/crd-rename-backup/backup-mr.yaml

# 4. Resume Flux (only after operator + CRD + MRs all back):
flux resume kustomization apps -n flux-system
flux reconcile kustomization apps -n flux-system --with-source

# 5. Verify dev cluster matches pre-cutover state:
kubectl get migrainerelease.migraine.thegorangers.com -A
```

If rollback itself fails, the dev cluster is wedged — file an issue with: terraform state output, operator pod logs, full output of every Step 3.x command that ran. The maintenance window assumed Strategy A's "lose MR status history" acceptable in dev; full unwedging is manual.

---

## Task 4: migraine CLI doc tweak

**Repo:** `/home/nik/go/src/github.com/thegorangers/migraine`. Default `master`.

Low priority; can land any time after Task 1. Does not gate the maintenance window.

### Step 4.1: Branch + edit

```bash
cd /home/nik/go/src/github.com/thegorangers/migraine
git checkout master && git pull --ff-only
git checkout -b docs/crd-group-rename
```

**File:** `docs/user_guide.md`

Replace `apiVersion: migraine.thegorangers.com/v1alpha1` → `apiVersion: migraine.gorangers.dev/v1alpha1` (1 occurrence per earlier grep).

**Files:** `docs/plans/2026-03-01-*`, `docs/plans/2026-05-17-*`

**Do not modify** — these are historical design docs, snapshots of decisions at a point in time. Per the design doc, intentionally left as-is.

### Step 4.2: Commit + PR + merge

```bash
git add docs/user_guide.md
git commit -m "docs: update K8s API group reference to migraine.gorangers.dev

Reflects the operator v1.3.0 CRD group rename. Historical design docs
under docs/plans/2026-03-* and 2026-05-17-* deliberately left untouched
as snapshots."

git push -u origin docs/crd-group-rename
gh pr create --title "docs: K8s API group → migraine.gorangers.dev" --body "Aligns user_guide.md with operator v1.3.0 CRD group rename. Historical design docs left as snapshots per the rename design."
```

After CI green:
```bash
gh pr merge <PR#> --squash --delete-branch
```

---

## Done criteria

- migraine-operator: `v1.3.0` tagged, release pipeline green, image at `ghcr.io/thegorangers/migraine-operator:1.3.0` signed (per existing release-verify workflow).
- fuud/infra: MR merged, Terraform applied, `kubectl api-resources --api-group=migraine.thegorangers.com` returns empty.
- fuud dev cluster: every service has a `MigraineRelease.migraine.gorangers.dev` in `Ready`.
- migraine CLI: `docs/user_guide.md` updated and merged to master.
- `docs/migration-v1.0.md` exists in the operator repo, linked from RELEASE.md.

---

## Out of scope (do not do in these PRs)

- Renaming the CRD `Kind` (`MigraineRelease` stays).
- Renaming the GitHub org (`thegorangers/...` import paths stay).
- Backfilling design docs with the new group (intentionally historical).
- Conversion shim for users with prior `migraine.thegorangers.com` CRs — covered by the documented migration recipe, no code path.
- Updating the operator's `LeaderElectionID` if it does not currently embed the domain — verify in Step 1.8; do not invent.

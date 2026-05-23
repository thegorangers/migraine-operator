# CRD API group rename — design

**Status:** approved by user 2026-05-24. Implementation in follow-up plan + PRs.

## Context

The CRD API group was scaffolded as `migraine.thegorangers.com`. The
`thegorangers.com` domain does not exist; the real domain is
`gorangers.dev` (mailbox `security@gorangers.dev` is live and verified
end-to-end). The mismatch surfaced during the OSS v1.0 pre-launch gate
audit when fixing SECURITY.md mailbox references.

The K8s API group is part of the public API surface — for OSS v1.0
(public launch) we want a group that resolves to a real domain we
control.

## Constraint that drives the strategy

Kubernetes CRD `group` is part of CRD identity. `migraine.thegorangers.com`
and `migraine.gorangers.dev` are **two different CRDs**. The conversion
webhook converts between `versions` of one CRD, not across groups, so
we cannot ship a v1beta1 → v1beta1 cross-group converter.

## Strategy: hard cutover (Strategy A)

- The only consumer is the fuud dev cluster (operator repo is private
  until the public v1.0 launch).
- Hard cutover during a single maintenance window in dev is acceptable:
  we lose `MigraineRelease` status history (acceptable in dev) and avoid
  a parallel-CRD mirror controller (Strategy B) we'd otherwise carry
  forever.
- For OSS users post-v1.0: this IS the v1.0 release. There are no prior
  external users; the new group is the only one anyone sees from day
  one. We still ship a documented migration recipe (`docs/migration-v1.0.md`)
  for any internal-tester edge case.

**Rejected: Strategy B (parallel CRDs + mirror controller).** Overkill
for a single consumer; adds operator complexity that has to live in the
codebase indefinitely; introduces ambiguity if a user writes to both
groups.

**Rejected: Strategy C (clean operator + kubectl-based dump/sed/apply
script).** Defensible alternative, but for a single dev-cluster consumer
the cutover is the same number of `kubectl` commands either way, and
the explicit cutover sequence below is clearer than a generic dump
script.

## Operator changes (Section 1 §operator from chat)

Single commit in migraine-operator, regenerate everything kubebuilder
ships:

1. `PROJECT` — `domain: gorangers.dev` (both top-level and each
   `resources[]` entry).
2. `api/v1alpha1/groupversion_info.go` and `api/v1beta1/groupversion_info.go`
   — `+groupName=migraine.gorangers.dev` kubebuilder annotation and
   `GroupVersion = schema.GroupVersion{Group: "migraine.gorangers.dev", …}`.
3. `internal/webhook/v1beta1/migrainerelease_webhook.go` —
   `+kubebuilder:webhook` annotations: `path=/validate-migraine-gorangers-dev-v1beta1-migrainerelease`,
   `path=/mutate-migraine-gorangers-dev-v1beta1-migrainerelease`,
   `groups=migraine.gorangers.dev`. Run `make manifests` to regenerate
   `config/webhook/manifests.yaml`.
4. `config/rbac/` — `role.yaml`, `migrainerelease_admin_role.yaml`,
   `migrainerelease_editor_role.yaml`, `migrainerelease_viewer_role.yaml`
   — `apiGroups: [migraine.gorangers.dev]`.
5. `config/crd/kustomization.yaml` — rename
   `bases/migraine.thegorangers.com_migrainereleases.yaml` →
   `bases/migraine.gorangers.dev_migrainereleases.yaml` and update the
   `resources:` list. Regenerate the CRD base via `make manifests`.
6. `cmd/main.go` — `LeaderElectionID` (if it references the domain;
   verify at implementation time).
7. Label and annotation keys: grep operator code and config for
   `migraine.thegorangers.com/` (as a label-prefix) and rename to
   `migraine.gorangers.dev/`.
8. `README.md`, `RELEASE.md` — all docs examples updated to the new
   group; add a "v1.3.0 breaks the CRD API group" callout near the top
   of RELEASE.md and the upgrade section.

**Repo Go import paths (`github.com/thegorangers/migraine-operator/...`)
do NOT change** — those reflect the GitHub org, not the K8s domain.

## fuud/infra changes (separate MR, MERGED only during maintenance window)

1. `helm-charts/go-service/templates/migrainerelease.yaml` —
   `apiVersion: migraine.gorangers.dev/v1alpha1`.
2. Bump `go-service` chart version (the API change is breaking for
   chart consumers — every chart user will get a new MR group).
3. `apps/dev/product-service/migrainerelease.yaml` —
   `apiVersion: migraine.gorangers.dev/v1alpha1`.
4. Bump operator image in Terraform: `v1.2.0` → `v1.3.0` (under
   `terraform/modules/platform/manifests/migraine-operator/`).

This MR must NOT merge before the maintenance window — Flux reconciles
on merge, which is effectively step 7 of the cutover.

## migraine CLI changes (separate PR, low priority)

1. `docs/user_guide.md` — example `apiVersion: migraine.gorangers.dev/v1alpha1`.
2. Design docs under `docs/plans/2026-03-01-*` and
   `docs/plans/2026-05-17-*` — leave as historical (do not rewrite).

This PR can land any time after operator v1.3.0 is tagged; it doesn't
gate the cutover.

## Cutover sequence (Section 2 from chat)

**Pre-flight:**

1. Confirm no in-flight migrations:
   `kubectl get migrainerelease -A -o wide` — every MR in `Ready` /
   `Succeeded` / equivalent terminal state.
2. Snapshot for rollback:
   `kubectl get migrainerelease -A -o yaml > backup-mr.yaml`
   `kubectl get crd migrainereleases.migraine.thegorangers.com -o yaml > backup-crd.yaml`

**Cutover (order is critical):**

1. `flux suspend kustomization apps -n flux-system` — freeze Flux so it
   does not re-create old-group MRs after deletion.
2. Scale the running operator deployment to 0 replicas (it can't
   reconcile a CRD that's about to be deleted, and we don't want it
   re-creating finalizers).
3. `kubectl delete migrainerelease --all -A --cascade=foreground` —
   delete all CRs (finalizers should clear if the operator is scaled to
   0; if it hangs, `kubectl patch ... -p '{"metadata":{"finalizers":[]}}' --type=merge`).
4. `kubectl delete crd migrainereleases.migraine.thegorangers.com`.
5. Apply operator v1.3.0 via Terraform (`terraform apply` in
   `infra/terraform/environments/dev`): new CRD
   `migrainereleases.migraine.gorangers.dev`, new RBAC, new webhook
   configs.
6. Wait for the new operator pod to be `Ready` and the new CRD to be
   `Established` (`kubectl wait --for=condition=Established crd/migrainereleases.migraine.gorangers.dev --timeout=60s`).
7. Merge the fuud/infra MR (this updates the shared chart + apps).
   Flux reconciles and recreates every MR under the new group from the
   chart templates.
8. `flux resume kustomization apps -n flux-system`.
9. Verify:
   `kubectl get migrainerelease.migraine.gorangers.dev -A`
   — every service should have its MR recreated with the new group;
   wait for each to reach `Ready`.

**Rollback (if any step fails):**

1. Replay the saved CRD + MR YAML through
   `sed 's|migraine.gorangers.dev|migraine.thegorangers.com|g'` and
   `kubectl apply -f -`.
2. Roll the operator image back to `v1.2.0` in Terraform.
3. Revert the fuud/infra MR (or do not merge it if cutover failed
   before step 7).

## OSS user migration recipe

Ship `docs/migration-v1.0.md` in the operator repo with the same 9-step
recipe, parameterized for an arbitrary cluster. Linked from RELEASE.md
upgrade section.

## Version semantics

- **migraine-operator: `v1.3.0`.** User-confirmed. The repo is still
  private and the only consumer is the fuud dev cluster (one operator
  in one author's environment); there is no external user for whom the
  CRD-group change can be a breaking surprise. v1.x operator was
  effectively early-access; "v1.0 stability" begins with the OSS
  launch, which is exactly the release that ships the renamed group.
  RELEASE.md still calls this out explicitly in the upgrade section so
  any future semver-strict reader walking the history is not surprised.
- **migraine CLI: unchanged tag plan.** This rename does not affect
  CLI semantics; the doc tweak in `user_guide.md` is part of whatever
  CLI release happens next (≥ v0.6 or v1.0).
- **fuud/infra `go-service` chart: minor bump.** Chart-API consumers
  (every fuud service using the chart) see a breaking change in the
  rendered MR `apiVersion`; minor bump signals that without forcing
  major.

## Out of scope

- **Rename CRD `Kind` or operator name.** `MigraineRelease` / "migraine"
  stay. The «Соня» brand from the FUUD memory is the FUUD-consumer
  brand, not the OSS-tool brand; tool stays "migraine".
- **Domain rename of GitHub org.** GitHub org stays `thegorangers`;
  only the K8s API domain reflects the real DNS.
- **Conversion across groups for any historical CRs.** Strategy A
  accepts losing dev-cluster MR status history. No bridging shim.

## Risks

- **Operator can't drain its finalizers fast enough during step 3.**
  Mitigation: scale operator to 0 before delete (step 2), then
  hand-patch finalizers to `[]` if any MR hangs. Documented in the
  cutover sequence.
- **fuud/infra Helm chart consumers in environments other than dev.**
  Mitigation: per memory, only dev cluster runs the operator today.
  Verify before merging the chart bump that no staging/prod env has
  HelmReleases of `go-service` deployed.
- **OSS user with prior `migraine.thegorangers.com` CRs (early-access
  tester).** Mitigation: shipped migration recipe in `docs/migration-v1.0.md`;
  RELEASE.md upgrade section says "if you ever installed a pre-v1.3
  operator, follow `docs/migration-v1.0.md` before upgrading".

## Approval

User-confirmed in chat 2026-05-24:

- Timing: rename now in operator v1.3.0 (= v1.0 OSS launch candidate).
- Strategy: A (hard cutover in fuud dev + clean operator).
- Cutover sequence as documented.
- Operator tag: `v1.3.0` with RELEASE.md upgrade callout.

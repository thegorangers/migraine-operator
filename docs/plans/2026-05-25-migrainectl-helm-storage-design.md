# Design: `migrainectl` CLI — `helm-storage` toolkit

**Date:** 2026-05-25
**Status:** Approved
**Author:** brainstorm session (theapologiz@gmail.com)
**Related:** [post-v1 roadmap](../../../migraine/docs/plans/2026-05-25-post-v1-roadmap-design.md) "Cross-cutting / Tooling"; [CRD group rename](2026-05-24-crd-group-rename-design.md); memory `feedback_helm_storage_apiversion_cache`.

## Problem

Renaming a CRD API group (operator v1.3 cutover: `migraine.thegorangers.com` → `migraine.gorangers.dev`) makes every subsequent `helm upgrade` against a release that previously rendered the old group fail with:

```
no matches for kind "MigraineRelease" in version "old-group/v1alpha1"
```

The chart template + Flux reconciliation are insufficient: Helm reads the prior applied manifest from the Secret `sh.helm.release.v1.<release>.v<rev>` (field `data.release` = base64×2 of gzip of JSON), and the manifest blob has the old `apiVersion` baked in. Helm tries to GET the old-group object before computing diff, fails NoMatch, aborts.

During v1.3 cutover this was patched with an ad-hoc Python script (preserved in `feedback_helm_storage_apiversion_cache`). The script worked but is undiscoverable, undocumented, hard to test, and will be needed again at operator v2.0 (CRD `v1alpha1` → `v1`).

## Goal

Ship a first-class CLI command that automates the Helm-storage rewrite, with proper dry-run, idempotency, mass-mode (all namespaces), and unit/integration test coverage. Tool must work for any CRD group rename in any Helm-managed cluster, not just MigraineRelease.

## Preconditions

The tool assumes the cluster meets these conditions; failure modes outside them are out of scope:

- **Helm v3 storage** (Secrets, not ConfigMaps). Helm v2 EOL'd; not supported.
- **No admission webhook on Helm Secrets.** Some clusters install Kyverno/Gatekeeper policies marking `type=helm.sh/release.v1` Secrets as immutable or auto-rejecting `Update`. If present, `migrainectl` Updates will fail; user must temporarily exempt the namespace. Documented in `--help` and runbook.
- **No Helm-side integrity check on `data.release`.** Verified against `helm/helm` `pkg/storage/driver/secrets.go`: the release payload is the only field Helm reads; there is no separate checksum field validated at upgrade time. Substituting bytes in `release.manifest` and re-encoding produces a payload Helm accepts. **This must be re-verified at every Helm major version bump.**
- **YAML quoting in manifest.** Substring replacement on `manifest` matches `apiVersion: foo.example.com/` literally. Charts that render `apiVersion: "foo.example.com/v1"` (quoted) will not match the default substitution. `fix-apiversion` applies both quoted and unquoted variants. Custom `patch --replace` is caller's responsibility.

## RBAC

Minimum permissions the user/ServiceAccount running `migrainectl` needs:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: migrainectl-helm-storage
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get", "list", "update"]
    # update is required; patch is insufficient because Helm release Secrets
    # use immutable-by-default mode in some setups and we replace the whole
    # `release` data field.
```

`--all-namespaces` requires cluster-scope binding; single-release mode can be namespace-scoped via a `Role` + `RoleBinding`.

## Non-goals

- Web UI / interactive TUI.
- Backup of patched Secrets (operator can re-deploy from chart if something goes wrong; `--dry-run` is the safety mechanism).
- Helm v2 (`configmaps` storage) — EOL, explicitly unsupported.
- Validating that the new apiVersion's CRD actually exists in the cluster — caller's responsibility.
- Touching `release.config` (values) or `release.chart` payload — only `release.manifest` is rewritten.

## Decisions (with rationale)

| # | Decision | Why |
|---|----------|-----|
| 1 | Lives in `migraine-operator` repo, not `migraine` CLI | Operator already depends on `client-go`; migraine CLI is a pure DB tool — adding k8s deps there would bloat the binary (~15-25 MB) and dilute scope. The tool semantically belongs near CRD lifecycle. |
| 2 | Separate binary `cmd/migrainectl/`, not a cobra subcommand of operator-manager | Keeps controller-manager `cmd/main.go` untouched (avoids ENTRYPOINT/chart breaking changes). Both binaries build from one repo, share release pipeline. |
| 3 | Toolkit (`get` / `patch` / `fix-apiversion`), not single command | Modest extra surface buys composability — `patch` works for any string substitution, `fix-apiversion` is a thin convenience wrapper. Future renames (annotation keys, label values) reuse `patch`. |
| 4 | Patch only the latest `deployed` revision by default; no `--all-revisions` flag | That's the only revision Helm consults at upgrade. Older revisions are history; rewriting them makes history lie. Post-CRD-rename `helm rollback` to a pre-rename revision is impossible anyway. YAGNI. |
| 5 | `--all-namespaces` + `--label-selector` for mass-mode | Real use case (CRD rename across dozens of services) makes one-release-per-invocation painful. Label-selector keeps the door open for mixed clusters. |
| 6 | `--dry-run` (default off) + automatic idempotency | These two are the entire safety story. No backup secret, no interactive confirm — `--dry-run` covers "show me first"; idempotency (`changed=false` when no substitutions match) covers retry pipelines. |
| 7 | `k8s.io/client-go` (not `kubectl exec` wrapper) | Operator already depends on it (zero new deps). Native typed API, kubeconfig auto-discovery, `fake.Clientset` for tests. |
| 8 | First version tagged `migrainectl/v0.1.0` (separate tag prefix from operator) | Independent release cadence, no version coupling to operator. |

## Architecture

### Repo layout

```
cmd/
  main.go                          # operator manager (unchanged)
  migrainectl/
    main.go                        # cobra root + global flags
    helmstorage/
      cmd.go                       # parent `helm-storage` group
      get.go
      patch.go
      fix_apiversion.go
      *_test.go                    # integration via fake.Clientset
internal/
  helmstorage/
    decoder.go                     # base64×2 → gunzip → JSON ↔ inverse
    finder.go                      # latest-deployed lookup, --all-namespaces walk
    patcher.go                     # in-memory manifest rewrite + Update call
    diff.go                        # unified diff for --dry-run
    testdata/
      release-v1.b64               # sanitized golden fixture
    *_test.go                      # pure unit tests (no k8s)
```

`internal/helmstorage` is cluster-agnostic pure logic; cmd-layer wires it to `client-go`.

### Helm storage format

- Secret name: `sh.helm.release.v1.<release>.v<rev>`
- Labels: `owner=helm`, `name=<release>`, `status=deployed|superseded|failed|...`, `version=<rev>`
- `data.release`: `base64(base64(gzip(json)))`. Outer base64 = standard k8s Secret encoding (auto-stripped by `kubectl -o jsonpath=`); inner base64 + gzip = Helm-specific.
- JSON: `{ "name", "info", "chart", "manifest": "<YAML stream>", "version", "namespace", "config" }`. We modify only `manifest`.

### CLI surface

```
migrainectl helm-storage get <release> -n NAMESPACE
    [--revision N]                       # default: latest deployed
    [-o json|yaml|manifest]              # default: json

migrainectl helm-storage patch <release> -n NAMESPACE
    --replace OLD=NEW                    # repeatable
    [--dry-run]

migrainectl helm-storage fix-apiversion
    --from OLD_GROUP --to NEW_GROUP
    ( --release R -n NS | --all-namespaces [--label-selector S] )
    [--dry-run]
```

Persistent flags: `--kubeconfig`, `--context`, `-v/--verbose`, `--log-format=text|json`.

### Error behavior

Cobra returns exit 1 on any `RunE` error by default. Distinct exit codes require typed-error mapping in `cmd/migrainectl/main.go`:

```go
type ExitErr struct{ Code int; Err error }
func (e *ExitErr) Error() string { return e.Err.Error() }
// in main(): if e := root.Execute(); e != nil { if x, ok := e.(*ExitErr); ok { os.Exit(x.Code) }; os.Exit(1) }
```

| Case | Exit | stderr |
|------|------|--------|
| Release not found | 2 | `release <X> not found in namespace <Y>` |
| Substitution finds nothing (already migrated) | 0 | `skip: already migrated` (logged, not error) |
| Multiple `deployed` revisions (defensive — shouldn't happen) | 3 | `multiple deployed revisions; specify --revision` |
| Mass-mode partial failure | 1 | summary of failed namespaces; successful ones still patched |
| `client-go` API error | 4 | wrapped error |

### Signal handling

Root command wraps `cmd.ExecuteContext` with `signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)`. In mass-mode the loop checks `ctx.Err()` between targets; on SIGINT the in-flight `Update` completes, remaining targets are skipped, summary reports `<N> not attempted (interrupted)`, exit 130.

### Dry-run secret-leak warning

`--dry-run` prints the manifest diff to stdout. Helm-rendered manifests can embed `Secret` resources with base64 values. In mass-mode across CI/shared terminals this leaks plaintext-of-base64 secrets to logs. Documented in `--help` and runbook; users with sensitive charts should redirect dry-run output to a file with restricted permissions (`umask 077; ... > /tmp/diff`).

### Key types (sketch)

```go
// internal/helmstorage
type Release struct {
    Name      string         `json:"name"`
    Manifest  string         `json:"manifest"`
    // ...
    Extra     map[string]any `json:",inline"`   // forward-compat for unknown Helm fields
}

type Replacement struct{ Old, New string }

type Target struct {
    Namespace, Release string
    Revision          int32
    SecretName        string
}

type Result struct {
    Target  Target
    Changed bool
    Diff    string         // populated only with dry-run
    Err     error
}

func Decode(raw []byte) (*Release, error)
func Encode(r *Release) ([]byte, error)

func FindLatestDeployed(ctx, kc kubernetes.Interface, ns, release string) (*Target, error)
func ListAllDeployed(ctx, kc kubernetes.Interface, labelSelector string) ([]Target, error)

func ApplyReplacements(manifest string, reps []Replacement) (newManifest string, changed bool)
func Patch(ctx, kc kubernetes.Interface, t Target, reps []Replacement, dryRun bool) Result
```

`fix-apiversion` is a tiny wrapper that builds one `Replacement{Old: "apiVersion: "+from+"/", New: "apiVersion: "+to+"/"}` and dispatches to single-release or mass-mode flow.

## Testing strategy

### Unit (`internal/helmstorage`)

- **Decoder**: round-trip on golden fixture (`testdata/release-v1.b64`, sanitized dump from dev cluster). Edge cases: empty manifest, ~500KB manifest.
- **Patcher** table-driven:
  - single replacement matches → `changed=true`
  - no match → `changed=false` (idempotency)
  - multiple replacements, partial match → `changed=true`
  - overlapping → defined order (input order)
  - real apiVersion rewrite on golden fixture
- **Diff** formatting smoke

### Integration (`cmd/migrainectl/helmstorage`)

Use `k8s.io/client-go/kubernetes/fake.Clientset` (no testcontainers / envtest — overkill for a CLI):

- `fix-apiversion --release X -n Y` → Update called with correct new body
- `fix-apiversion --all-namespaces` with 3 prepared secrets → 3 Updates
- `--dry-run` → zero Updates, stdout has diff
- Idempotent re-run → second invocation = 0 Updates, exit 0
- Release not found → exit 2
- Mass-mode with one injected Update failure → exit 1, others patched, correct summary

### Fixture sanitization

`hack/sanitize-helm-fixture.sh`: takes raw `kubectl -o jsonpath` output, decodes, scrubs hostnames + image SHAs + secrets, re-encodes, commits to `testdata/`.

### Coverage targets

- `internal/helmstorage`: 80%+
- `cmd/migrainectl/helmstorage`: 60%+ (cobra glue is partially exercised)

## Release & rollout

### Build pipeline

- Extend `.github/workflows/release.yml` (or `.goreleaser.yml`) with second build target `migrainectl`.
- Artifacts on GitHub Release: `migrainectl_<os>_<arch>.tar.gz` for linux/{amd64,arm64}, darwin/{amd64,arm64}. Skip Windows.
- Docker image: `ghcr.io/thegorangers/migrainectl:<tag>` (multi-arch, distroless base) for ephemeral `kubectl run --rm migrainectl --image=... -- helm-storage ...` use.
- No Helm chart for migrainectl (one-shot CLI, not daemon).

### Versioning

- First release: tag `migrainectl/v0.1.0` (separate prefix from `operator/vX.Y.Z`).
- SemVer: minor bumps for new subcommands, patch for fixes.
- No version coupling to operator.

### Documentation

- `docs/migrainectl/README.md` — overview + per-command reference (generate via `cobra-doc`).
- `docs/runbooks/crd-group-rename.md` — update step "rewrite Helm storage" to `migrainectl helm-storage fix-apiversion --all-namespaces ...`.
- `CHANGELOG.md` — new `migrainectl v0.1.0` section.
- `migraine/docs/plans/2026-05-25-post-v1-roadmap-design.md` — cross out the `helm-fix-apiversion` line under Cross-cutting / Tooling, link here.
- Memory updates: new `migrainectl_released.md`; mark `feedback_helm_storage_apiversion_cache` Python snippet as deprecated → "use `migrainectl helm-storage fix-apiversion`".

### Smoke validation (manual, post-release in dev cluster)

1. `helm install foo my-chart -n smoke-test` with template containing CRD object of group `old.example.com/v1`.
2. Apply CRD `new.example.com/v1`; update chart template to new group.
3. `helm upgrade foo` → expected fail with `no matches for kind ...`.
4. `migrainectl helm-storage fix-apiversion --release foo -n smoke-test --from old.example.com --to new.example.com --dry-run` → inspect diff.
5. Re-run without `--dry-run`; repeat `helm upgrade foo` → success.
6. Re-run `fix-apiversion` → exit 0, `already migrated`.
7. If all 6 green → promote pre-release tag to stable.

## Acceptance criteria

- [ ] All unit + integration tests green in CI
- [ ] Manual smoke scenario above passes
- [ ] `docs/migrainectl/README.md` published
- [ ] `docs/runbooks/crd-group-rename.md` updated
- [ ] migraine post-v1 roadmap updated to reference this design
- [ ] Memory entries (`migrainectl_released.md`, deprecation note on `feedback_helm_storage_apiversion_cache`) written

## Open questions

None — all 6 design decisions confirmed during brainstorm session 2026-05-25.

## Rejected alternatives

- **Put it in migraine CLI** (per original roadmap entry) — rejected: bloats binary with `client-go` deps, dilutes "DB migration tool" scope.
- **Standalone repo `migraine-helm-tools`** — rejected: CI/release overhead disproportionate to one command.
- **Single command, no toolkit** — rejected: `get`/`patch` primitives have independent value for debugging future Helm-storage weirdness.
- **`--all-revisions` flag** — rejected: rewriting history Secrets makes `helm history` lie; no real benefit because post-rename rollback is impossible anyway.
- **Backup secret before patch** — rejected: `--dry-run` is the safety mechanism; operator can re-render from chart if a real disaster strikes.
- **`kubectl exec` wrapper** instead of `client-go` — rejected: stringly-typed JSON parsing, requires kubectl in PATH, harder to test; operator-repo already has `client-go`.
- **Interactive `y/N` confirm in mass-mode** — rejected: `--dry-run` is the inspection mechanism; interactive prompts break CI usage.
- **`--backup-secret`** — rejected: `--dry-run` covers safety; backup Secrets confuse `helm history` and Helm garbage collection.

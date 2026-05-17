# Contributing to migraine-operator

Thanks for your interest. This is a small, solo-maintained project — keep PRs focused, tested, and easy to review.

## Prerequisites

- Go 1.25+ (see `go.mod`)
- Docker (envtest assets + e2e via kind)
- kubebuilder toolchain (`make` installs `setup-envtest`, `controller-gen`, etc. via `bin/`)
- `kubectl`, `kustomize`
- For webhook work (post-v1.0): [cert-manager](https://cert-manager.io/docs/installation/) installed on your local kind cluster — webhook serving certs are issued by cert-manager once that surface lands

## Build & test locally

The operator uses a `Makefile` (not Taskfile). Common targets:

```bash
make build         # compile manager binary
make manifests     # regenerate CRDs / RBAC / webhook manifests
make generate      # regenerate deepcopy
make test          # unit + envtest (controller integration)
make test-e2e      # e2e via kind (test/e2e/, ginkgo)
make lint          # golangci-lint v2.8.0
make lint-fix      # autofix where possible
```

Run `make manifests generate` after touching any `*_types.go` or kubebuilder marker. CI will fail otherwise.

## Code style

- `gofmt` + `golangci-lint v2.8.0` (config in `.golangci.yml`). `make lint` must be clean.
- Standard Go naming. Exported identifiers get doc comments.
- Keep controllers thin; push logic into helpers that are unit-testable with `client/fake`.

## Tests

TDD is encouraged. Three layers:

- **Unit** — `testify` + `sigs.k8s.io/controller-runtime/pkg/client/fake`. Fast, no Docker.
- **Controller integration** — envtest (real API server, no kubelet). Lives next to controllers, runs under `make test`.
- **E2E** — `test/e2e/` (ginkgo, kind-backed). Runs under `make test-e2e`. Add an e2e case when behavior crosses the Job/operator boundary.

A new feature should land with at least unit coverage; controller-level changes need envtest.

## PR process

1. Open an issue first (or link an existing one). For anything that changes the CRD API, RBAC, or operator behavior in a user-visible way, file an issue with the `rfc:` prefix and a short design sketch before coding.
2. Branch off `master`. Keep PRs small.
3. Update `CHANGELOG.md` under `## [Unreleased]` (Keep-a-Changelog format) — `Added` / `Changed` / `Fixed` / `Security` / `Removed` as appropriate. Releases (`make release`) only flip `[Unreleased]` to a dated version.
4. Run `make manifests generate lint test` locally before pushing.
5. Fill in the PR template. Flag breaking changes explicitly (CRD schema, RBAC, manifest layout).

## RFCs

For major changes — new CRD, breaking API change, new controller, new external dependency (e.g. cert-manager going from optional to required) — open an issue titled `rfc: <topic>`. A short Goals / Non-goals / Sketch / Open questions writeup is enough; no template required.

## Security

Don't open public issues for security problems. See [`SECURITY.md`](SECURITY.md).

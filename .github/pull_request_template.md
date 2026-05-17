## Summary

<!-- One or two sentences. What does this change and why? -->

Fixes #

## Changes

- 

## Tests

- [ ] Unit (`make test`)
- [ ] Controller integration / envtest (`make test`)
- [ ] E2E (`make test-e2e`)
- [ ] No tests (justify):

## Changelog

- [ ] Added an entry under `## [Unreleased]` in `CHANGELOG.md` (Added / Changed / Fixed / Security / Removed)
- [ ] Not user-visible — skipped

## Breaking change checklist

Tick every box that applies. Anything ticked requires a short migration note in the PR body and an `rfc:` issue if it wasn't already discussed.

- [ ] CRD schema change (added/removed/renamed field, changed validation)
- [ ] RBAC change (operator now needs new verbs / resources)
- [ ] Manifest layout change (Helm values, kustomize overlay, install path)
- [ ] Operator flag / env var added or removed
- [ ] New runtime dependency (e.g. cert-manager)
- [ ] None of the above

## Pre-flight

- [ ] `make manifests generate` — no diff left uncommitted
- [ ] `make lint` clean
- [ ] `make test` passes locally

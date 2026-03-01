# migraine-operator

K8s operator for atomic, GitOps-native database migrations. Runs [migraine](https://github.com/thegorangers/migraine) CLI via Jobs, tracks migration status in CRD, and integrates with Flux/ArgoCD health checks.

## How it works

1. Define a `MigraineRelease` resource with `spec.tag` pointing to your app version
2. GitOps tool (Flux/ArgoCD) updates `spec.tag` on each release
3. Operator creates a Job that copies migrations from your app image and runs `migraine apply --tag <tag>`
4. Status conditions report success/failure — Flux kstatus and ArgoCD health checks react accordingly

## Quick start

### Install CRDs

    kubectl apply -k config/crd

### Deploy operator

    make deploy IMG=ghcr.io/thegorangers/migraine-operator:latest

### Create a MigraineRelease

    kubectl apply -f config/samples/migraine_v1alpha1_migrainerelease.yaml

### Check status

    kubectl get migrainereleases

## GitOps integration

### Flux CD

Works out of the box. Flux kstatus natively reads `status.conditions` — no extra configuration needed.

### ArgoCD

ArgoCD 2.6+ automatically reads standard `status.conditions` (`metav1.Condition`). No custom health check needed.

## CRD Reference

See [design doc](https://github.com/thegorangers/migraine/blob/master/docs/plans/2026-03-01-k8s-operator-design.md) for full CRD specification, controller reconciliation flow, and GitOps integration details.

## Development

### Prerequisites

- Go 1.24+
- kubebuilder v4.13+
- Access to a K8s cluster

### Build and test

    make manifests generate
    go test ./... -v

### Run locally

    make install   # Install CRDs
    make run       # Run controller outside cluster

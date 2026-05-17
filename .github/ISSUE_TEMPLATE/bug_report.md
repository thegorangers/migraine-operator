---
name: Bug report
about: Report a defect in migraine-operator
title: ''
labels: bug
assignees: ''
---

## Environment

- **migraine-operator version / image**:
  ```
  kubectl get pod -n migraine-system -l app=migraine-operator \
    -o jsonpath='{.items[0].spec.containers[0].image}'
  ```
  Output:

- **Kubernetes version** (`kubectl version --short`):

- **migraine CLI image in use** (from `MigraineRelease` or operator config):

- **Install method**: Helm chart / kustomize / raw manifests / other:

## MigraineRelease spec (anonymized)

```yaml
# kubectl get migrainerelease <name> -n <ns> -o yaml
# Strip secrets, internal hostnames, real DSNs.
```

## Steps to reproduce

1.
2.
3.

## Expected behavior

## Actual behavior

## Operator logs

```
kubectl logs -n migraine-system -l app=migraine-operator --tail=200
```

```
<paste relevant slice>
```

## Migration Job state (if applicable)

```
kubectl get jobs -n <ns> -l migraine.thegorangers.io/release=<name>
kubectl describe job <job> -n <ns>
kubectl logs job/<job> -n <ns>
```

## Additional context

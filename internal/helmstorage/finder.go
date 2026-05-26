package helmstorage

import (
	"context"
	"fmt"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Target struct {
	Namespace  string
	Release    string
	Revision   int32
	SecretName string
}

type NotFoundError struct{ Namespace, Release string }

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("release %q not found in namespace %q", e.Release, e.Namespace)
}

type AmbiguousDeployedError struct {
	Namespace, Release string
	Count              int
}

func (e *AmbiguousDeployedError) Error() string {
	return fmt.Sprintf("release %q in namespace %q has %d deployed revisions; specify --revision",
		e.Release, e.Namespace, e.Count)
}

func FindLatestDeployed(ctx context.Context, kc kubernetes.Interface, ns, release string) (*Target, error) {
	sel := fmt.Sprintf("owner=helm,status=deployed,name=%s", release)
	secrets, err := kc.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", ns, err)
	}
	if len(secrets.Items) == 0 {
		return nil, &NotFoundError{Namespace: ns, Release: release}
	}
	if len(secrets.Items) > 1 {
		return nil, &AmbiguousDeployedError{Namespace: ns, Release: release, Count: len(secrets.Items)}
	}
	s := secrets.Items[0]
	v, err := strconv.Atoi(s.Labels["version"])
	if err != nil {
		return nil, fmt.Errorf("release %q has invalid version label %q: %w", release, s.Labels["version"], err)
	}
	return &Target{Namespace: s.Namespace, Release: release, Revision: int32(v), SecretName: s.Name}, nil
}

func FindByRevision(ctx context.Context, kc kubernetes.Interface, ns, release string, rev int32) (*Target, error) {
	sel := fmt.Sprintf("owner=helm,name=%s,version=%d", release, rev)
	secrets, err := kc.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", ns, err)
	}
	if len(secrets.Items) == 0 {
		return nil, &NotFoundError{Namespace: ns, Release: fmt.Sprintf("%s@v%d", release, rev)}
	}
	s := secrets.Items[0]
	return &Target{Namespace: s.Namespace, Release: release, Revision: rev, SecretName: s.Name}, nil
}

func ListAllDeployed(ctx context.Context, kc kubernetes.Interface, extraSelector string) ([]Target, error) {
	sel := "owner=helm,status=deployed"
	if extraSelector != "" {
		sel += "," + extraSelector
	}
	secrets, err := kc.CoreV1().Secrets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets cluster-wide: %w", err)
	}
	out := make([]Target, 0, len(secrets.Items))
	for _, s := range secrets.Items {
		v, err := strconv.Atoi(s.Labels["version"])
		if err != nil {
			continue
		}
		out = append(out, Target{
			Namespace:  s.Namespace,
			Release:    s.Labels["name"],
			Revision:   int32(v),
			SecretName: s.Name,
		})
	}
	return out, nil
}

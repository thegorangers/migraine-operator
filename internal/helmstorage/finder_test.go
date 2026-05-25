package helmstorage

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func newHelmSecret(name, ns, release, status, version string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels: map[string]string{
				"owner":   "helm",
				"name":    release,
				"status":  status,
				"version": version,
			},
		},
		Type: "helm.sh/release.v1",
		Data: data,
	}
}

func TestFindLatestDeployedReturnsTheOneDeployed(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "superseded", "1", nil),
		newHelmSecret("sh.helm.release.v1.foo.v2", "ns", "foo", "deployed", "2", nil),
		newHelmSecret("sh.helm.release.v1.foo.v3", "ns", "foo", "failed", "3", nil),
	)
	got, err := FindLatestDeployed(ctx, kc, "ns", "foo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || got.SecretName != "sh.helm.release.v1.foo.v2" {
		t.Errorf("got %+v", got)
	}
}

func TestFindLatestDeployedNotFound(t *testing.T) {
	kc := fake.NewSimpleClientset()
	_, err := FindLatestDeployed(context.Background(), kc, "ns", "missing")
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("expected NotFoundError, got %T %v", err, err)
	}
}

func TestFindLatestDeployedMultipleDeployedIsError(t *testing.T) {
	// Defensive: Helm should never have two `deployed` revisions, but if it
	// does (storage corruption), we refuse rather than guess.
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1", nil),
		newHelmSecret("sh.helm.release.v1.foo.v2", "ns", "foo", "deployed", "2", nil),
	)
	_, err := FindLatestDeployed(context.Background(), kc, "ns", "foo")
	var ad *AmbiguousDeployedError
	if !errors.As(err, &ad) {
		t.Fatalf("expected AmbiguousDeployedError, got %T %v", err, err)
	}
}

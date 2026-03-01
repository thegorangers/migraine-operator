package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestResolveTag_DirectTag(t *testing.T) {
	release := newTestRelease() // has Tag="v1.2.0"
	cl := fake.NewClientBuilder().WithScheme(newScheme()).Build()

	tag, err := resolveTag(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Equal(t, "v1.2.0", tag)
}

func TestResolveTag_FromConfigMap(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			TagFrom: &migrav1alpha1.TagFrom{
				ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{
					Name: "my-image",
					Key:  "tag",
				},
			},
			Source: migrav1alpha1.SourceSpec{Image: "img"},
			DSN:    migrav1alpha1.DSNSpec{SecretRef: migrav1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "my-image", Namespace: "default"},
		Data:       map[string]string{"tag": "v2.0.0"},
	}

	cl := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cm).Build()

	tag, err := resolveTag(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Equal(t, "v2.0.0", tag)
}

func TestResolveTag_ConfigMapNotFound(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			TagFrom: &migrav1alpha1.TagFrom{
				ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{
					Name: "missing",
					Key:  "tag",
				},
			},
			Source: migrav1alpha1.SourceSpec{Image: "img"},
			DSN:    migrav1alpha1.DSNSpec{SecretRef: migrav1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(newScheme()).Build()

	_, err := resolveTag(context.Background(), cl, release)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestResolveTag_KeyMissing(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			TagFrom: &migrav1alpha1.TagFrom{
				ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{
					Name: "my-image",
					Key:  "missing-key",
				},
			},
			Source: migrav1alpha1.SourceSpec{Image: "img"},
			DSN:    migrav1alpha1.DSNSpec{SecretRef: migrav1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "my-image", Namespace: "default"},
		Data:       map[string]string{"other": "val"},
	}
	cl := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cm).Build()

	_, err := resolveTag(context.Background(), cl, release)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "key")
}

func TestResolveTag_EmptyTagValue(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			TagFrom: &migrav1alpha1.TagFrom{
				ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{
					Name: "my-image",
					Key:  "tag",
				},
			},
			Source: migrav1alpha1.SourceSpec{Image: "img"},
			DSN:    migrav1alpha1.DSNSpec{SecretRef: migrav1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "my-image", Namespace: "default"},
		Data:       map[string]string{"tag": ""},
	}
	cl := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cm).Build()

	_, err := resolveTag(context.Background(), cl, release)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty")
}

func TestResolveTag_NeitherSet(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Source: migrav1alpha1.SourceSpec{Image: "img"},
			DSN:    migrav1alpha1.DSNSpec{SecretRef: migrav1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(newScheme()).Build()

	_, err := resolveTag(context.Background(), cl, release)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "either spec.tag or spec.tagFrom")
}

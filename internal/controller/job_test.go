package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newTestRelease() *migrav1alpha1.MigraineRelease {
	return &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations",
			Namespace: "production",
			UID:       "test-uid-123",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Tag: "v1.2.0",
			Source: migrav1alpha1.SourceSpec{
				Image: "registry.example.com/my-service",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1alpha1.DSNSpec{
				SecretRef: migrav1alpha1.SecretKeyRef{
					Name: "my-db-creds",
					Key:  "dsn",
				},
			},
		},
	}
}

func TestBuildMigrationJob_ImageSource(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release)

	// Job metadata
	assert.Equal(t, "production", job.Namespace)
	assert.Contains(t, job.GenerateName, "test-migrations-migrate-")
	assert.Equal(t, "test-migrations", job.Labels["migraine.thegorangers.com/release"])

	// Owner reference
	require.Len(t, job.OwnerReferences, 1)
	assert.Equal(t, "test-migrations", job.OwnerReferences[0].Name)
	assert.Equal(t, "MigraineRelease", job.OwnerReferences[0].Kind)

	// Init container copies migrations from app image
	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, "copy-migrations", initC.Name)
	assert.Equal(t, "registry.example.com/my-service:v1.2.0", initC.Image)

	// Main container runs migraine
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "migraine", mainC.Name)
	assert.Equal(t, "ghcr.io/thegorangers/migraine:alpine", mainC.Image)
	assert.Contains(t, mainC.Args, "--tag")
	assert.Contains(t, mainC.Args, "v1.2.0")

	// DSN from secret
	require.Len(t, mainC.Env, 1)
	assert.Equal(t, "MIGRAINE_DSN", mainC.Env[0].Name)
	assert.Equal(t, "my-db-creds", mainC.Env[0].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "dsn", mainC.Env[0].ValueFrom.SecretKeyRef.Key)

	// EmptyDir volume for image mode
	require.Len(t, job.Spec.Template.Spec.Volumes, 1)
	assert.Equal(t, "migrations", job.Spec.Template.Spec.Volumes[0].Name)
	assert.NotNil(t, job.Spec.Template.Spec.Volumes[0].EmptyDir)
}

func TestBuildMigrationJob_ConfigMapSource(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cm",
			Namespace: "default",
			UID:       "uid-cm",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Tag: "v2.0.0",
			Source: migrav1alpha1.SourceSpec{
				ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "my-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1alpha1.DSNSpec{
				SecretRef: migrav1alpha1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
	}

	job := buildMigrationJob(release)

	// No init containers for ConfigMap mode
	assert.Empty(t, job.Spec.Template.Spec.InitContainers)

	// ConfigMap volume
	require.Len(t, job.Spec.Template.Spec.Volumes, 1)
	vol := job.Spec.Template.Spec.Volumes[0]
	assert.Equal(t, "migrations", vol.Name)
	require.NotNil(t, vol.ConfigMap)
	assert.Equal(t, "my-migrations", vol.ConfigMap.Name)

	// Main container
	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Contains(t, mainC.Args, "v2.0.0")
}

func TestBuildMigrationJob_ImagePullSecrets(t *testing.T) {
	release := newTestRelease()
	release.Spec.ImagePullSecrets = []string{"gitlab-registry", "ghcr-pull-secret"}
	job := buildMigrationJob(release)

	require.Len(t, job.Spec.Template.Spec.ImagePullSecrets, 2)
	assert.Equal(t, "gitlab-registry", job.Spec.Template.Spec.ImagePullSecrets[0].Name)
	assert.Equal(t, "ghcr-pull-secret", job.Spec.Template.Spec.ImagePullSecrets[1].Name)
}

func TestBuildMigrationJob_DefaultPath(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source.Path = ""
	job := buildMigrationJob(release)

	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Contains(t, initC.Command, "/migrations")
}

func TestBuildMigrationJob_BackoffLimit(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release)

	require.NotNil(t, job.Spec.BackoffLimit)
	assert.Equal(t, int32(0), *job.Spec.BackoffLimit)
}

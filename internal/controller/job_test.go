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

func TestBuildMigrationJob(t *testing.T) {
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

	// Shared volume
	require.Len(t, job.Spec.Template.Spec.Volumes, 1)
	assert.Equal(t, "migrations", job.Spec.Template.Spec.Volumes[0].Name)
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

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
	job := buildMigrationJob(release, "", "test-job", "")

	// Job metadata
	assert.Equal(t, "production", job.Namespace)
	assert.Equal(t, "test-job", job.Name)
	assert.Equal(t, "test-migrations", job.Labels["migraine.gorangers.dev/release"])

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
	assert.Contains(t, mainC.Args, "apply")
	assert.Contains(t, mainC.Args, "--yes")
	assert.Contains(t, mainC.Args, "-d")
	assert.NotContains(t, mainC.Args, "--tag")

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

	job := buildMigrationJob(release, "", "test-job", "")

	// InitContainer untars migrations from ConfigMap
	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, "untar-migrations", initC.Name)
	assert.Equal(t, "busybox:1.37", initC.Image)
	assert.Contains(t, initC.Command[2], "base64 -d")
	assert.Contains(t, initC.Command[2], "tar -xf")
	require.Len(t, initC.VolumeMounts, 2)
	assert.Equal(t, "migrations-raw", initC.VolumeMounts[0].Name)
	assert.True(t, initC.VolumeMounts[0].ReadOnly)
	assert.Equal(t, "migrations", initC.VolumeMounts[1].Name)

	// Two volumes: ConfigMap (raw) + EmptyDir (extracted)
	require.Len(t, job.Spec.Template.Spec.Volumes, 2)
	assert.Equal(t, "migrations-raw", job.Spec.Template.Spec.Volumes[0].Name)
	require.NotNil(t, job.Spec.Template.Spec.Volumes[0].ConfigMap)
	assert.Equal(t, "my-migrations", job.Spec.Template.Spec.Volumes[0].ConfigMap.Name)
	assert.Equal(t, "migrations", job.Spec.Template.Spec.Volumes[1].Name)
	require.NotNil(t, job.Spec.Template.Spec.Volumes[1].EmptyDir)

	// Main container
	mainC := job.Spec.Template.Spec.Containers[0]
	assert.NotContains(t, mainC.Args, "--tag")
	assert.Contains(t, mainC.Args, "apply")
}

func TestBuildMigrationJob_ImagePullSecrets(t *testing.T) {
	release := newTestRelease()
	release.Spec.ImagePullSecrets = []string{"gitlab-registry", "ghcr-pull-secret"}
	job := buildMigrationJob(release, "", "test-job", "")

	require.Len(t, job.Spec.Template.Spec.ImagePullSecrets, 2)
	assert.Equal(t, "gitlab-registry", job.Spec.Template.Spec.ImagePullSecrets[0].Name)
	assert.Equal(t, "ghcr-pull-secret", job.Spec.Template.Spec.ImagePullSecrets[1].Name)
}

func TestBuildMigrationJob_DefaultPath(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source.Path = ""
	job := buildMigrationJob(release, "", "test-job", "")

	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Contains(t, initC.Command, "/migrations")
}

func TestBuildMigrationJob_BackoffLimit(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.BackoffLimit)
	assert.Equal(t, int32(0), *job.Spec.BackoffLimit)
}

func TestBuildMigrationJob_DefaultTTL(t *testing.T) {
	release := newTestRelease()
	release.Spec.JobTTLSecondsAfterFinished = nil
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, defaultJobTTL, *job.Spec.TTLSecondsAfterFinished)
}

func TestBuildMigrationJob_ExplicitTTL(t *testing.T) {
	release := newTestRelease()
	ttl := int32(3600)
	release.Spec.JobTTLSecondsAfterFinished = &ttl
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, int32(3600), *job.Spec.TTLSecondsAfterFinished)
}

func TestBuildMigrationJob_ZeroTTL(t *testing.T) {
	release := newTestRelease()
	zero := int32(0)
	release.Spec.JobTTLSecondsAfterFinished = &zero
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, int32(0), *job.Spec.TTLSecondsAfterFinished, "explicit 0 must be honored, not replaced by default")
}

func TestBuildMigrationJob_WithMigrationTag(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "v1.0.0", "test-job", "")

	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"apply", "--yes", "-d", "/work/migrations", "--tag", "v1.0.0"}, mainC.Args)
}

func TestBuildMigrationJob_WithoutMigrationTag(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "", "test-job", "")

	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"apply", "--yes", "-d", "/work/migrations"}, mainC.Args)
	assert.NotContains(t, mainC.Args, "--tag")
}

func TestMigrationJobName_DeterministicForSameInputs(t *testing.T) {
	a := migrationJobName("svc", "abc123", "v1.0.0", "sha256:xyz", "pipeline-42-job-100", "img")
	b := migrationJobName("svc", "abc123", "v1.0.0", "sha256:xyz", "pipeline-42-job-100", "img")
	assert.Equal(t, a, b, "same inputs must produce same job name (controller-runtime retry, stale cache)")
}

func TestMigrationJobName_DifferentDeployIdProducesDifferentName(t *testing.T) {
	// Rollback scenario: (tag, migrationTag, migrationsHash) identical to a previously-completed
	// Job, but deployId differs (GitLab retry assigns new CI_JOB_ID). Must produce a different name
	// so the operator creates a fresh Job instead of adopting the stale completed one.
	baseline := migrationJobName("payments-service", "55d699cf", "v0.0.2", "sha256:aaa", "2453429175-13923769741", "img")
	retry := migrationJobName("payments-service", "55d699cf", "v0.0.2", "sha256:aaa", "2453429175-13923986859", "img")
	assert.NotEqual(t, baseline, retry, "different deployId must produce different job name")
}

func TestMigrationJobName_EmptyDeployIdBackwardCompat(t *testing.T) {
	// Services on old CI without deployId: empty string, deterministic behavior preserved.
	a := migrationJobName("svc", "tag1", "v1", "sha:x", "", "img")
	b := migrationJobName("svc", "tag1", "v1", "sha:x", "", "img")
	assert.Equal(t, a, b)
}

func TestMigrationJobName_PrefixedWithReleaseName(t *testing.T) {
	name := migrationJobName("my-service", "tag1", "v1", "sha:x", "nonce", "img")
	assert.Contains(t, name, "my-service-migrate-")
	assert.LessOrEqual(t, len(name), 63, "k8s name length limit")
}

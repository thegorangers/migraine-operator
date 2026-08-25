package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

func historyVolume(t *testing.T, job *batchv1.Job) *corev1.Volume {
	t.Helper()

	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == historyVolumeName {
			return &job.Spec.Template.Spec.Volumes[i]
		}
	}

	return nil
}

// The archived catalogue is mounted on every run, not only when rolling back.
//
// The operator cannot tell a rollback from a forward apply: direction is
// decided by migraine from the state of the database, and tags here are
// opaque strings with no ordering. Mounting on a guess would attach the
// volume to ordinary deploys anyway, so it is mounted always and read only
// when it is needed.
func TestBuildMigrationJob_MountsHistoryAlways(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source = migrav1alpha1.SourceSpec{
		ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "test-migrations-image"},
	}

	job := buildMigrationJob(release, "v1.0.0", "job-name", "abc123def456")

	vol := historyVolume(t, job)
	require.NotNil(t, vol, "the history volume must be present")
	require.NotNil(t, vol.ConfigMap)
	require.Equal(t, "test-migrations-migrations-abc123def456", vol.ConfigMap.Name)

	// Without optional, a missing archive leaves the pod in ContainerCreating
	// forever — a hang rather than a failure, and the archive is missing in
	// exactly the ordinary cases: the first deploy after an upgrade, a
	// disabled history, an evicted entry.
	require.NotNil(t, vol.ConfigMap.Optional, "a missing archive must not wedge the pod")
	require.True(t, *vol.ConfigMap.Optional)
}

// With no archive to point at there is nothing to mount and nothing to hide:
// migraine falls back to the copy recorded at apply time.
func TestBuildMigrationJob_NoHistoryHashNoVolume(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source = migrav1alpha1.SourceSpec{
		ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "test-migrations-image"},
	}

	job := buildMigrationJob(release, "v1.0.0", "job-name", "")

	require.Nil(t, historyVolume(t, job))
}

// The path is a convention, not a flag: an unknown flag would break every
// deployment still running an older migraine image, while a directory an
// older binary does not look at costs nothing.
func TestBuildMigraineArgs_CarriesNoHistoryFlag(t *testing.T) {
	args := buildMigraineArgs("v1.0.0")

	for _, a := range args {
		require.NotContains(t, a, "history", "the history path must not be passed on the command line")
	}
}

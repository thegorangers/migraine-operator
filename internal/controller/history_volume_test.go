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

	return volumeByName(t, job, historyVolumeName)
}

func volumeByName(t *testing.T, job *batchv1.Job, name string) *corev1.Volume {
	t.Helper()

	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == name {
			return &job.Spec.Template.Spec.Volumes[i]
		}
	}

	return nil
}

// The archive is attached whenever there is one to attach.
//
// The operator cannot tell a rollback from a forward apply: direction is
// decided by migraine from the state of the database, and tags here are opaque
// strings with no ordering. So it supplies the data on every run and lets
// migraine decide whether the data is needed.
//
// What matters is the whole chain, not any link of it. An earlier version of
// this test checked that a volume was declared, and stayed green with the
// mount removed from the container that reads it — which is the defect that
// shipped: the volume existed, migraine saw nothing, and the rollback used the
// recorded copy while reporting success.
func TestBuildMigrationJob_HistoryReachesTheMigraineContainer(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source = migrav1alpha1.SourceSpec{
		ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "test-migrations-image"},
	}

	job := buildMigrationJob(release, "v1.0.0", "job-name", "abc123def456")

	raw := volumeByName(t, job, historyRawVolumeName)
	require.NotNil(t, raw, "the archive itself must be attached")
	require.NotNil(t, raw.ConfigMap)
	require.Equal(t, "test-migrations-migrations-abc123def456", raw.ConfigMap.Name)

	// Without optional, a missing archive leaves the pod in ContainerCreating
	// forever — a hang rather than a failure — and the archive is missing in
	// exactly the ordinary cases: the first deploy after an upgrade, a
	// disabled history, an evicted entry.
	require.NotNil(t, raw.ConfigMap.Optional, "a missing archive must not wedge the pod")
	require.True(t, *raw.ConfigMap.Optional)

	require.NotNil(t, historyVolume(t, job), "the extracted history must be a volume of its own")

	// The container that runs migraine has to see the extracted directory,
	// at the path migraine looks in.
	main := job.Spec.Template.Spec.Containers[0]
	require.Equal(t, historyMountPath, mountPathOf(t, main.VolumeMounts, historyVolumeName),
		"migraine must be able to read the history it is given")

	// The init container has to see both: the archive to read and the
	// directory to fill.
	init := initContainerByName(t, job, "untar-history")
	require.NotNil(t, init, "something must unpack the archive")
	require.Equal(t, historyRawMountPath, mountPathOf(t, init.VolumeMounts, historyRawVolumeName))
	require.Equal(t, historyMountPath, mountPathOf(t, init.VolumeMounts, historyVolumeName))

	// And it has to run the script that actually unpacks, not merely something.
	require.Equal(t,
		[]string{"sh", "-c", HistoryExtractScript(historyRawMountPath, historyMountPath)},
		init.Command)
}

func mountPathOf(t *testing.T, mounts []corev1.VolumeMount, name string) string {
	t.Helper()

	for _, m := range mounts {
		if m.Name == name {
			return m.MountPath
		}
	}

	return ""
}

func initContainerByName(t *testing.T, job *batchv1.Job, name string) *corev1.Container {
	t.Helper()

	for i := range job.Spec.Template.Spec.InitContainers {
		if job.Spec.Template.Spec.InitContainers[i].Name == name {
			return &job.Spec.Template.Spec.InitContainers[i]
		}
	}

	return nil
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

// The history path is a convention, not a flag. An unknown flag breaks every
// deployment still running an older migraine image — the Job fails to start
// and the deploy hangs waiting for migrations — while a directory an older
// binary never looks at costs nothing.
//
// The arguments are asserted exactly rather than by the absence of a
// substring: "no argument mentions history" is equally true of an empty slice
// and of every other way of getting the command wrong.
func TestBuildMigraineArgs_IsExactlyTheAgreedCommand(t *testing.T) {
	require.Equal(t,
		[]string{"apply", "--yes", "-d", "/work/migrations", "--tag", "v1.0.0"},
		buildMigraineArgs("v1.0.0"))

	// With no migration tag the flag is omitted rather than passed empty.
	require.Equal(t,
		[]string{"apply", "--yes", "-d", "/work/migrations"},
		buildMigraineArgs(""))
}

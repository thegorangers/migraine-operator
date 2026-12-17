package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestObservedAttempt_PrefersImmutableSnapshot(t *testing.T) {
	status := migrav1alpha1.MigraineReleaseStatus{
		JobName:        "legacy-job",
		ObservedJobUID: types.UID("legacy-uid"),
		Attempt: &migrav1alpha1.MigrationAttemptStatus{
			Tag:     "v1.0.0",
			JobName: "attempt-job",
			JobUID:  types.UID("attempt-uid"),
		},
	}

	got := observedAttempt(&status)
	require.NotNil(t, got)
	assert.Equal(t, "attempt-job", got.JobName)
	assert.Equal(t, types.UID("attempt-uid"), got.JobUID)

	got.Tag = "mutated"
	assert.Equal(t, "v1.0.0", status.Attempt.Tag, "returned attempt must not alias status")
}

func TestObservedAttempt_FallsBackToLegacyJobFields(t *testing.T) {
	assert.Nil(t, observedAttempt(&migrav1alpha1.MigraineReleaseStatus{}))

	status := migrav1alpha1.MigraineReleaseStatus{
		JobName:        "legacy-job",
		ObservedJobUID: types.UID("legacy-uid"),
	}
	got := observedAttempt(&status)
	require.NotNil(t, got)
	assert.Equal(t, "legacy-job", got.JobName)
	assert.Equal(t, types.UID("legacy-uid"), got.JobUID)
	assert.Empty(t, got.Tag)
}

func TestAttemptWithResolvedInputs_BackfillsLegacyWithoutAliasing(t *testing.T) {
	legacy := &migrav1alpha1.MigrationAttemptStatus{
		JobName: "legacy-job",
		JobUID:  types.UID("legacy-uid"),
	}

	filled := attemptWithResolvedInputs(legacy, "v1.0.0", "v0.1.0", "sha256:abc", "pipe-1", "migraine:1.0")
	assert.Equal(t, "v1.0.0", filled.Tag)
	assert.Equal(t, "v0.1.0", filled.MigrationTag)
	assert.Equal(t, "sha256:abc", filled.MigrationsHash)
	assert.Equal(t, "pipe-1", filled.DeployID)
	assert.Equal(t, "migraine:1.0", filled.MigraineImage)
	assert.Equal(t, "legacy-job", filled.JobName)
	assert.Empty(t, legacy.Tag, "original legacy snapshot must not be mutated")
}

func TestAttemptMatchesDesired(t *testing.T) {
	attempt := &migrav1alpha1.MigrationAttemptStatus{
		Tag:            "v1.0.0",
		MigrationTag:   "v0.1.0",
		MigrationsHash: "sha256:abc",
		DeployID:       "pipe-1",
		MigraineImage:  "migraine:1.0",
	}

	assert.True(t, attemptMatchesDesired(attempt, "v1.0.0", "v0.1.0", "sha256:abc", "pipe-1", "migraine:1.0"))
	assert.False(t, attemptMatchesDesired(attempt, "v2.0.0", "v0.1.0", "sha256:abc", "pipe-1", "migraine:1.0"))
	assert.False(t, attemptMatchesDesired(attempt, "v1.0.0", "v0.2.0", "sha256:abc", "pipe-1", "migraine:1.0"))
	assert.False(t, attemptMatchesDesired(attempt, "v1.0.0", "v0.1.0", "sha256:def", "pipe-1", "migraine:1.0"))
	assert.False(t, attemptMatchesDesired(attempt, "v1.0.0", "v0.1.0", "sha256:abc", "pipe-2", "migraine:1.0"))
	assert.False(t, attemptMatchesDesired(attempt, "v1.0.0", "v0.1.0", "sha256:abc", "pipe-1", "migraine:2.0"))
}

func TestRecordedJob_ReadsAttemptBeforeLegacyFields(t *testing.T) {
	release := newTestRelease()
	attemptJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "attempt-job",
			Namespace: release.Namespace,
			UID:       types.UID("uid-attempt"),
		},
	}
	legacyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-job",
			Namespace: release.Namespace,
			UID:       types.UID("uid-legacy"),
		},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        legacyJob.Name,
		ObservedJobUID: legacyJob.UID,
		Attempt: &migrav1alpha1.MigrationAttemptStatus{
			JobName: attemptJob.Name,
			JobUID:  attemptJob.UID,
		},
	}

	r, _ := newReconciler(release, attemptJob, legacyJob)
	got, err := r.recordedJob(context.Background(), release)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "attempt-job", got.Name)
}

func TestFinalizer_HoldsDeletionForAttemptJobWhenLegacyJobNameDiffers(t *testing.T) {
	release := newDeletingRelease()
	attemptJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "attempt-job",
			Namespace: release.Namespace,
			UID:       types.UID("uid-attempt"),
		},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase: migrav1alpha1.PhaseRunning,
		Attempt: &migrav1alpha1.MigrationAttemptStatus{
			JobName: attemptJob.Name,
			JobUID:  attemptJob.UID,
		},
	}

	r, cl := newReconciler(release, attemptJob)
	res, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.Contains(t, updated.Finalizers, migrationFinalizer,
		"deletion must wait for the Job recorded in status.attempt")
}

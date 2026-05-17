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
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestReconcile_RestartMidJob_AdoptsExistingJob simulates the operator pod being
// killed mid-Job and a fresh Reconciler instance reading the persisted Status.
// The fresh reconciler MUST adopt the existing alive Job, not create a duplicate.
//
// This is a TDD pin: existing reconcileRunningJob already handles this via the
// Get(JobName) path. The test locks that behavior against future refactors.
func TestReconcile_RestartMidJob_AdoptsExistingJob(t *testing.T) {
	release := newTestRelease()
	existingJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-abc",
			Namespace: release.Namespace,
			UID:       types.UID("uid-running"),
			Labels:    map[string]string{"migraine.thegorangers.com/release": release.Name},
		},
		Status: batchv1.JobStatus{
			// No completion conditions, no Failed — Job is still running.
		},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        existingJob.Name,
		ObservedJobUID: existingJob.UID,
		CurrentTag:     release.Spec.Tag,
	}

	// Fresh Reconciler instance = post-restart state.
	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, existingJob).
		WithStatusSubresource(release).
		Build()
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(10),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter.Nanoseconds(), int64(0),
		"post-restart Reconcile should requeue (Job still running)")

	// No duplicate Job created — original adopted.
	var jobList batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobList))
	assert.Len(t, jobList.Items, 1, "no duplicate Job created post-restart")
	assert.Equal(t, existingJob.Name, jobList.Items[0].Name, "the existing Job must be the one tracked")

	// Status still points at the same Job.
	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	assert.Equal(t, existingJob.Name, updated.Status.JobName, "JobName must continue to track the adopted Job")
	assert.Equal(t, migrav1alpha1.PhaseRunning, updated.Status.Phase, "phase remains Running while Job is in flight")
}

// TestReconcile_RestartMidJob_RecreatesIfJobMissing simulates a post-restart state
// where the recorded Job has vanished (e.g. evicted while operator was down).
// Expected: reconcileRunningJob's NotFound branch falls through to reconcileNewTag
// and creates a fresh Job.
func TestReconcile_RestartMidJob_RecreatesIfJobMissing(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        "test-migrations-migrate-gone",
		ObservedJobUID: types.UID("uid-vanished"),
		CurrentTag:     release.Spec.Tag,
		// Note: NO Job planted — simulates eviction during operator downtime.
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(10),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter.Nanoseconds(), int64(0),
		"recovery path must requeue after creating the new Job")

	// A fresh Job must exist; its name will differ from the vanished one
	// because the deterministic name encodes (tag, migrationTag, migrationsHash, deployId).
	var jobList batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobList))
	require.Len(t, jobList.Items, 1, "recovery should create exactly one new Job when recorded Job is missing")
	assert.NotEmpty(t, jobList.Items[0].Name)

	// Status must track the new Job.
	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	assert.Equal(t, migrav1alpha1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, jobList.Items[0].Name, updated.Status.JobName, "Status.JobName must track the recovered Job")
}

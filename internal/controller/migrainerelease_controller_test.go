package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = migrav1alpha1.AddToScheme(s)
	_ = batchv1.AddToScheme(s)
	return s
}

func TestReconcile_NewRelease_CreatesJob(t *testing.T) {
	release := newTestRelease()

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()

	recorder := record.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      release.Name,
			Namespace: release.Namespace,
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue")

	// Verify Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)
	assert.Contains(t, jobList.Items[0].GenerateName, "test-migrations-migrate-")

	// Verify status was updated.
	var updated migrav1alpha1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1alpha1.PhaseRunning, updated.Status.Phase)
	assert.NotEmpty(t, updated.Status.JobName)
}

func TestReconcile_TagMatchesCurrent_NoOp(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:      migrav1alpha1.PhaseApplied,
		CurrentTag: "v1.2.0",
		JobName:    "test-migrations-migrate-abc",
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()

	recorder := record.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      release.Name,
			Namespace: release.Namespace,
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue")

	// Verify no Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	assert.Empty(t, jobList.Items)
}

func TestReconcile_JobSucceeded_UpdatesStatus(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:   migrav1alpha1.PhaseRunning,
		JobName: "test-migrations-migrate-xyz",
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-xyz",
			Namespace: release.Namespace,
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
			Conditions: []batchv1.JobCondition{
				{
					Type:   batchv1.JobComplete,
					Status: "True",
				},
			},
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, job).
		WithStatusSubresource(release).
		Build()

	recorder := record.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      release.Name,
			Namespace: release.Namespace,
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue after success")

	// Verify status was updated.
	var updated migrav1alpha1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1alpha1.PhaseApplied, updated.Status.Phase)
	assert.Equal(t, "v1.2.0", updated.Status.CurrentTag)
}

func TestReconcile_JobFailed_SetsFailedPhase(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:   migrav1alpha1.PhaseRunning,
		JobName: "test-migrations-migrate-fail",
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-fail",
			Namespace: release.Namespace,
		},
		Status: batchv1.JobStatus{
			Failed: 1,
			Conditions: []batchv1.JobCondition{
				{
					Type:   batchv1.JobFailed,
					Status: "True",
				},
			},
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, job).
		WithStatusSubresource(release).
		Build()

	recorder := record.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      release.Name,
			Namespace: release.Namespace,
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue after failure")

	// Verify status was updated.
	var updated migrav1alpha1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1alpha1.PhaseFailed, updated.Status.Phase)
}

func TestReconcile_NotFound_NoError(t *testing.T) {
	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	recorder := record.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "nonexistent",
			Namespace: "default",
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue for nonexistent resource")
}

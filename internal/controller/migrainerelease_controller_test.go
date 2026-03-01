package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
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

	recorder := events.NewFakeRecorder(10)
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

	recorder := events.NewFakeRecorder(10)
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

	recorder := events.NewFakeRecorder(10)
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

	recorder := events.NewFakeRecorder(10)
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

	recorder := events.NewFakeRecorder(10)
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

func TestReconcile_TagFrom_ConfigMap(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tagfrom",
			Namespace: "default",
			UID:       "uid-tagfrom",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			TagFrom: &migrav1alpha1.TagFrom{
				ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "tag",
				},
			},
			Source: migrav1alpha1.SourceSpec{
				Image: "registry.example.com/svc",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1alpha1.DSNSpec{
				SecretRef: migrav1alpha1.SecretKeyRef{Name: "svc-db", Key: "dsn"},
			},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "default"},
		Data:       map[string]string{"tag": "v3.0.0"},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, cm).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-tagfrom", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue")

	// Verify Job uses tag from ConfigMap
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)

	initC := jobList.Items[0].Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, "registry.example.com/svc:v3.0.0", initC.Image)

	mainC := jobList.Items[0].Spec.Template.Spec.Containers[0]
	assert.Contains(t, mainC.Args, "v3.0.0")
}

func TestReconcile_TagFrom_ConfigMapMissing(t *testing.T) {
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tagfrom-missing",
			Namespace: "default",
			UID:       "uid-missing",
		},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			TagFrom: &migrav1alpha1.TagFrom{
				ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{
					Name: "nonexistent",
					Key:  "tag",
				},
			},
			Source: migrav1alpha1.SourceSpec{Image: "img"},
			DSN:    migrav1alpha1.DSNSpec{SecretRef: migrav1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-tagfrom-missing", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue to retry")

	// Verify status is Failed
	var updated migrav1alpha1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1alpha1.PhaseFailed, updated.Status.Phase)
}

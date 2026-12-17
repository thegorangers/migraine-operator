package controller

import (
	"archive/tar"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = migrav1.AddToScheme(s)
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
	assert.Contains(t, jobList.Items[0].Name, "test-migrations-migrate-")

	// Verify status was updated.
	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.NotEmpty(t, updated.Status.JobName)
}

// TestReconcile_RaceStaleCache_AdoptsExistingJob simulates the cache-staleness race:
// a concurrent reconcile has already created a Job for (tag, migrationTag, migrationsHash),
// but our release is still at the pre-update state (Phase=Applied, old CurrentTag).
// With deterministic Job names, our Create() must return AlreadyExists and the reconcile
// must adopt the existing Job rather than creating a duplicate.
func TestReconcile_RaceStaleCache_AdoptsExistingJob(t *testing.T) {
	release := newTestRelease()

	// Pre-existing Job with the deterministic name the reconcile will compute.
	// No migrationsHash for image-source release, so hash input is "v1.2.0||".
	existingName := migrationJobName(release.Name, release.Spec.Tag, "", "", "", release.Spec.MigraineImage)
	existingJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      existingName,
			Namespace: release.Namespace,
			Labels:    map[string]string{"migraine.gorangers.dev/release": release.Name},
			Annotations: map[string]string{
				annotationRunFingerprint: migrationRunFingerprint(migrav1.MigrationAttemptStatus{
					Tag:           release.Spec.Tag,
					MigraineImage: release.Spec.MigraineImage,
				}),
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
	}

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

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace},
	})
	require.NoError(t, err)

	// Only the pre-existing Job should be present — no duplicate created.
	var jobList batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobList))
	require.Len(t, jobList.Items, 1)
	assert.Equal(t, existingName, jobList.Items[0].Name)

	// Status must track the adopted Job.
	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{
		Name: release.Name, Namespace: release.Namespace,
	}, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, existingName, updated.Status.JobName)
}

func TestMigrationJobName_DeterministicAndBounded(t *testing.T) {
	n1 := migrationJobName("payments-service", "abc123", "v0.0.2", "sha256:deadbeef", "", "img")
	n2 := migrationJobName("payments-service", "abc123", "v0.0.2", "sha256:deadbeef", "", "img")
	assert.Equal(t, n1, n2, "same inputs must yield same name")

	n3 := migrationJobName("payments-service", "abc123", "v0.0.3", "sha256:deadbeef", "", "img")
	assert.NotEqual(t, n1, n3, "different migrationTag must change name")

	long := migrationJobName("a-very-long-release-name-that-exceeds-limits-xxxxxxxxxxxxxxxx", "t", "m", "h", "", "img")
	assert.LessOrEqual(t, len(long), 63)
}

func TestReconcile_TagMatchesCurrent_NoOp(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:      migrav1.PhaseApplied,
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
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:   migrav1.PhaseRunning,
		JobName: "test-migrations-migrate-xyz",
		Attempt: &migrav1.MigrationAttemptStatus{
			Tag:           "v1.2.0",
			MigraineImage: release.Spec.MigraineImage,
			JobName:       "test-migrations-migrate-xyz",
		},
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
	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1.PhaseApplied, updated.Status.Phase)
	assert.Equal(t, "v1.2.0", updated.Status.CurrentTag)
}

func TestReconcile_JobFailed_SetsFailedPhase(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:   migrav1.PhaseRunning,
		JobName: "test-migrations-migrate-fail",
		Attempt: &migrav1.MigrationAttemptStatus{
			Tag:     "v1.2.0",
			JobName: "test-migrations-migrate-fail",
		},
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
	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v1.2.0", updated.Status.Attempt.Tag, "should record failed attempt tag")
	assert.Empty(t, updated.Status.CurrentTag, "failed run must not populate last-success CurrentTag")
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
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tagfrom",
			Namespace: "default",
			UID:       "uid-tagfrom",
		},
		Spec: migrav1.MigraineReleaseSpec{
			TagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "tag",
				},
			},
			Source: migrav1.SourceSpec{
				Image: "registry.example.com/svc",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "svc-db", Key: "dsn"},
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
	assert.NotContains(t, mainC.Args, "--tag")
	assert.Contains(t, mainC.Args, "apply")
}

func TestReconcile_TagFrom_ConfigMapMissing(t *testing.T) {
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tagfrom-missing",
			Namespace: "default",
			UID:       "uid-missing",
		},
		Spec: migrav1.MigraineReleaseSpec{
			TagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "nonexistent",
					Key:  "tag",
				},
			},
			Source: migrav1.SourceSpec{Image: "img"},
			DSN:    migrav1.DSNSpec{SecretRef: migrav1.SecretKeyRef{Name: "s", Key: "k"}},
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
	// An unresolvable tag reaches the workqueue as an error so the rate
	// limiter backs the retries off, instead of a fixed 10s poll forever.
	require.Error(t, err)
	assert.Zero(t, result.RequeueAfter, "the returned error carries the backoff")

	// Verify status is Failed
	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
}

func TestReconcile_ConfigMapSource_UntarInitContainer(t *testing.T) {
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cm-source",
			Namespace: "default",
			UID:       "uid-cm-source",
		},
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v1.0.0",
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
	}
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "default"},
		Data: map[string]string{
			migrationsTarKey:          validTestArchive(t),
			"001_create_users.up.sql": "CREATE TABLE users (id SERIAL);",
			"migraine.yaml":           "version: 1",
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, migrationsCM).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-cm-source", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0)

	// Verify Job created with untar initContainer
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)

	job := jobList.Items[0]
	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	assert.Equal(t, "untar-migrations", job.Spec.Template.Spec.InitContainers[0].Name)

	// Verify two volumes: ConfigMap (raw) + EmptyDir (extracted)
	require.Len(t, job.Spec.Template.Spec.Volumes, 2)
	assert.Equal(t, "migrations-raw", job.Spec.Template.Spec.Volumes[0].Name)
	assert.NotNil(t, job.Spec.Template.Spec.Volumes[0].ConfigMap)
	assert.Equal(t, sourceSnapshotConfigMapName(job.Name), job.Spec.Template.Spec.Volumes[0].ConfigMap.Name)
	assert.Equal(t, "migrations", job.Spec.Template.Spec.Volumes[1].Name)
	assert.NotNil(t, job.Spec.Template.Spec.Volumes[1].EmptyDir)
}

func TestReconcile_ConfigMapSource_SkipIfUnchanged(t *testing.T) {
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "default"},
		Data: map[string]string{
			"001_create_users.up.sql": "CREATE TABLE users (id SERIAL);",
		},
	}

	// Compute expected hash.
	expectedHash := hashConfigMapData(migrationsCM.Data)

	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-skip",
			Namespace: "default",
			UID:       "uid-skip",
		},
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v1.0.0",
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
		Status: migrav1.MigraineReleaseStatus{
			Phase:          migrav1.PhaseApplied,
			CurrentTag:     "v1.0.0",
			MigrationsHash: expectedHash,
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, migrationsCM).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-skip", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue — nothing changed")

	// Verify no Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	assert.Empty(t, jobList.Items)
}

func TestReconcile_ConfigMapSource_RerunIfMigrationsChanged(t *testing.T) {
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "default"},
		Data: map[string]string{
			migrationsTarKey:          validTestArchive(t),
			"001_create_users.up.sql": "CREATE TABLE users (id SERIAL);",
			"002_add_email.up.sql":    "ALTER TABLE users ADD COLUMN email TEXT;",
		},
	}

	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rerun",
			Namespace: "default",
			UID:       "uid-rerun",
		},
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v1.0.0",
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
		Status: migrav1.MigraineReleaseStatus{
			Phase:          migrav1.PhaseApplied,
			CurrentTag:     "v1.0.0",
			MigrationsHash: "sha256:old-hash-that-do", // Old hash
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, migrationsCM).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-rerun", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue — migrations changed")

	// Verify Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)
}

func TestReconcile_FailedJob_NoRetryForSameTag(t *testing.T) {
	// Recovery branch (v0.10.0): skip-if-Failed is preserved only when the
	// recorded Job is still alive. Plant a Job with a matching UID so the
	// liveness check confirms it.
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-fail",
			Namespace: "production",
			UID:       "uid-fail-1",
		},
	}
	release := newTestRelease()
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseFailed,
		CurrentTag:     "v1.2.0",
		JobName:        failedJob.Name,
		ObservedJobUID: failedJob.UID,
		Conditions: []metav1.Condition{{
			Type: migrav1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: migrav1.ReasonMigrationFailed,
		}},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, failedJob).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should NOT requeue — Job alive, Failed phase, same tag")

	// Verify no SECOND Job was created (the failed one still alone).
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	assert.Len(t, jobList.Items, 1, "should NOT create new Job; failed Job alone")
}

// v0.10.0 recovery — Failed phase + Job gone from cluster → re-create.
// Replaces the prior "stuck forever" behavior that forced operators to
// kick a no-op redeploy whenever they manually cleaned up a Job.
func TestReconcile_FailedJob_RecoversWhenJobGone(t *testing.T) {
	release := newTestRelease()
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseFailed,
		CurrentTag:     "v1.2.0",
		JobName:        "test-migrations-migrate-fail",
		ObservedJobUID: "uid-fail-gone",
		Conditions: []metav1.Condition{{
			Type: migrav1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: migrav1.ReasonMigrationFailed,
		}},
		// Note: NO Job planted in fake cluster — simulates manual `kubectl delete`.
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Greater(t, result.RequeueAfter.Nanoseconds(), int64(0), "should requeue — new Job created")

	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1, "recovery should create a new Job")
	assert.NotEmpty(t, jobList.Items[0].Name, "new Job has a name")
}

// v0.10.0 — UID mismatch (name same, UID different = name-collision race).
// Treat the recorded Job as gone; re-create with the new spec.
func TestReconcile_FailedJob_RecoversOnUIDMismatch(t *testing.T) {
	// Plant a Job with the recorded name but a DIFFERENT UID than status records.
	planted := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-fail",
			Namespace: "production",
			UID:       "uid-replaced",
		},
	}
	release := newTestRelease()
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseFailed,
		CurrentTag:     "v1.2.0",
		JobName:        planted.Name,
		ObservedJobUID: "uid-original", // ← different from planted Job's UID
		Conditions: []metav1.Condition{{
			Type: migrav1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: migrav1.ReasonMigrationFailed,
		}},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, planted).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	// The recovery branch falls through to reconcileNewTag. Because the
	// computed deterministic Job name collides with `planted`, Create
	// returns AlreadyExists and the controller adopts. So we don't see a
	// new Job, but we DO see RequeueAfter set (Running phase).
	assert.Greater(t, result.RequeueAfter.Nanoseconds(), int64(0), "should requeue")
}

func TestReconcile_FailedJob_RetriesForNewTag(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v2.0.0" // New tag
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:      migrav1.PhaseFailed,
		CurrentTag: "v1.2.0", // Old failed tag
		JobName:    "test-migrations-migrate-fail",
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue — new tag")

	// Verify new Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	assert.Len(t, jobList.Items, 1, "should create new Job for new tag")
}

func TestReconcile_MigrationTagFrom_PassesTagToJob(t *testing.T) {
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migration-tag",
			Namespace: "default",
			UID:       "uid-migration-tag",
		},
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v1.0.0",
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-migration-tag",
					Key:  "migrationTag",
				},
			},
			Source: migrav1.SourceSpec{
				Image: "registry.example.com/svc",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migration-tag", Namespace: "default"},
		Data:       map[string]string{"migrationTag": "v0.5.0"},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, cm).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-migration-tag", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue")

	// Verify Job was created with --tag flag
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)

	mainC := jobList.Items[0].Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"apply", "--yes", "-d", "/work/migrations", "--tag", "v0.5.0"}, mainC.Args)
}

func TestReconcile_NoMigrationTagFrom_NoTagFlag(t *testing.T) {
	release := newTestRelease()

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue")

	// Verify Job was created WITHOUT --tag flag
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)

	mainC := jobList.Items[0].Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"apply", "--yes", "-d", "/work/migrations"}, mainC.Args)
	assert.NotContains(t, mainC.Args, "--tag")
}

func TestReconcile_MigrationTagFrom_ConfigMapMissing_FailsFast(t *testing.T) {
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mt-missing",
			Namespace: "default",
			UID:       "uid-mt-missing",
		},
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v1.0.0",
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "nonexistent-cm",
					Key:  "migrationTag",
				},
			},
			Source: migrav1.SourceSpec{
				Image: "registry.example.com/svc",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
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

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-mt-missing", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	// Not a failure to retry: CI has not written the key yet, and the
	// ConfigMap watch wakes this release when it does.
	assert.Zero(t, result.RequeueAfter, "the ConfigMap watch is what resumes this")

	// Verify status is Failed with correct message.
	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
	require.NotEmpty(t, updated.Status.Conditions)
	assert.Contains(t, updated.Status.Conditions[0].Message, "migrationTag is empty")

	// Verify no Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	assert.Empty(t, jobList.Items, "should NOT create Job when migrationTag is empty")
}

func TestReconcile_FailsWhenMigrationTagFromConfiguredButEmpty(t *testing.T) {
	// imageCM has "tag" but NO "migrationTag" key
	imageCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "default"},
		Data:       map[string]string{"tag": "v1.0.0"},
	}

	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mt-empty",
			Namespace: "default",
			UID:       "uid-mt-empty",
		},
		Spec: migrav1.MigraineReleaseSpec{
			TagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "tag",
				},
			},
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "migrationTag",
				},
			},
			Source: migrav1.SourceSpec{
				Image: "registry.example.com/svc",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, imageCM).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-mt-empty", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	// Not a failure to retry: CI has not written the key yet, and the
	// ConfigMap watch wakes this release when it does.
	assert.Zero(t, result.RequeueAfter, "the ConfigMap watch is what resumes this")

	// Verify status is Failed with correct message.
	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
	require.NotEmpty(t, updated.Status.Conditions)
	assert.Contains(t, updated.Status.Conditions[0].Message, "migrationTag is empty")

	// Verify no Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	assert.Empty(t, jobList.Items, "should NOT create Job when migrationTag is empty")
}

func TestResolveMigrationTag_NilMigrationTagFrom(t *testing.T) {
	release := newTestRelease()

	scheme := newScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	tag, err := resolveMigrationTag(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Equal(t, "", tag)
}

func TestResolveMigrationTag_ReadsFromConfigMap(t *testing.T) {
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-resolve-mt",
			Namespace: "default",
		},
		Spec: migrav1.MigraineReleaseSpec{
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "mt-cm",
					Key:  "tag",
				},
			},
			Source: migrav1.SourceSpec{Image: "img"},
			DSN:    migrav1.DSNSpec{SecretRef: migrav1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mt-cm", Namespace: "default"},
		Data:       map[string]string{"tag": "v2.0.0"},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

	tag, err := resolveMigrationTag(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Equal(t, "v2.0.0", tag)
}

func TestResolveMigrationTag_EmptyValue_ReturnsEmpty(t *testing.T) {
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-resolve-empty",
			Namespace: "default",
		},
		Spec: migrav1.MigraineReleaseSpec{
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "mt-cm",
					Key:  "tag",
				},
			},
			Source: migrav1.SourceSpec{Image: "img"},
			DSN:    migrav1.DSNSpec{SecretRef: migrav1.SecretKeyRef{Name: "s", Key: "k"}},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mt-cm", Namespace: "default"},
		Data:       map[string]string{"tag": ""},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

	tag, err := resolveMigrationTag(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Equal(t, "", tag)
}

func TestHashConfigMapData_Deterministic(t *testing.T) {
	data := map[string]string{
		"b.sql": "SELECT 2;",
		"a.sql": "SELECT 1;",
	}

	hash1 := hashConfigMapData(data)
	hash2 := hashConfigMapData(data)
	assert.Equal(t, hash1, hash2, "hash should be deterministic")
	assert.True(t, len(hash1) > 0)
}

func TestReconcile_MigrationTagChanged_CreatesJob(t *testing.T) {
	imageCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "default"},
		Data:       map[string]string{"tag": "v1.0.0", "migrationTag": "v0.0.2"},
	}
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "default"},
		Data:       map[string]string{migrationsTarKey: validTestArchive(t)},
	}
	migrationsHash := hashConfigMapData(migrationsCM.Data)

	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mt-changed",
			Namespace: "default",
			UID:       "uid-mt-changed",
		},
		Spec: migrav1.MigraineReleaseSpec{
			TagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "tag",
				},
			},
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "migrationTag",
				},
			},
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
		Status: migrav1.MigraineReleaseStatus{
			Phase:               migrav1.PhaseApplied,
			CurrentTag:          "v1.0.0",
			MigrationsHash:      migrationsHash,
			CurrentMigrationTag: "v0.0.1", // old, different from ConfigMap's "v0.0.2"
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, imageCM, migrationsCM).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-mt-changed", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue — migrationTag changed")

	// Verify Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1, "should create Job when migrationTag changed")
}

func TestReconcile_MigrationTagChanged_FailedPhase_CreatesJob(t *testing.T) {
	imageCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "default"},
		Data:       map[string]string{"tag": "v1.0.0", "migrationTag": "v0.0.2"},
	}
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "default"},
		Data:       map[string]string{migrationsTarKey: validTestArchive(t)},
	}
	migrationsHash := hashConfigMapData(migrationsCM.Data)

	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mt-failed",
			Namespace: "default",
			UID:       "uid-mt-failed",
		},
		Spec: migrav1.MigraineReleaseSpec{
			TagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "tag",
				},
			},
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{
					Name: "svc-image",
					Key:  "migrationTag",
				},
			},
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
		Status: migrav1.MigraineReleaseStatus{
			Phase:               migrav1.PhaseFailed,
			CurrentTag:          "v1.0.0",
			MigrationsHash:      migrationsHash,
			CurrentMigrationTag: "v0.0.1", // old, different from ConfigMap's "v0.0.2"
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, imageCM, migrationsCM).
		WithStatusSubresource(release).
		Build()

	recorder := events.NewFakeRecorder(10)
	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-mt-failed", Namespace: "default"}}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue — migrationTag changed even though phase is Failed")

	// Verify Job was created.
	var jobList batchv1.JobList
	err = cl.List(context.Background(), &jobList)
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1, "should create Job when migrationTag changed despite Failed phase")
}

// TestReconcile_RollbackWithNewDeployId_CreatesFreshJob models the rollback regression fixed
// by the deployId nonce. The CI ConfigMap is rolled back to a prior (tag, migrationTag, migrations)
// triple that already has a completed baseline Job in-cluster. Without a deployId nonce, the
// operator computes the same Job name, hits AlreadyExists, adopts the completed Job, and marks
// the release Applied without re-running the migration — leaving DB drifted forward.
//
// With deployId mixed into the Job name hash, a retried CI pipeline (new CI_JOB_ID) produces
// a distinct Job name and the operator creates a fresh Job that executes the rollback.
func TestReconcile_RollbackWithNewDeployId_CreatesFreshJob(t *testing.T) {
	// Baseline deploy used deployId="pipe1-job1". CI retry for rollback writes deployId="pipe1-job2".
	imageCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "default"},
		Data: map[string]string{
			"tag":            "v0.0.2-sha",
			"migrationTag":   "v0.0.2",
			migrationsTarKey: validTestArchive(t),
			"deployId":       "pipe1-job2",
		},
	}
	migrationsHash := hashConfigMapData(imageCM.Data)

	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rollback-nonce",
			Namespace: "default",
			UID:       "uid-rollback",
		},
		Spec: migrav1.MigraineReleaseSpec{
			TagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "tag"},
			},
			MigrationTagFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "migrationTag"},
			},
			DeployIDFrom: &migrav1.TagFrom{
				ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "deployId"},
			},
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-image"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
		// Status reflects the forward-applied v0.0.3 that we're now rolling back FROM.
		Status: migrav1.MigraineReleaseStatus{
			Phase:               migrav1.PhaseApplied,
			CurrentTag:          "v0.0.3-sha",
			CurrentMigrationTag: "v0.0.3",
			MigrationsHash:      "sha256:forward-hash",
		},
	}

	// Baseline completed Job, whose name matches what a reconciler would compute for the
	// CURRENT desired state IF deployId were not mixed into the hash. This models the bug:
	// without wiring deployId, the reconciler adopts this stale Job on rollback retry.
	baselineName := migrationJobName(release.Name, "v0.0.2-sha", "v0.0.2", migrationsHash, "", release.Spec.MigraineImage)
	baselineJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      baselineName,
			Namespace: release.Namespace,
			Labels:    map[string]string{"migraine.gorangers.dev/release": release.Name},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}},
		},
	}

	scheme := newScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(release, imageCM, baselineJob).
		WithStatusSubresource(release).
		Build()

	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: events.NewFakeRecorder(10)}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: release.Name, Namespace: release.Namespace},
	})
	require.NoError(t, err)

	// Expect TWO Jobs: the stale baseline + a new one created for the rollback deploy.
	var jobList batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobList))
	require.Len(t, jobList.Items, 2, "rollback with new deployId must create a fresh Job, not adopt the baseline")

	// New Job should not share the baseline's name.
	var newJobName string
	for _, j := range jobList.Items {
		if j.Name != baselineName {
			newJobName = j.Name
		}
	}
	require.NotEmpty(t, newJobName, "fresh Job with new deployId hash must exist")

	// Release status must track the new Job.
	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{
		Name: release.Name, Namespace: release.Namespace,
	}, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, newJobName, updated.Status.JobName)
}

// TestRunningJobCompletionUsesAttemptNotChangedDesired verifies that when the
// tag, migration catalogue hash, and migrationTag change while a Job is
// running, completing that Job records the immutable Attempt inputs rather
// than the new desired state.
func TestRunningJobCompletionUsesAttemptNotChangedDesired(t *testing.T) {
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "production"},
		Data:       map[string]string{migrationsTarKey: validTestArchive(t)},
	}
	hashV1 := hashConfigMapData(migrationsCM.Data)

	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{
		ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
	}
	release.Spec.Tag = "v1.0.0"

	r, cl := newReconciler(release, migrationsCM)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.NotNil(t, updated.Status.Attempt, "Job creation must record status.attempt")
	assert.Equal(t, "v1.0.0", updated.Status.Attempt.Tag)
	assert.Equal(t, hashV1, updated.Status.Attempt.MigrationsHash)
	assert.Equal(t, updated.Status.JobName, updated.Status.Attempt.JobName)
	assert.Equal(t, updated.Status.ObservedJobUID, updated.Status.Attempt.JobUID)

	// CI moves desired forward while the v1.0.0 Job is still running.
	migrationsCM.Data[migrationsTarKey] = encodeTar(t, testTarEntry{
		name: "./v2/0002_next.up.sql", typeflag: tar.TypeReg, body: "SELECT 2;",
	})
	hashV2 := hashConfigMapData(migrationsCM.Data)
	require.NotEqual(t, hashV1, hashV2)
	require.NoError(t, cl.Update(ctx, migrationsCM))
	updated.Spec.Tag = "v2.0.0"
	require.NoError(t, cl.Update(ctx, &updated))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1, "desired change while Running must not start a second Job")

	job := &jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, job))

	res, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "changed desired after old Job completion must requeue")

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag, "CurrentTag must record the attempt tag, not new desired")
	assert.Equal(t, hashV1, updated.Status.MigrationsHash, "MigrationsHash must record the attempt hash, not new desired")
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v1.0.0", updated.Status.Attempt.Tag)

	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1.ReasonMigrationQueued, cond.Reason)

	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1, "new desired Job must wait until the next reconcile after terminal")
}

// TestChangedDesiredStartsAfterOldJobSuccess verifies serial execution: a
// desired tag change during a running Job starts only after the old Job
// succeeds and the terminal outcome has been recorded.
func TestChangedDesiredStartsAfterOldJobSuccess(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.0.0"
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	oldJobName := updated.Status.JobName

	updated.Spec.Tag = "v2.0.0"
	require.NoError(t, cl.Update(ctx, &updated))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1, "old Job must finish before a new desired Job starts")

	oldJob := jobs.Items[0]
	oldJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &oldJob))

	res, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1.ReasonMigrationQueued, cond.Reason)

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 2, "next reconcile must create the new desired Job")
	var newJob *batchv1.Job
	for i := range jobs.Items {
		if jobs.Items[i].Name != oldJobName {
			newJob = &jobs.Items[i]
		}
	}
	require.NotNil(t, newJob)

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, newJob.Name, updated.Status.JobName)
	assert.Equal(t, newJob.UID, updated.Status.ObservedJobUID)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v2.0.0", updated.Status.Attempt.Tag)
	assert.Equal(t, newJob.Name, updated.Status.Attempt.JobName)
	assert.Equal(t, "registry.example.com/my-service:v2.0.0", newJob.Spec.Template.Spec.InitContainers[0].Image)
}

// TestChangedDesiredStartsAfterOldJobFailure verifies that a failed old Job
// does not block a changed desired tag from starting on the next reconcile.
func TestChangedDesiredStartsAfterOldJobFailure(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.0.0"
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	oldJobName := updated.Status.JobName

	updated.Spec.Tag = "v2.0.0"
	require.NoError(t, cl.Update(ctx, &updated))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)

	oldJob := jobs.Items[0]
	oldJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &oldJob))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v1.0.0", updated.Status.Attempt.Tag, "failed old attempt must not be attributed to v2.0.0")
	assert.Empty(t, updated.Status.CurrentTag, "v1.0.0 failed, so no last-success CurrentTag exists yet")

	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1, "new desired Job must not be created in the same reconcile as old Job failure")

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 2)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.NotEqual(t, oldJobName, updated.Status.JobName)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v2.0.0", updated.Status.Attempt.Tag)
	assert.Empty(t, updated.Status.CurrentTag, "CurrentTag stays empty until a migration succeeds")
}

// TestOldJobSuccessDoesNotMarkNewTagApplied pins that completing an old Job
// can never make the changed desired tag look Applied.
func TestOldJobSuccessDoesNotMarkNewTagApplied(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.0.0"
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	updated.Spec.Tag = "v2.0.0"
	require.NoError(t, cl.Update(ctx, &updated))

	var job batchv1.Job
	require.NoError(t, cl.Get(ctx, types.NamespacedName{
		Name: updated.Status.JobName, Namespace: updated.Namespace,
	}, &job))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, "v2.0.0", updated.Status.CurrentTag)
	assert.NotEqual(t, migrav1.PhaseApplied, updated.Status.Phase,
		"release must not look Applied for v2.0.0 after only v1.0.0 succeeded")
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.NotEqual(t, migrav1.ReasonMigrationsApplied, cond.Reason)
}

// TestRunningDesiredChangeDoesNotDeleteJob ensures a desired-state edit while
// a migration is in flight leaves the active Job running and untouched.
func TestRunningDesiredChangeDoesNotDeleteJob(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.0.0"
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	jobKey := types.NamespacedName{Name: updated.Status.JobName, Namespace: updated.Namespace}

	var before batchv1.Job
	require.NoError(t, cl.Get(ctx, jobKey, &before))

	updated.Spec.Tag = "v2.0.0"
	require.NoError(t, cl.Update(ctx, &updated))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var after batchv1.Job
	require.NoError(t, cl.Get(ctx, jobKey, &after), "active migration Job must not be deleted on desired change")
	assert.Equal(t, before.UID, after.UID)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1, "no replacement Job may run concurrently with the active Job")

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, jobKey.Name, updated.Status.JobName)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v1.0.0", updated.Status.Attempt.Tag)
}

// TestLegacyRunningJobCompletion_ChangedDesiredDoesNotMarkNewTagApplied covers
// an upgrade where v1 started a Job, CI moved spec to v2, and the new
// operator first observes the release while the v1 Job is still Running.
// Without a recorded Attempt, the v1 outcome must never be attributed to v2.
func TestLegacyRunningJobCompletion_ChangedDesiredDoesNotMarkNewTagApplied(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v2.0.0"
	legacyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-migrate-v1",
			Namespace: "production",
			UID:       types.UID("uid-legacy-v1"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        legacyJob.Name,
		ObservedJobUID: legacyJob.UID,
		CurrentTag:     "v1.0.0",
		MigrationsHash: "sha256:previous",
		// Attempt is nil: the old operator did not record attempt inputs.
	}

	r, cl := newReconciler(release, legacyJob)
	ctx := context.Background()

	res, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "terminal legacy Job must requeue to run current desired")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, migrav1.PhaseApplied, updated.Status.Phase)
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag, "legacy outcome must not move last-success to v2.0.0")
	assert.Equal(t, "sha256:previous", updated.Status.MigrationsHash)
	assert.Nil(t, updated.Status.Attempt, "must not invent an attempt snapshot from current desired")
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, migrav1.ReasonMigrationQueued, cond.Reason)

	// Next reconcile runs the current desired state from scratch.
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1, "verified terminal legacy Job is replaced by the fresh desired Job")
	assert.NotEqual(t, legacyJob.Name, jobs.Items[0].Name)
	assert.Equal(t, "registry.example.com/my-service:v2.0.0", jobs.Items[0].Spec.Template.Spec.InitContainers[0].Image)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v2.0.0", updated.Status.Attempt.Tag)
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
}

// TestLegacyRunningJobCompletion_UnchangedDesiredDoesNotMarkApplied pins that
// even when desired still equals the legacy spec tag, an unknown legacy Job
// is not treated as proof that the desired tag was applied — even when the
// old Job already occupies the exact deterministic Job name for desired.
func TestLegacyRunningJobCompletion_UnchangedDesiredDoesNotMarkApplied(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.2.0"
	desiredJobName := migrationJobName(
		release.Name, release.Spec.Tag, "", "", "", release.Spec.MigraineImage,
	)
	legacyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      desiredJobName,
			Namespace: release.Namespace,
			UID:       types.UID("uid-legacy-same"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        legacyJob.Name,
		ObservedJobUID: legacyJob.UID,
	}

	r, cl := newReconciler(release, legacyJob)
	ctx := context.Background()

	// 1. Terminal reconcile: queue desired and remove the verified old Job so
	// reconcileNewTag cannot adopt the old terminal result under the same name.
	res, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, migrav1.PhaseApplied, updated.Status.Phase)
	assert.Empty(t, updated.Status.CurrentTag)
	assert.Nil(t, updated.Status.Attempt)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1.ReasonMigrationQueued, cond.Reason)

	var gone batchv1.Job
	err = cl.Get(ctx, types.NamespacedName{Name: desiredJobName, Namespace: release.Namespace}, &gone)
	assert.True(t, apierrors.IsNotFound(err) || !gone.DeletionTimestamp.IsZero(),
		"verified terminal legacy Job must be deleted before retrying desired, got err=%v", err)

	// 2. Retry reconcile: create a fresh Job for desired and record its Attempt.
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, desiredJobName, updated.Status.Attempt.JobName)
	assert.NotEqual(t, legacyJob.UID, updated.Status.Attempt.JobUID,
		"adopting the old terminal Job UID must never happen")

	var freshJob batchv1.Job
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: desiredJobName, Namespace: release.Namespace}, &freshJob))
	if freshJob.UID == "" {
		freshJob.UID = types.UID("uid-fresh-run")
		require.NoError(t, cl.Update(ctx, &freshJob))
	}

	// 3. Following reconcile: the fresh Job has not run yet, so the release
	// must remain Running rather than reporting the old Job's Applied result.
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase,
		"old terminal Job result must never become current Applied")
	assert.Empty(t, updated.Status.CurrentTag, "last-success must stay untouched until the fresh Job succeeds")
	cond = meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, migrav1.ReasonMigrationRunning, cond.Reason)
}

// TestLegacyRunningJobTerminal_NotOwnedByRelease_FailsClosed verifies that a
// same-name terminal Job without proven release ownership is never deleted
// and its outcome is never adopted.
func TestLegacyRunningJobTerminal_NotOwnedByRelease_FailsClosed(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.2.0"
	desiredJobName := migrationJobName(
		release.Name, release.Spec.Tag, "", "", "", release.Spec.MigraineImage,
	)
	foreignJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      desiredJobName,
			Namespace: release.Namespace,
			UID:       types.UID("uid-foreign"),
			// No controller ownerReference for this release.
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        foreignJob.Name,
		ObservedJobUID: foreignJob.UID,
	}

	r, cl := newReconciler(release, foreignJob)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.Error(t, err, "unproven ownership must fail closed")

	var stillThere batchv1.Job
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: desiredJobName, Namespace: release.Namespace}, &stillThere),
		"foreign Job must never be deleted")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Empty(t, updated.Status.CurrentTag)
	assert.Nil(t, updated.Status.Attempt)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, migrav1.ReasonMigrationJobReplaced, cond.Reason)
}

// TestLegacyRunningJobTerminal_MissingObservedUID_FailsClosed verifies that
// when the old operator recorded no ObservedJobUID, the controller refuses to
// delete or adopt the same-name terminal Job.
func TestLegacyRunningJobTerminal_MissingObservedUID_FailsClosed(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v1.2.0"
	legacyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-job-no-uid",
			Namespace: release.Namespace,
			UID:       types.UID("uid-live"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:   migrav1.PhaseRunning,
		JobName: legacyJob.Name,
	}

	r, cl := newReconciler(release, legacyJob)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.Error(t, err, "missing observed UID means identity cannot be proven; must fail closed")

	var stillThere batchv1.Job
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: legacyJob.Name, Namespace: release.Namespace}, &stillThere))
	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Nil(t, updated.Status.Attempt)
}

// TestLegacyRunningJobStillRunning_DoesNotInventAttempt verifies that merely
// observing a running legacy Job does not persist guessed desired inputs.
func TestLegacyRunningJobStillRunning_DoesNotInventAttempt(t *testing.T) {
	legacyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-migrate-running",
			Namespace: "production",
			UID:       types.UID("uid-legacy-running"),
		},
	}
	release := newTestRelease()
	release.Spec.Tag = "v2.0.0"
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        legacyJob.Name,
		ObservedJobUID: legacyJob.UID,
		CurrentTag:     "v1.0.0",
	}

	r, cl := newReconciler(release, legacyJob)
	res, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Nil(t, updated.Status.Attempt, "running legacy observation must not persist guessed inputs")
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
}

// TestLegacyRunningJobFailure_DoesNotAttributeToDesired verifies a failed
// legacy Job queues the current desired state instead of failing that desired tag.
func TestLegacyRunningJobFailure_DoesNotAttributeToDesired(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = "v2.0.0"
	legacyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-migrate-failed",
			Namespace: "production",
			UID:       types.UID("uid-legacy-failed"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}},
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        legacyJob.Name,
		ObservedJobUID: legacyJob.UID,
		CurrentTag:     "v1.0.0",
	}

	r, cl := newReconciler(release, legacyJob)
	ctx := context.Background()
	res, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, migrav1.PhaseFailed, updated.Status.Phase)
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
	assert.Nil(t, updated.Status.Attempt)

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v2.0.0", updated.Status.Attempt.Tag)
}

// TestRunningJobReplacedUIDFailsClosed pins that a same-name Job with a
// different UID is never adopted nor allowed to complete the recorded attempt.
func TestRunningJobReplacedUIDFailsClosed(t *testing.T) {
	replacementJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "migrations-migrate-abc",
			Namespace: "production",
			UID:       types.UID("uid-replacement"),
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	release := newTestRelease()
	release.Spec.Tag = "v1.2.0"
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        replacementJob.Name,
		ObservedJobUID: types.UID("uid-original"),
		CurrentTag:     "v1.0.0",
		MigrationsHash: "sha256:old",
		Attempt: &migrav1.MigrationAttemptStatus{
			Tag:            "v1.0.0",
			MigrationsHash: "sha256:old",
			JobName:        replacementJob.Name,
			JobUID:         types.UID("uid-original"),
		},
	}

	r, cl := newReconciler(release, replacementJob)
	ctx := context.Background()

	for range 2 {
		_, err := r.Reconcile(ctx, requestFor(release))
		require.Error(t, err, "same-name different-UID Job on Running path must fail closed")

		var updated migrav1.MigraineRelease
		require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
		assert.NotEqual(t, migrav1.PhaseApplied, updated.Status.Phase)
		assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
		assert.Equal(t, "sha256:old", updated.Status.MigrationsHash)
		assert.Equal(t, types.UID("uid-original"), updated.Status.ObservedJobUID)
		require.NotNil(t, updated.Status.Attempt)
		assert.Equal(t, types.UID("uid-original"), updated.Status.Attempt.JobUID)
		cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, migrav1.ReasonMigrationJobReplaced, cond.Reason)
	}

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1, "must neither delete the unknown Job nor create a replacement behind its back")
}

// A failed migration records its immutable Attempt but must never overwrite
// the last successful tag, migrationTag, or catalogue hash — the hash in
// particular selects the archive mounted for a subsequent rollback.
func TestFailedDoesNotReplaceLastSuccessfulCatalogue(t *testing.T) {
	migrationsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "production"},
		Data:       map[string]string{migrationsTarKey: validTestArchive(t)},
	}
	hashV2 := hashConfigMapData(migrationsCM.Data)

	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{
		ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
	}
	release.Spec.Tag = "v2.0.0"
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:               migrav1.PhaseApplied,
		CurrentTag:          "v1.0.0",
		CurrentMigrationTag: "v0.0.1",
		MigrationsHash:      "sha256:applied-v1",
	}

	r, cl := newReconciler(release, migrationsCM)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, hashV2, updated.Status.Attempt.MigrationsHash)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	job := jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v2.0.0", updated.Status.Attempt.Tag, "failed attempt must still be recorded")
	assert.Equal(t, hashV2, updated.Status.Attempt.MigrationsHash)
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag, "failed run must not replace last successful tag")
	assert.Equal(t, "v0.0.1", updated.Status.CurrentMigrationTag, "failed run must not replace last successful migrationTag")
	assert.Equal(t, "sha256:applied-v1", updated.Status.MigrationsHash, "failed run must not replace last successful catalogue hash")
}

// When migrationTag changes for the same deploy tag and the migration fails,
// the Failed no-op guard must compare desired against the failed Attempt —
// not the previous successful CurrentMigrationTag — otherwise the controller
// re-adopts the same failed Job and loops Failed -> Running -> Failed.
func TestFailedChangedMigrationTagDoesNotLoop(t *testing.T) {
	imageCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "production"},
		Data:       map[string]string{"migrationTag": "v0.0.2"},
	}
	release := newTestRelease()
	release.Spec.Tag = "v1.2.0"
	release.Spec.MigrationTagFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "migrationTag"},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:               migrav1.PhaseApplied,
		CurrentTag:          "v1.2.0",
		CurrentMigrationTag: "v0.0.1",
	}

	r, cl := newReconciler(release, imageCM)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v0.0.2", updated.Status.Attempt.MigrationTag)
	failedJobName := updated.Status.JobName

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	job := jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))

	for range 3 {
		res, err := r.Reconcile(ctx, requestFor(release))
		require.NoError(t, err)
		assert.Zero(t, res.RequeueAfter, "unchanged failed inputs with a live failed Job must be a no-op")

		require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
		assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
		assert.Equal(t, failedJobName, updated.Status.JobName)
	}

	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1, "must not create or re-adopt the failed Job in a loop")
	assert.Equal(t, "v0.0.1", updated.Status.CurrentMigrationTag)
}

// A transient tagFrom failure after a successful run must not leave the
// release stuck in Failed once the ConfigMap recovers with the same tag.
// The retained Attempt belongs to a successful Job, not a failed migration.
func TestEarlyTagResolutionFailureRecoversToApplied(t *testing.T) {
	svcCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "production"},
		Data:       map[string]string{"tag": "v1.0.0"},
	}
	release := newTestRelease()
	release.Spec.Tag = ""
	release.Spec.TagFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "tag"},
	}

	r, cl := newReconciler(release, svcCM)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	job := jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseApplied, updated.Status.Phase)
	require.Equal(t, "v1.0.0", updated.Status.CurrentTag)

	// ConfigMap loses the key temporarily: early resolution sets Failed but
	// keeps the successful Attempt and its live completed Job.
	svcCM.Data = map[string]string{}
	require.NoError(t, cl.Update(ctx, svcCM))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.Error(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)

	// Restoring the same tag must reconcile back to Applied rather than
	// treating the retained successful Attempt as a failed run to wait on.
	svcCM.Data = map[string]string{"tag": "v1.0.0"}
	require.NoError(t, cl.Update(ctx, svcCM))
	for range 2 {
		_, err = r.Reconcile(ctx, requestFor(release))
		require.NoError(t, err)
	}
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseApplied, updated.Status.Phase)
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1.ReasonMigrationsApplied, cond.Reason)
	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1)
}

// Same recovery contract when migrationTag temporarily resolves to empty
// after a successful run and is then restored to the same value.
func TestEarlyEmptyMigrationTagFailureRecoversToApplied(t *testing.T) {
	svcCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "production"},
		Data:       map[string]string{"migrationTag": "v0.0.1"},
	}
	release := newTestRelease()
	release.Spec.Tag = "v1.0.0"
	release.Spec.MigrationTagFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "migrationTag"},
	}

	r, cl := newReconciler(release, svcCM)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	job := jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseApplied, updated.Status.Phase)
	require.Equal(t, "v0.0.1", updated.Status.CurrentMigrationTag)

	svcCM.Data["migrationTag"] = ""
	require.NoError(t, cl.Update(ctx, svcCM))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)

	svcCM.Data["migrationTag"] = "v0.0.1"
	require.NoError(t, cl.Update(ctx, svcCM))
	for range 2 {
		_, err = r.Reconcile(ctx, requestFor(release))
		require.NoError(t, err)
	}
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseApplied, updated.Status.Phase)
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
	assert.Equal(t, "v0.0.1", updated.Status.CurrentMigrationTag)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1.ReasonMigrationsApplied, cond.Reason)
	require.NoError(t, cl.List(ctx, &jobs))
	assert.Len(t, jobs.Items, 1)
}

// A change to the ConfigMap backing spec.deployIdFrom must wake the release
// so a new CI deploy nonce produces a fresh migration Job.
func TestDeployIDConfigMapTriggersReconcile(t *testing.T) {
	release := newTestRelease()
	release.Spec.DeployIDFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "ci-deploy", Key: "deployId"},
	}
	deployCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ci-deploy", Namespace: release.Namespace},
		Data:       map[string]string{"deployId": "pipe-2-job-9"},
	}

	r, _ := newReconciler(release, deployCM)
	reqs := r.configMapToReleases(context.Background(), deployCM)
	require.Len(t, reqs, 1)
	assert.Equal(t, requestFor(release), reqs[0])

	unrelated := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "other-cm", Namespace: release.Namespace},
	}
	assert.Empty(t, r.configMapToReleases(context.Background(), unrelated))
}

// Status.LastTransitionTime must only move when the phase actually changes,
// not on every periodic status refresh while a Job runs.
func TestLastTransitionTimeStableWithinSamePhase(t *testing.T) {
	release := newTestRelease()
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)

	past := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	updated.Status.LastTransitionTime = &past
	require.NoError(t, cl.Status().Update(ctx, &updated))

	// Running -> Running status refresh must keep the original transition time.
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	require.NotNil(t, updated.Status.LastTransitionTime)
	assert.True(t, updated.Status.LastTransitionTime.Time.Equal(past.Time),
		"LastTransitionTime must stay stable within the same phase")

	// Running -> Applied is a real phase transition and must advance it.
	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	job := jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))

	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseApplied, updated.Status.Phase)
	require.NotNil(t, updated.Status.LastTransitionTime)
	assert.True(t, updated.Status.LastTransitionTime.After(past.Time),
		"LastTransitionTime must advance on a real phase change")
}

// A temporary tagFrom failure while a Job is Running must not move the
// release out of Running, disarm deletion protection, or start a second Job.
// A changed desired tag restored from the ConfigMap queues only after the old
// Job reaches a terminal state.
func TestRunningTagFromResolutionErrorKeepsRunningAndQueuesChangedDesired(t *testing.T) {
	svcCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "production"},
		Data:       map[string]string{"tag": "v1.0.0"},
	}
	release := newTestRelease()
	release.Spec.Tag = ""
	release.Spec.TagFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-image", Key: "tag"},
	}

	r, cl := newReconciler(release, svcCM)
	ctx := context.Background()
	req := requestFor(release)

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v1.0.0", updated.Status.Attempt.Tag)
	oldJobName := updated.Status.JobName
	oldJobUID := updated.Status.ObservedJobUID

	// tagFrom temporarily loses its ConfigMap: phase must stay Running.
	svcCM.Data = map[string]string{}
	require.NoError(t, cl.Update(ctx, svcCM))
	_, err = r.Reconcile(ctx, req)
	require.Error(t, err, "tag resolution failure still backs off")
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase,
		"Running must not flip to Failed during a temporary tagFrom outage")
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, oldJobName, updated.Status.Attempt.JobName)
	assert.Equal(t, oldJobUID, updated.Status.Attempt.JobUID)

	// Desired changes to v2.0.0 while the old Job is still running: no second Job.
	svcCM.Data = map[string]string{"tag": "v2.0.0"}
	require.NoError(t, cl.Update(ctx, svcCM))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1, "changed desired must wait for the running Job")
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)

	// Old Job completes: outcome belongs to v1.0.0, and the next reconcile runs v2.0.0.
	job := jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	assert.Equal(t, "v1.0.0", updated.Status.CurrentTag)
	assert.NotEqual(t, "v2.0.0", updated.Status.CurrentTag)
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1, "new Job waits until after terminal outcome is recorded")

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 2, "restored changed desired starts once the old Job is terminal")
}

// Same Running guarantee for migrationTagFrom, including deleting the release
// while migrationTag resolution is failing: the finalizer must hold until the
// active owned Job reaches a terminal state.
func TestRunningMigrationTagResolutionErrorKeepsRunningAndHoldsDeletion(t *testing.T) {
	svcCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-release", Namespace: "production"},
		Data:       map[string]string{"migrationTag": "v0.0.1"},
	}
	release := newTestRelease()
	release.Spec.MigrationTagFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "svc-release", Key: "migrationTag"},
	}

	r, cl := newReconciler(release, svcCM)
	ctx := context.Background()
	req := requestFor(release)

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	require.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	require.NotNil(t, updated.Status.Attempt)
	assert.Equal(t, "v0.0.1", updated.Status.Attempt.MigrationTag)
	oldJobName := updated.Status.JobName

	// migrationTag resolves empty temporarily: phase must stay Running.
	svcCM.Data["migrationTag"] = ""
	require.NoError(t, cl.Update(ctx, svcCM))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase,
		"Running must not flip to Failed during a temporary migrationTagFrom outage")
	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)

	// Request deletion while migrationTag resolution is still empty.
	require.NoError(t, cl.Delete(ctx, &updated))
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated),
		"active migration Job must hold the finalizer even after a resolution error")
	assert.Contains(t, updated.Finalizers, migrationFinalizer)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1.ReasonDeletionPending, cond.Reason)
	var job batchv1.Job
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: oldJobName, Namespace: updated.Namespace}, &job))

	// Once the active Job completes, deletion proceeds.
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cl.Status().Update(ctx, &job))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	err = cl.Get(ctx, req.NamespacedName, &updated)
	assert.True(t, apierrors.IsNotFound(err), "finalizer releases once the active Job is terminal")
}

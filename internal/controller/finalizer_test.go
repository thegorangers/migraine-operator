package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newDeletingRelease returns a release that is already marked for deletion and
// carries the finalizer. Both are required together: the fake client (like the
// API server) will not persist a deletionTimestamp on an object with no
// finalizer — it just deletes it.
func newDeletingRelease() *migrav1.MigraineRelease {
	release := newTestRelease()
	now := metav1.Now()
	release.DeletionTimestamp = &now
	release.Finalizers = []string{migrationFinalizer}

	return release
}

func newReconciler(objs ...client.Object) (*MigraineReleaseReconciler, client.Client) {
	scheme := newScheme()
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objs {
		if _, ok := o.(*migrav1.MigraineRelease); ok {
			builder = builder.WithStatusSubresource(o)
		}
	}
	cl := builder.WithObjects(objs...).Build()

	return &MigraineReleaseReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(10),
	}, cl
}

func requestFor(release *migrav1.MigraineRelease) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{
		Name:      release.Name,
		Namespace: release.Namespace,
	}}
}

// A release the controller has seen must carry the finalizer, otherwise a
// delete races straight past us to the garbage collector.
func TestReconcile_AddsFinalizerOnFirstSight(t *testing.T) {
	release := newTestRelease()
	require.Empty(t, release.Finalizers, "fixture must start without the finalizer")

	r, cl := newReconciler(release)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.Contains(t, updated.Finalizers, migrationFinalizer,
		"the controller must claim the release before doing anything that can create a Job")
}

// The reason the finalizer exists: `kubectl delete migrainerelease` while a
// migration is applying must not cascade-delete the Job out from under an
// in-flight transaction. Deletion waits.
func TestReconcile_DeletionBlockedWhileMigrationRunning(t *testing.T) {
	release := newDeletingRelease()
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-inflight",
			Namespace: release.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
			UID: types.UID("uid-inflight"),
		},
		// No terminal condition: still applying.
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release, job)

	res, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "must keep polling until the migration reaches a terminal state")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated),
		"release must still exist: the finalizer is holding deletion")
	assert.Contains(t, updated.Finalizers, migrationFinalizer)

	// The Job must be untouched — deleting it is exactly the harm we prevent.
	var stillThere batchv1.Job
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{
		Name: job.Name, Namespace: job.Namespace,
	}, &stillThere), "the in-flight migration Job must survive the delete request")

	// Operators need to see why the delete is hanging.
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
	require.NotNil(t, cond, "a Ready condition must explain the pending deletion")
	assert.Equal(t, migrav1.ReasonDeletionPending, cond.Reason)
}

// Once the migration reaches a terminal state there is nothing left to protect,
// so the finalizer must come off and let the delete through.
func TestReconcile_DeletionProceedsWhenJobComplete(t *testing.T) {
	release := newDeletingRelease()
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-done",
			Namespace: release.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
			UID: types.UID("uid-done"),
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}},
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release, job)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), requestFor(release).NamespacedName, &updated)
	assert.True(t, apierrors.IsNotFound(err),
		"with the finalizer removed the release must be gone, got err=%v", err)
}

// A release that never started a migration has nothing in flight — deleting it
// must not hang for a single reconcile cycle.
func TestReconcile_DeletionProceedsWhenNoJobRecorded(t *testing.T) {
	release := newDeletingRelease()
	release.Status = migrav1.MigraineReleaseStatus{Phase: migrav1.PhasePending}

	r, cl := newReconciler(release)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), requestFor(release).NamespacedName, &updated)
	assert.True(t, apierrors.IsNotFound(err),
		"nothing to protect, so nothing to wait for; got err=%v", err)
}

// The recorded Job is gone (evicted, TTL-reaped, deleted by hand). There is no
// transaction left to protect and no way to learn more by waiting.
func TestReconcile_DeletionProceedsWhenRecordedJobVanished(t *testing.T) {
	release := newDeletingRelease()
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        "test-migrations-migrate-vanished",
		ObservedJobUID: types.UID("uid-vanished"),
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), requestFor(release).NamespacedName, &updated)
	assert.True(t, apierrors.IsNotFound(err),
		"a vanished Job cannot be waited on; got err=%v", err)
}

// Deletion protection follows the actual active owned Job, not Phase alone:
// even if an earlier error left Phase=Failed, an active owned Job still holds
// deletion, whereas an active foreign Job does not.
func TestDeletionHoldDependsOnActiveOwnedJobNotPhase(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ownerID types.UID
		hold    bool
	}{
		{"active owned job holds despite Failed phase", "test-uid-123", true},
		{"active foreign job does not hold", "uid-other-release", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := newDeletingRelease()
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migrations-migrate-active",
					Namespace: release.Namespace,
					UID:       types.UID("uid-active"),
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: migrav1.GroupVersion.String(),
						Kind:       "MigraineRelease",
						Name:       release.Name,
						UID:        tc.ownerID,
						Controller: ptr.To(true),
					}},
				},
			}
			release.Status = migrav1.MigraineReleaseStatus{
				Phase:          migrav1.PhaseFailed,
				JobName:        job.Name,
				ObservedJobUID: job.UID,
			}

			r, cl := newReconciler(release, job)
			res, err := r.Reconcile(context.Background(), requestFor(release))
			require.NoError(t, err)

			var updated migrav1.MigraineRelease
			getErr := cl.Get(context.Background(), requestFor(release).NamespacedName, &updated)
			if !tc.hold {
				assert.True(t, apierrors.IsNotFound(getErr))
				return
			}
			require.NoError(t, getErr)
			assert.Positive(t, res.RequeueAfter)
			assert.Contains(t, updated.Finalizers, migrationFinalizer)
			cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
			require.NotNil(t, cond)
			assert.Equal(t, migrav1.ReasonDeletionPending, cond.Reason)
		})
	}
}

// Escape hatch. A migration wedged on a lock would otherwise make the release
// undeletable forever — trading a data-safety failure for an availability one.
func TestReconcile_ForceAnnotationReleasesStuckMigration(t *testing.T) {
	release := newDeletingRelease()
	release.Annotations = map[string]string{forceDeleteAnnotation: "true"}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-wedged",
			Namespace: release.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
			UID: types.UID("uid-wedged"),
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release, job)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	err = cl.Get(context.Background(), requestFor(release).NamespacedName, &updated)
	assert.True(t, apierrors.IsNotFound(err),
		"the force annotation must release the hold even mid-migration; got err=%v", err)
}

// Only the literal "true" forces. A typo must fail closed — keep protecting.
func TestReconcile_ForceAnnotationFailsClosedOnJunkValue(t *testing.T) {
	release := newDeletingRelease()
	release.Annotations = map[string]string{forceDeleteAnnotation: "yes-please"}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-inflight",
			Namespace: release.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
			UID: types.UID("uid-inflight"),
		},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:          migrav1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release, job)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated),
		"an unrecognised annotation value must not release the hold")
	assert.Contains(t, updated.Finalizers, migrationFinalizer)
}

// A deleting release must not start new work on its way out.
func TestReconcile_DeletionDoesNotCreateJob(t *testing.T) {
	release := newDeletingRelease()
	release.Status = migrav1.MigraineReleaseStatus{Phase: migrav1.PhasePending}

	r, cl := newReconciler(release)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobs))
	assert.Empty(t, jobs.Items, "reconcile of a deleting release must not create a migration Job")
}

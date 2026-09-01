package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// A failure has to be returned, not swallowed behind a fixed RequeueAfter.
// controller-runtime's rate limiter only engages on a returned error; with
// `nil` the reconciler polls a permanently broken release every 10 seconds
// forever, re-reading its Secret each time.
func TestReconcile_TagResolutionFailure_ReturnsError(t *testing.T) {
	release := newTestRelease()
	release.Spec.Tag = ""
	release.Spec.TagFrom = &migrav1alpha1.TagFrom{
		ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{Name: "absent-cm", Key: "tag"},
	}

	r, cl := newReconciler(release)

	res, err := r.Reconcile(context.Background(), requestFor(release))
	require.Error(t, err, "an unresolvable tag must reach the workqueue as an error")
	assert.Zero(t, res.RequeueAfter,
		"a returned error carries its own backoff; a RequeueAfter alongside it would override that")

	// The operator still has to be able to see why.
	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1alpha1.PhaseFailed, updated.Status.Phase)
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1alpha1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1alpha1.ReasonConfigMapNotFound, cond.Reason)
}

// An empty migrationTag is not a transient failure — it is CI not having
// written the key yet. The reconciler watches those ConfigMaps, so the write
// wakes it. Retrying on a timer in the meantime buys nothing.
func TestReconcile_EmptyMigrationTag_WaitsForTheConfigMapEvent(t *testing.T) {
	release := newTestRelease()
	release.Spec.MigrationTagFrom = &migrav1alpha1.TagFrom{
		ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{Name: "absent-cm", Key: "migrationTag"},
	}

	r, cl := newReconciler(release)

	res, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err, "a missing CI value is not an error to retry, it is a state to wait in")
	assert.Zero(t, res.RequeueAfter, "the ConfigMap watch is what resumes this release")

	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1alpha1.ConditionReady)
	require.NotNil(t, cond, "the reason must still say what is missing")
	assert.Equal(t, migrav1alpha1.ReasonMigrationTagEmpty, cond.Reason)
}

// Polling a Job that is genuinely in flight is not the same thing as retrying
// a failure, and must keep its timer: the running-long reason and the elapsed
// gauge are refreshed on that tick.
func TestReconcile_RunningJob_KeepsItsPoll(t *testing.T) {
	release := newTestRelease()

	r, _ := newReconciler(release)

	res, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "a launched migration is polled, not backed off")
}

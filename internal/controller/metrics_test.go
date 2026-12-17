package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

func resetMetrics() {
	phaseGauge.Reset()
	runningSecondsGauge.Reset()
	migrationTotal.Reset()
}

// Alerting needs the phase as a number. Exactly one phase must be 1 at a time,
// or a rule like "Failed for 15m" fires on a release that recovered.
func TestPhaseMetric_OnlyCurrentPhaseIsSet(t *testing.T) {
	resetMetrics()

	recordPhase("production", "svc", migrav1alpha1.PhaseRunning)
	assert.InDelta(t, 1, testutil.ToFloat64(
		phaseGauge.WithLabelValues("production", "svc", string(migrav1alpha1.PhaseRunning))), 0.001)
	assert.InDelta(t, 0, testutil.ToFloat64(
		phaseGauge.WithLabelValues("production", "svc", string(migrav1alpha1.PhaseApplied))), 0.001)

	recordPhase("production", "svc", migrav1alpha1.PhaseApplied)
	assert.InDelta(t, 1, testutil.ToFloat64(
		phaseGauge.WithLabelValues("production", "svc", string(migrav1alpha1.PhaseApplied))), 0.001)
	assert.InDelta(t, 0, testutil.ToFloat64(
		phaseGauge.WithLabelValues("production", "svc", string(migrav1alpha1.PhaseRunning))), 0.001,
		"the previous phase must be cleared, or two phases read as true at once")
}

// The whole point of item 4: "this migration has been running for 40 minutes"
// must be expressible as a query.
func TestReconcile_RunningMigrationExportsElapsedSeconds(t *testing.T) {
	resetMetrics()

	release := newTestRelease()
	start := metav1.NewTime(time.Now().Add(-40 * time.Minute))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-slow",
			Namespace: release.Namespace,
			UID:       types.UID("uid-slow"),
		},
		Status: batchv1.JobStatus{StartTime: &start},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, _ := newReconciler(release, job)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	elapsed := testutil.ToFloat64(runningSecondsGauge.WithLabelValues(release.Namespace, release.Name))
	assert.Greater(t, elapsed, (39 * time.Minute).Seconds(),
		"the gauge must carry how long the migration has been running")
}

// A finished migration must stop reporting elapsed time, or the alert that
// fired on it never resolves.
func TestReconcile_CompletedMigrationClearsElapsedSeconds(t *testing.T) {
	resetMetrics()

	release := newTestRelease()
	start := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-done",
			Namespace: release.Namespace,
			UID:       types.UID("uid-done"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1alpha1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{
			StartTime:      &start,
			CompletionTime: ptrTime(time.Now()),
			Conditions:     []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}},
		},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, _ := newReconciler(release, job)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	assert.InDelta(t, 0, testutil.ToFloat64(
		runningSecondsGauge.WithLabelValues(release.Namespace, release.Name)), 0.001,
		"a finished migration is not still running")
	assert.InDelta(t, 1, testutil.ToFloat64(
		migrationTotal.WithLabelValues(release.Namespace, release.Name, resultSucceeded)), 0.001)
}

// A failed migration must be countable separately — "how often do migrations
// fail here" is the question a rate() answers.
func TestReconcile_FailedMigrationIsCounted(t *testing.T) {
	resetMetrics()

	release := newTestRelease()
	start := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-bad",
			Namespace: release.Namespace,
			UID:       types.UID("uid-bad"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1alpha1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: batchv1.JobStatus{
			StartTime:  &start,
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}},
		},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, _ := newReconciler(release, job)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	assert.InDelta(t, 1, testutil.ToFloat64(
		migrationTotal.WithLabelValues(release.Namespace, release.Name, resultFailed)), 0.001)
	assert.InDelta(t, 0, testutil.ToFloat64(
		runningSecondsGauge.WithLabelValues(release.Namespace, release.Name)), 0.001)
}

// Series keyed by a deleted object leak forever and keep alerts firing for
// something that no longer exists. The finalizer gives us the hook to clean up.
func TestReconcile_DeletionDropsMetricSeries(t *testing.T) {
	resetMetrics()

	release := newDeletingRelease()
	release.Status = migrav1alpha1.MigraineReleaseStatus{Phase: migrav1alpha1.PhasePending}
	recordPhase(release.Namespace, release.Name, migrav1alpha1.PhaseRunning)
	runningSecondsGauge.WithLabelValues(release.Namespace, release.Name).Set(120)

	r, _ := newReconciler(release)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	assert.Equal(t, 0, testutil.CollectAndCount(phaseGauge),
		"phase series must not outlive the release")
	assert.Equal(t, 0, testutil.CollectAndCount(runningSecondsGauge),
		"elapsed-time series must not outlive the release")
}

// Early failures (before a Job is ever created) must still publish the Failed
// phase gauge, or alerts watching migraine_release_phase stay silent while the
// release is stuck failing tag/migrationTag resolution.
func TestEarlyResolutionFailureUpdatesPhaseMetric(t *testing.T) {
	t.Run("tag resolution failure", func(t *testing.T) {
		resetMetrics()
		release := newTestRelease()
		release.Spec.Tag = ""
		release.Spec.TagFrom = &migrav1alpha1.TagFrom{
			ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{Name: "absent-cm", Key: "tag"},
		}
		r, _ := newReconciler(release)

		_, err := r.Reconcile(context.Background(), requestFor(release))
		require.Error(t, err)

		assert.InDelta(t, 1, testutil.ToFloat64(
			phaseGauge.WithLabelValues(release.Namespace, release.Name, string(migrav1alpha1.PhaseFailed))), 0.001)
		assert.InDelta(t, 0, testutil.ToFloat64(
			phaseGauge.WithLabelValues(release.Namespace, release.Name, string(migrav1alpha1.PhaseRunning))), 0.001)
	})

	t.Run("empty migration tag", func(t *testing.T) {
		resetMetrics()
		release := newTestRelease()
		release.Spec.MigrationTagFrom = &migrav1alpha1.TagFrom{
			ConfigMapKeyRef: migrav1alpha1.ConfigMapKeyRef{Name: "absent-cm", Key: "migrationTag"},
		}
		r, _ := newReconciler(release)

		_, err := r.Reconcile(context.Background(), requestFor(release))
		require.NoError(t, err)

		assert.InDelta(t, 1, testutil.ToFloat64(
			phaseGauge.WithLabelValues(release.Namespace, release.Name, string(migrav1alpha1.PhaseFailed))), 0.001)
		assert.InDelta(t, 0, testutil.ToFloat64(
			phaseGauge.WithLabelValues(release.Namespace, release.Name, string(migrav1alpha1.PhaseRunning))), 0.001)
	})
}

func ptrTime(t time.Time) *metav1.Time {
	mt := metav1.NewTime(t)

	return &mt
}

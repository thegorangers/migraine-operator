package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// jobPastDeadline has existed since v0.10.0 and classifyRunningJob calls it,
// but nothing ever set the field it reads — the branch was unreachable for any
// Job this operator created. Wiring the spec field is what makes it live.
func TestBuildMigrationJob_WritesActiveDeadlineSeconds(t *testing.T) {
	release := newTestRelease()
	release.Spec.JobActiveDeadlineSeconds = ptr.To(int64(1800))

	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.ActiveDeadlineSeconds,
		"the deadline must reach the Job, or jobPastDeadline can never fire")
	assert.Equal(t, int64(1800), *job.Spec.ActiveDeadlineSeconds)
}

// No deadline by default: a wrong one terminates a legitimate long migration
// partway through, which is worse than the hang it guards against. Opting in
// is the operator's call.
func TestBuildMigrationJob_NoDeadlineByDefault(t *testing.T) {
	release := newTestRelease()

	job := buildMigrationJob(release, "", "test-job", "")

	assert.Nil(t, job.Spec.ActiveDeadlineSeconds,
		"an imposed default deadline would kill migrations nobody asked it to kill")
}

func TestJobRunningLong(t *testing.T) {
	// Deliberately not runningLongThreshold: the parameter exists so callers
	// can choose, and a test that reuses the production value never checks that.
	const threshold = 10 * time.Minute

	newJob := func(started time.Duration, conds ...batchv1.JobCondition) *batchv1.Job {
		start := metav1.NewTime(time.Now().Add(-started))

		return &batchv1.Job{
			Status: batchv1.JobStatus{StartTime: &start, Conditions: conds},
		}
	}

	t.Run("under threshold", func(t *testing.T) {
		assert.False(t, jobRunningLong(newJob(5*time.Minute), threshold))
	})

	t.Run("over threshold", func(t *testing.T) {
		assert.True(t, jobRunningLong(newJob(20*time.Minute), threshold))
	})

	t.Run("not started", func(t *testing.T) {
		assert.False(t, jobRunningLong(&batchv1.Job{}, threshold))
	})

	t.Run("finished jobs are not running long", func(t *testing.T) {
		done := batchv1.JobCondition{Type: batchv1.JobComplete, Status: "True"}
		assert.False(t, jobRunningLong(newJob(20*time.Minute, done), threshold),
			"a Job that ran long and succeeded is history, not an incident")

		failed := batchv1.JobCondition{Type: batchv1.JobFailed, Status: "True"}
		assert.False(t, jobRunningLong(newJob(20*time.Minute, failed), threshold))
	})

	t.Run("nil job", func(t *testing.T) {
		assert.False(t, jobRunningLong(nil, threshold))
	})
}

// The point of the whole item: a migration wedged on a database lock must
// become visible without a human noticing it. Reporting costs nothing and
// kills nothing, so it applies whether or not a deadline was set.
func TestReconcile_LongRunningMigrationIsReported(t *testing.T) {
	release := newTestRelease()
	start := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-wedged",
			Namespace: release.Namespace,
			UID:       types.UID("uid-wedged"),
		},
		Status: batchv1.JobStatus{StartTime: &start},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release, job)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))

	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1alpha1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1alpha1.ReasonMigrationRunningLong, cond.Reason)
	assert.Contains(t, cond.Message, job.Name, "the message must name the Job to look at")

	// Reporting must not terminate anything.
	var stillThere batchv1.Job
	assert.NoError(t, cl.Get(context.Background(), types.NamespacedName{
		Name: job.Name, Namespace: job.Namespace,
	}, &stillThere), "reporting a slow migration must never kill it")
	assert.Equal(t, migrav1alpha1.PhaseRunning, updated.Status.Phase)
}

// A migration that is merely slow, not wedged, keeps the plain reason.
func TestReconcile_NormalMigrationKeepsRunningReason(t *testing.T) {
	release := newTestRelease()
	start := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-migrations-migrate-fresh",
			Namespace: release.Namespace,
			UID:       types.UID("uid-fresh"),
		},
		Status: batchv1.JobStatus{StartTime: &start},
	}
	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseRunning,
		JobName:        job.Name,
		ObservedJobUID: job.UID,
		CurrentTag:     release.Spec.Tag,
	}

	r, cl := newReconciler(release, job)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1alpha1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1alpha1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, migrav1alpha1.ReasonMigrationRunning, cond.Reason)
}

// An explicit deadline is the more specific statement, so it wins over the
// generic "this is taking a while".
func TestClassifyRunningJob_DeadlineBeatsRunningLong(t *testing.T) {
	release := newTestRelease()
	start := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: release.Namespace},
		Spec:       batchv1.JobSpec{ActiveDeadlineSeconds: ptr.To(int64(60))},
		Status:     batchv1.JobStatus{StartTime: &start},
	}

	r, _ := newReconciler(release)
	reason, _ := r.classifyRunningJob(context.Background(), release, job)

	assert.Equal(t, migrav1alpha1.ReasonMigrationTimeout, reason)
}

package controller

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
)

// reconcileDeletion decides whether a MigraineRelease marked for deletion may
// actually go away.
//
// The whole point is the in-flight case. The migration Job carries an
// ownerReference back to the release, so a plain `kubectl delete
// migrainerelease` cascade-deletes the Job — and killing migraine partway
// through leaves the database wherever the interrupted transaction stopped.
// That is the one routine operator action that corrupts data, so deletion
// waits for the migration to finish.
//
// Everything else releases immediately: there is nothing to protect, and
// holding the object would only make the operator look broken.
func (r *MigraineReleaseReconciler) reconcileDeletion(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(release, migrationFinalizer) {
		// Someone else's finalizer is holding this, or ours is already gone.
		return ctrl.Result{}, nil
	}

	if hold, reason := r.deletionHold(ctx, release); hold {
		jobName := ""
		if attempt := observedAttempt(&release.Status); attempt != nil {
			jobName = attempt.JobName
		}
		log.Info("Deletion is waiting for the migration to finish",
			"job", jobName, "reason", reason)
		r.Recorder.Eventf(release, nil, "Normal", "DeletionPending", "Reconcile",
			"Deletion is waiting for migration Job %s to reach a terminal state. "+
				"Annotate with %s=true to release the hold.",
			jobName, forceDeleteAnnotation)

		if err := r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			setCondition(s, metav1.Condition{
				Type:               migrainev1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1.ReasonDeletionPending,
				Message:            reason,
				ObservedGeneration: release.Generation,
			})
		}); err != nil {
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	log.Info("Releasing the migration finalizer", "name", release.Name)
	// Drop this release's metric series before letting it go: a series keyed
	// by a deleted object never stops being scraped, so an alert on it would
	// fire for something nobody can look up.
	forgetRelease(release.Namespace, release.Name)
	controllerutil.RemoveFinalizer(release, migrationFinalizer)

	return ctrl.Result{}, r.Update(ctx, release)
}

// deletionHold reports whether a migration is still in flight, and why. The
// message is what an operator reads out of `kubectl describe` while wondering
// why their delete is hanging, so it names the Job and the way out.
func (r *MigraineReleaseReconciler) deletionHold(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
) (bool, string) {
	if release.Annotations[forceDeleteAnnotation] == labelValueTrue {
		// Deliberately exact-match: a typo must not silently disarm the
		// protection this whole file exists to provide.
		return false, ""
	}

	// Protection follows the actual active owned Job rather than Phase alone:
	// a transient tagFrom/migrationTagFrom error (or a lagging status write)
	// must never release an in-flight migration to the garbage collector.
	// A Job we cannot see cannot be waited on. recordedJob also treats a UID
	// mismatch as gone, which is what we want: a Job replaced by a third party
	// is not the transaction we were protecting.
	job, err := r.recordedJob(ctx, release)
	if err != nil {
		// Err on the side of protection — an API blip must not become a
		// green light to cascade-delete a running migration.
		jobName := ""
		if attempt := observedAttempt(&release.Status); attempt != nil {
			jobName = attempt.JobName
		}
		return true, "Cannot determine whether migration Job " +
			jobName + " is still running: " + err.Error()
	}
	if job == nil || !jobOwnedByRelease(job, release) {
		return false, ""
	}

	// Phase can lag a Job that has just finished: the status write happens on
	// the next reconcile, and this one may be it. Read the Job itself rather
	// than making the operator wait a cycle for bookkeeping.
	if isJobComplete(job) || isJobFailed(job) {
		return false, ""
	}

	return true, "Waiting for migration Job " + job.Name + " to finish before deleting. " +
		"Set annotation " + forceDeleteAnnotation + "=true to delete anyway " +
		"(this kills the migration mid-apply)."
}

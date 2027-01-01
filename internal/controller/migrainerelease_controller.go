/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/internal/sourceimage"
)

const (
	requeueInterval            = 10 * time.Second
	schedulingStalledThreshold = 5 * time.Minute

	// runningLongThreshold is when an in-flight migration stops looking normal
	// and starts looking wedged. It only changes the reported reason — nothing
	// is terminated — so it is set generously enough to stay quiet for honest
	// long migrations while still surfacing a lock wait the same day.
	runningLongThreshold = 30 * time.Minute

	// migrationFinalizer keeps a MigraineRelease alive until any migration it
	// launched has reached a terminal state. Without it, deleting the release
	// cascade-deletes the migration Job through its ownerReference — killing
	// migraine mid-apply and leaving the database in whatever state the
	// interrupted transaction left behind.
	migrationFinalizer = "migraine.gorangers.dev/migration-protection"

	// forceDeleteAnnotation releases the hold above without waiting. A
	// migration wedged on a lock would otherwise make the release
	// undeletable forever, trading a data-safety failure for an
	// availability one. Only the literal "true" forces: anything else,
	// including a typo, fails closed and keeps protecting.
	forceDeleteAnnotation = "migraine.gorangers.dev/force-delete"
)

// MigraineReleaseReconciler reconciles a MigraineRelease object
type MigraineReleaseReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=migraine.gorangers.dev,resources=migrainereleases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=migraine.gorangers.dev,resources=migrainereleases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=migraine.gorangers.dev,resources=migrainereleases/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// Archived migration catalogues are ConfigMaps the controller owns, so it
// needs create and delete on them. RBAC offers no way to narrow create to a
// name pattern; the namespaced installation component confines these verbs
// to the configured watch namespaces.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves the cluster state toward the desired state defined by the MigraineRelease resource.
func (r *MigraineReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// 1. Fetch the MigraineRelease resource.
	var release migrainev1.MigraineRelease
	if err := r.Get(ctx, req.NamespacedName, &release); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("MigraineRelease not found, skipping")
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}

	// 1a. Deletion. Handled before anything else: by the time a release is
	// being deleted its ConfigMaps and Secrets may already be gone, so tag
	// resolution below would fail on objects we no longer need.
	if !release.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, &release)
	}

	// 1b. Claim the release before any Job can be created. Ordering matters:
	// a finalizer added after the Job leaves a window where a delete races
	// past us to the garbage collector.
	if !controllerutil.ContainsFinalizer(&release, migrationFinalizer) {
		controllerutil.AddFinalizer(&release, migrationFinalizer)
		if err := r.Update(ctx, &release); err != nil {
			return ctrl.Result{}, err
		}
	}

	inputs, res, handled, err := r.resolveRunInputs(ctx, &release)
	if handled || err != nil {
		return res, err
	}
	tag, migrationTag, migrationsHash, sourceData := inputs.tag, inputs.migrationTag, inputs.migrationsHash, inputs.sourceData
	deployId, sourceIdentity := inputs.deployId, inputs.sourceIdentity

	// Archive the catalogue we can see, whatever happens next. Doing it only
	// when a Job is launched leaves an already-applied catalogue with no
	// archive — and after this operator is first rolled out, every release is
	// in exactly that state: applied, nothing to do, no Job, no archive. The
	// first rollback, the case the archive exists for, would find nothing.
	archiveErr := r.archiveCatalogue(ctx, &release, migrationTag, migrationsHash, sourceData)
	if archiveErr != nil {
		log.Error(archiveErr, "failed to archive migration catalogue", "hash", migrationsHash)
	}

	if err := r.recordArchiveOutcome(ctx, &release, archiveErr); err != nil {
		log.Error(err, "failed to record the archiving outcome")
	}

	// 5. No-op: tag, migrationTag, migrations, and image source identity are
	// unchanged from last success. A legacy status without an attempt cannot
	// prove that a newly pinned catalogue was applied, even at the same tag.
	sameSource := release.Status.Attempt == nil && !sourceimage.Pinned(release.Spec.Source.Image)
	if release.Status.Attempt != nil {
		sameSource = sourceIdentity == release.Status.Attempt.SourceIdentity
	}
	if release.Status.Phase == migrainev1.PhaseApplied &&
		tag == release.Status.CurrentTag &&
		migrationTag == release.Status.CurrentMigrationTag &&
		(migrationsHash == "" || migrationsHash == release.Status.MigrationsHash) &&
		sameSource {
		log.Info("Tag matches current, nothing to do", "tag", tag)
		return ctrl.Result{}, nil
	}

	// Don't retry failed migrations for the same resolved inputs — wait for a
	// change. Compare desired against the immutable Attempt snapshot rather
	// than last-success fields: a failed run leaves CurrentTag,
	// CurrentMigrationTag, and MigrationsHash pointing at the previous
	// success, so comparing desired to last-success would miss the guard and
	// re-adopt the same failed Job in a Failed -> Running -> Failed loop.
	//
	// Gate on ReasonMigrationFailed: early config resolution errors
	// (ConfigMapNotFound, MigrationTagEmpty) also set PhaseFailed while
	// retaining the previous successful Attempt. Holding on those would block
	// recovery forever once the ConfigMap returns with the same values.
	//
	// EXCEPT when the recorded Job is gone or replaced. v0.10.0 recovery branch:
	// if a human (or some external actor) deletes the failed Job, fall through
	// to reconcileNewTag and re-create. Without this, MigraineRelease stays
	// Failed forever until tag/migrationTag/migrationsHash changes — which
	// forced operators to issue a no-op redeploy just to free the reconciler.
	ready := meta.FindStatusCondition(release.Status.Conditions, migrainev1.ConditionReady)
	if release.Status.Phase == migrainev1.PhaseFailed &&
		ready != nil && ready.Reason == migrainev1.ReasonMigrationFailed &&
		failedAttemptMatchesDesired(&release.Status, tag, migrationsHash, migrationTag, deployId, release.Spec.MigraineImage, sourceIdentity) {
		jobAlive, err := r.recordedJobAlive(ctx, &release)
		if err != nil {
			return ctrl.Result{}, err
		}
		if jobAlive {
			log.Info("Last migration failed for these inputs, waiting for change", "tag", tag)
			return ctrl.Result{}, nil
		}
		var lastJobName string
		var lastJobUID types.UID
		if lastAttempt := observedAttempt(&release.Status); lastAttempt != nil {
			lastJobName, lastJobUID = lastAttempt.JobName, lastAttempt.JobUID
		}
		log.Info("Last migration Job is gone or replaced — re-creating",
			"jobName", lastJobName, "uid", lastJobUID)
		recoveryCounter.WithLabelValues(release.Namespace, release.Name).Inc()
		// Fall through to reconcileNewTag.
	}

	// 6. Job running: check its status against the immutable attempt snapshot,
	// never against desired inputs that may have changed while it ran.
	attempt := observedAttempt(&release.Status)
	if release.Status.Phase == migrainev1.PhaseRunning && attempt != nil {
		return r.reconcileRunningJob(ctx, &release, attempt, tag, migrationsHash, migrationTag, deployId, release.Spec.MigraineImage, sourceIdentity, true, sourceData)
	}

	// 7. Tag changed or first run: create a new migration Job.
	return r.reconcileNewTag(ctx, &release, tag, migrationsHash, migrationTag, deployId, sourceIdentity, sourceData)
}

// runInputs holds the desired inputs resolved once for a reconcile pass.
type runInputs struct {
	tag            string
	migrationTag   string
	migrationsHash string
	deployId       string
	sourceIdentity string
	sourceData     map[string]string
}

// resolveRunInputs resolves the desired tag, migration tag, and (for ConfigMap
// sources) the source payload once. When resolution fails while the release is
// Running, it observes the active Attempt with desired comparison deferred and
// returns handled=true so the release neither leaves Running nor starts a Job
// from partial inputs.
func (r *MigraineReleaseReconciler) resolveRunInputs(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
) (runInputs, ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)
	var inputs runInputs

	activeAttempt := observedAttempt(&release.Status)
	runningActive := release.Status.Phase == migrainev1.PhaseRunning && activeAttempt != nil

	// Existing objects may predate admission. Never create or recover a Job
	// using an invalid digest, but keep observing any attempt already running.
	if err := sourceimage.Validate(release.Spec.Source.Image); err != nil {
		if runningActive {
			res, runErr := r.reconcileRunningJob(ctx, release, activeAttempt, "", "", "", "", release.Spec.MigraineImage, "", false, nil)
			return runInputs{}, res, true, errors.Join(err, runErr)
		}
		statusErr := r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			s.Phase = migrainev1.PhaseFailed
			setCondition(s, metav1.Condition{
				Type: migrainev1.ConditionReady, Status: metav1.ConditionFalse,
				Reason: migrainev1.ReasonMigrationConfigError, Message: err.Error(),
				ObservedGeneration: release.Generation,
			})
		})
		return runInputs{}, ctrl.Result{}, true, errors.Join(err, statusErr)
	}

	// 2. Resolve the effective tag.
	tag, err := resolveTag(ctx, r.Client, release)
	if err != nil {
		if runningActive {
			log.Error(err, "Failed to resolve tag while migration Job is running; continuing to observe active attempt")
			res, runErr := r.reconcileRunningJob(ctx, release, activeAttempt, "", "", "", "", release.Spec.MigraineImage, "", false, nil)
			if runErr != nil {
				return runInputs{}, res, true, runErr
			}
			return runInputs{}, ctrl.Result{}, true, fmt.Errorf("resolve tag: %w", err)
		}
		log.Error(err, "Failed to resolve tag")
		_ = r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			s.Phase = migrainev1.PhaseFailed
			setCondition(s, metav1.Condition{
				Type:               migrainev1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1.ReasonConfigMapNotFound,
				Message:            err.Error(),
				ObservedGeneration: release.Generation,
			})
		})

		// Return the error rather than a fixed RequeueAfter. Only a returned
		// error engages the workqueue's exponential backoff; with nil, a
		// release that can never resolve its tag polls the API server every
		// ten seconds forever, re-reading its Secret each time. No
		// RequeueAfter alongside it — that would override the backoff.
		return runInputs{}, ctrl.Result{}, true, fmt.Errorf("resolve tag: %w", err)
	}
	inputs.tag = tag

	// 3. Resolve the migration tag (for --tag flag).
	migrationTag, err := resolveMigrationTag(ctx, r.Client, release)
	if err != nil {
		log.Info("Failed to resolve migration tag, proceeding without --tag", "error", err)
		migrationTag = ""
	}
	inputs.migrationTag = migrationTag

	// Fail if migrationTagFrom is configured but tag is empty — prevents silent empty-tag revisions.
	if release.Spec.MigrationTagFrom != nil && migrationTag == "" {
		if runningActive {
			log.Info("migrationTagFrom resolved empty while migration Job is running; continuing to observe active attempt")
			res, runErr := r.reconcileRunningJob(ctx, release, activeAttempt, "", "", "", "", release.Spec.MigraineImage, "", false, nil)
			return runInputs{}, res, true, runErr
		}
		log.Error(nil, "migrationTagFrom configured but resolved tag is empty")
		_ = r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			s.Phase = migrainev1.PhaseFailed
			setCondition(s, metav1.Condition{
				Type:               migrainev1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1.ReasonMigrationTagEmpty,
				Message:            "migrationTag is empty — ensure changelog.yml has version and CI sets migrationTag in ConfigMap",
				ObservedGeneration: release.Generation,
			})
		})

		// Not an error and not a timer: CI has not written the key yet, and
		// the ConfigMap watch below wakes this release when it does. Polling
		// in the meantime only adds load to the wait.
		return runInputs{}, ctrl.Result{}, true, nil
	}

	// 4. Read the source ConfigMap once and hash those exact bytes. The same
	// bytes feed history archiving, validation, and the immutable snapshot
	// mounted by a new Job, so a concurrent source edit cannot slip past
	// validation or diverge from the recorded attempt hash.
	if release.Spec.Source.ConfigMapRef != nil {
		data, err := r.readSourceConfigMap(ctx, release)
		if err != nil {
			if runningActive {
				res, runErr := r.reconcileRunningJob(ctx, release, activeAttempt, tag, "", migrationTag, "", release.Spec.MigraineImage, "", false, nil)
				if runErr != nil {
					return runInputs{}, res, true, runErr
				}
				return runInputs{}, ctrl.Result{}, true, fmt.Errorf("read source ConfigMap: %w", err)
			}
			log.Error(err, "Failed to compute migrations hash")

			return runInputs{}, ctrl.Result{}, true, fmt.Errorf("compute migrations hash: %w", err)
		}
		inputs.sourceData = data
		inputs.migrationsHash = hashConfigMapData(data)
	}

	// 5. Resolve the per-deploy nonce (e.g. "${CI_PIPELINE_ID}-${CI_JOB_ID}").
	// Empty only when deployIdFrom is unset. A configured deployIdFrom whose
	// ConfigMap read fails or whose key is missing/empty must fail closed:
	// falling back to an empty nonce would name the baseline Job and create or
	// adopt a duplicate run. An active attempt keeps Running and is observed
	// with desired comparison deferred; a Failed release keeps its Attempt.
	inputs.sourceIdentity = resolvedSourceIdentity(release.Spec.Source)
	deployId, err := resolveDeployID(ctx, r.Client, release)
	if err != nil {
		if runningActive {
			log.Error(err, "Failed to resolve deployId while migration Job is running; continuing to observe active attempt")
			res, runErr := r.reconcileRunningJob(ctx, release, activeAttempt, tag, inputs.migrationsHash, migrationTag, "", release.Spec.MigraineImage, inputs.sourceIdentity, false, nil)
			if runErr != nil {
				return runInputs{}, res, true, runErr
			}
			return runInputs{}, ctrl.Result{}, true, fmt.Errorf("resolve deployId: %w", err)
		}
		log.Error(err, "Failed to resolve deployId")
		_ = r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			s.Phase = migrainev1.PhaseFailed
			setCondition(s, metav1.Condition{
				Type:               migrainev1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1.ReasonConfigMapNotFound,
				Message:            err.Error(),
				ObservedGeneration: release.Generation,
			})
		})
		return runInputs{}, ctrl.Result{}, true, fmt.Errorf("resolve deployId: %w", err)
	}
	inputs.deployId = deployId

	return inputs, ctrl.Result{}, false, nil
}

func (r *MigraineReleaseReconciler) reconcileRunningJob(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
	attempt *migrainev1.MigrationAttemptStatus,
	tag string,
	migrationsHash string,
	migrationTag string,
	deployId string,
	migraineImage string,
	sourceIdentity string,
	desiredResolved bool,
	sourceData map[string]string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// A release upgraded mid-flight has only legacy JobName/UID and no
	// recorded inputs. Never invent a snapshot from current desired state:
	// the running Job may have been launched for an older tag.
	legacyAttempt := release.Status.Attempt == nil

	var job batchv1.Job
	if err := r.Get(ctx, types.NamespacedName{
		Name:      attempt.JobName,
		Namespace: release.Namespace,
	}, &job); err != nil {
		if apierrors.IsNotFound(err) {
			if !desiredResolved {
				// Desired inputs are temporarily unresolvable; never start a
				// replacement Job from partial or empty values.
				log.Info("Job not found and desired inputs unresolved, waiting to re-create", "job", attempt.JobName)
				return ctrl.Result{RequeueAfter: requeueInterval}, nil
			}
			log.Info("Job not found, will re-create", "job", attempt.JobName)
			// deployId is only needed for fresh-deploy cases; a Running release whose Job
			// disappeared already locked in its Job name — just re-resolve. Never
			// re-create without the configured nonce if the ConfigMap read fails.
			deployId, err := resolveDeployID(ctx, r.Client, release)
			if err != nil {
				return ctrl.Result{RequeueAfter: requeueInterval}, fmt.Errorf("resolve deployId: %w", err)
			}
			return r.reconcileNewTag(ctx, release, tag, migrationsHash, migrationTag, deployId, sourceIdentity, sourceData)
		}

		return ctrl.Result{}, err
	}

	// Fail closed when a same-name Job carries a different UID: a third party
	// deleted and recreated the Job, so its outcome belongs to someone else.
	if attempt.JobUID != "" && job.UID != attempt.JobUID {
		msg := fmt.Sprintf(
			"Migration Job %s was replaced (expected UID %s, found %s); refusing to adopt or record its outcome",
			job.Name, attempt.JobUID, job.UID,
		)
		log.Error(nil, "Migration Job UID mismatch, refusing to adopt",
			"job", job.Name, "expectedUID", attempt.JobUID, "actualUID", job.UID)
		return r.refuseRunningJob(ctx, release, msg)
	}

	// A legacy Running Job that reached a terminal state has unknown inputs.
	// Do not attribute its outcome to current desired or last-success. When
	// desired is unchanged the deterministic Job name collides with this old
	// Job, so delete it before the next reconcile retries desired — and only
	// after proving both release ownership and UID so an active or foreign
	// Job is never deleted. If either cannot be proven, fail closed.
	if legacyAttempt && (isJobComplete(&job) || isJobFailed(&job)) {
		if attempt.JobUID == "" || job.UID != attempt.JobUID || !jobOwnedByRelease(&job, release) {
			msg := fmt.Sprintf(
				"Legacy migration Job %s finished with unknown inputs, but ownership or UID cannot be proven (expected UID %s, found %s); refusing to delete or adopt it",
				job.Name, attempt.JobUID, job.UID,
			)
			log.Error(nil, "Legacy migration Job ownership or UID unproven, refusing to delete",
				"job", job.Name, "expectedUID", attempt.JobUID, "actualUID", job.UID)
			return r.refuseRunningJob(ctx, release, msg)
		}

		result := resultSucceeded
		if isJobFailed(&job) {
			result = resultFailed
		}
		log.Info("Deleting verified terminal legacy Job before re-running current desired",
			"job", job.Name)
		if err := r.Delete(ctx, &job, client.Preconditions{UID: &job.UID}); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete terminal legacy Job %s: %w", job.Name, err)
		}
		recordMigrationFinished(release.Namespace, release.Name, result, &job)

		if err := r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			s.Phase = migrainev1.PhasePending
			setCondition(s, metav1.Condition{
				Type:   migrainev1.ConditionReady,
				Status: metav1.ConditionFalse,
				Reason: migrainev1.ReasonMigrationQueued,
				Message: "Legacy migration Job " + job.Name +
					" finished with unknown inputs; current desired state is queued",
				ObservedGeneration: release.Generation,
			})
		}); err != nil {
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	// Check if the Job completed successfully.
	if isJobComplete(&job) {
		// When desired resolution failed mid-run, record the old attempt's
		// outcome without guessing whether newer desired inputs are waiting;
		// the next reconcile with a restored ConfigMap either no-ops or starts
		// the newer desired state now that this Job is terminal.
		desiredChanged := desiredResolved && !attemptMatchesDesired(
			attempt, tag, migrationTag, migrationsHash, deployId, migraineImage, sourceIdentity,
		)
		log.Info("Migration Job succeeded", "job", job.Name, "tag", attempt.Tag)
		r.Recorder.Eventf(release, nil, "Normal", "MigrationApplied", "Reconcile",
			"Migration Job %s completed successfully for tag %s", job.Name, attempt.Tag)

		recordMigrationFinished(release.Namespace, release.Name, resultSucceeded, &job)
		nextPhase := migrainev1.PhaseApplied
		requeue := ctrl.Result{}
		condition := metav1.Condition{
			Type:               migrainev1.ConditionReady,
			Status:             metav1.ConditionTrue,
			Reason:             migrainev1.ReasonMigrationsApplied,
			Message:            "Migrations applied for tag " + attempt.Tag,
			ObservedGeneration: release.Generation,
		}
		// Record the completed attempt below, but never acknowledge an invalid
		// catalogue as ready, even for a single status update.
		if sourceErr := sourceimage.Validate(release.Spec.Source.Image); sourceErr != nil {
			nextPhase = migrainev1.PhaseFailed
			condition.Status = metav1.ConditionFalse
			condition.Reason = migrainev1.ReasonMigrationConfigError
			condition.Message = sourceErr.Error()
		} else if desiredChanged {
			nextPhase = migrainev1.PhasePending
			requeue = ctrl.Result{RequeueAfter: requeueInterval}
			condition.Status = metav1.ConditionFalse
			condition.Reason = migrainev1.ReasonMigrationQueued
			condition.Message = "Migration Job " + job.Name + " applied tag " + attempt.Tag +
				"; desired changes are queued"
		}
		return requeue, r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			s.Phase = nextPhase
			s.Attempt = attempt.DeepCopy()
			s.CurrentTag = attempt.Tag
			s.MigrationsHash = attempt.MigrationsHash
			s.CurrentMigrationTag = attempt.MigrationTag
			setCondition(s, condition)
		})
	}

	// Check if the Job failed.
	if isJobFailed(&job) {
		log.Info("Migration Job failed", "job", job.Name)
		r.Recorder.Eventf(release, nil, "Warning", "MigrationFailed", "Reconcile",
			"Migration Job %s failed", job.Name)

		recordMigrationFinished(release.Namespace, release.Name, resultFailed, &job)

		return ctrl.Result{}, r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
			// Keep last-success fields (CurrentTag, CurrentMigrationTag,
			// MigrationsHash) untouched: a failed run never became the applied
			// schema, and MigrationsHash selects the archive mounted on rollback.
			s.Phase = migrainev1.PhaseFailed
			s.Attempt = attempt.DeepCopy()
			setCondition(s, metav1.Condition{
				Type:               migrainev1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1.ReasonMigrationFailed,
				Message:            "Migration Job " + job.Name + " failed",
				ObservedGeneration: release.Generation,
			})
		})
	}

	// Job still running. Inspect pod state to refine the Ready-condition
	// Reason — distinguishes MigrationConfigError / ImagePullError /
	// SchedulingStalled / MigrationTimeout from the generic MigrationRunning
	// case so downstream alert rules can split severity (see migraine-operator
	// docs/plans/2026-05-16-v0.10.0-failed-recovery-design.md §"#7 Reason
	// enrichment").
	reason, message := r.classifyRunningJob(ctx, release, &job)
	recordMigrationRunning(release.Namespace, release.Name, &job)
	// A timer, not a retry: the Job watch already wakes us on completion, but
	// the running-long reason and the elapsed-seconds gauge are only refreshed
	// on a tick, and nothing else produces one while a migration runs.
	log.Info("Migration Job still running, requeueing", "job", job.Name, "reason", reason)
	if err := r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
		s.Phase = migrainev1.PhaseRunning
		if !legacyAttempt {
			s.Attempt = attempt.DeepCopy()
		}
		setCondition(s, metav1.Condition{
			Type:               migrainev1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: release.Generation,
		})
	}); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// refuseRunningJob fails closed when a same-name Job cannot be proven to be
// this release's run, either during AlreadyExists adoption or while observing
// a recorded attempt. It records the reason without recording the foreign Job
// or changing Phase, so the next reconcile neither adopts it nor auto-recovers.
func (r *MigraineReleaseReconciler) refuseRunningJob(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
	msg string,
) (ctrl.Result, error) {
	if err := r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
		setCondition(s, metav1.Condition{
			Type:               migrainev1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             migrainev1.ReasonMigrationJobReplaced,
			Message:            msg,
			ObservedGeneration: release.Generation,
		})
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, errors.New(msg)
}

// classifyRunningJob inspects pods backing the migration Job to
// distinguish more-specific failure modes than the generic
// "MigrationRunning". Falls back to MigrationRunning when no
// specific signal is detected (the early-pull window, normal
// in-flight migrations, etc.).
func (r *MigraineReleaseReconciler) classifyRunningJob(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
	job *batchv1.Job,
) (string, string) {
	if jobPastDeadline(job) {
		return migrainev1.ReasonMigrationTimeout,
			"Migration Job " + job.Name + " exceeded activeDeadlineSeconds"
	}

	pods := r.listJobPods(ctx, release.Namespace, job.Name)
	configMsg, configErr := podContainerConfigError(pods)
	switch {
	case configErr:
		msg := "Migration Job pod cannot start: container configuration error (missing or invalid Secret key reference). Check the DSN secretRef."
		if configMsg != "" {
			msg += " " + configMsg
		}
		return migrainev1.ReasonMigrationConfigError, msg
	case podImagePullStuck(pods):
		return migrainev1.ReasonImagePullError,
			"Migration Job pod cannot pull image. Verify the namespace's image-pull secret."
	case podSchedulingStalled(pods, schedulingStalledThreshold):
		return migrainev1.ReasonSchedulingStalled,
			"Migration Job pod cannot be scheduled (Pending without container statuses for >5min). Check cluster capacity / node affinity."
	case jobRunningLong(job, runningLongThreshold):
		// Ranked below the pod signals: an unschedulable pod that has been
		// Pending for an hour is unschedulable, not slow, and saying so is
		// more useful.
		return migrainev1.ReasonMigrationRunningLong,
			"Migration Job " + job.Name + " has been running for over " +
				runningLongThreshold.String() + ". Check the pod logs and the database for a " +
				"blocked transaction (pg_stat_activity, pg_locks)."
	default:
		return migrainev1.ReasonMigrationRunning,
			"Migration Job " + job.Name + " is running"
	}
}

// listJobPods finds Pods owned by the Job. Prefers the modern
// `batch.kubernetes.io/job-name` label (≥k8s 1.27); falls back to the
// legacy `job-name` label for older clusters.
//
// Returns an empty slice on transient API errors — Reason classification
// is best-effort, never blocks a reconcile.
func (r *MigraineReleaseReconciler) listJobPods(
	ctx context.Context,
	namespace, jobName string,
) []corev1.Pod {
	for _, labelKey := range []string{"batch.kubernetes.io/job-name", "job-name"} {
		var pods corev1.PodList
		err := r.List(ctx, &pods,
			client.InNamespace(namespace),
			client.MatchingLabels{labelKey: jobName})
		if err == nil && len(pods.Items) > 0 {
			return pods.Items
		}
	}
	return nil
}

func (r *MigraineReleaseReconciler) reconcileNewTag(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
	tag string,
	migrationsHash string,
	migrationTag string,
	deployId string,
	sourceIdentity string,
	sourceData map[string]string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	src := release.Spec.Source.ConfigMapRef
	if err := validateSourceArchiveData(src, sourceData); err != nil {
		return ctrl.Result{}, err
	}

	// Set the resolved tag so buildMigrationJob uses it.
	release.Spec.Tag = tag

	attempt := &migrainev1.MigrationAttemptStatus{
		Tag:            tag,
		MigrationTag:   migrationTag,
		MigrationsHash: migrationsHash,
		DeployID:       deployId,
		MigraineImage:  release.Spec.MigraineImage,
		SourceIdentity: sourceIdentity,
	}
	fingerprint := migrationRunFingerprint(*attempt)
	jobName := migrationJobName(release.Name, tag, migrationTag, migrationsHash, deployId, release.Spec.MigraineImage, sourceIdentity)

	// Persist the validated source bytes as an immutable per-attempt snapshot
	// before creating the Job, so the Pod never mounts the mutable source.
	if err := r.ensureSourceSnapshot(ctx, release, jobName, fingerprint, sourceData); err != nil {
		return ctrl.Result{}, err
	}

	// The archive to mount is the one that produced the schema in the database
	// right now, which is what status records — not the catalogue of this run.
	expectedJob := buildMigrationJob(release, migrationTag, jobName, release.Status.MigrationsHash)
	job := expectedJob.DeepCopy()
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[annotationRunFingerprint] = fingerprint

	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// A deterministic 10-hex-character name can collide or be squatted
			// by a third party. Adopt only a Job proven to belong to this
			// release AND to carry the exact full run fingerprint.
			if err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: release.Namespace}, job); err != nil {
				return ctrl.Result{}, fmt.Errorf("adopt existing job: %w", err)
			}
			if !jobOwnedByRelease(job, release) {
				msg := fmt.Sprintf(
					"Migration Job %s already exists with a different owner; refusing to adopt for release UID %s",
					jobName, release.UID,
				)
				return r.refuseRunningJob(ctx, release, msg)
			}
			if got := job.Annotations[annotationRunFingerprint]; got != fingerprint {
				msg := fmt.Sprintf(
					"Migration Job %s already exists with a different run fingerprint (expected %s, found %s); refusing to adopt",
					jobName, fingerprint, got,
				)
				return r.refuseRunningJob(ctx, release, msg)
			}
			if ok, field := jobExecutionSpecMatches(job, expectedJob); !ok {
				msg := fmt.Sprintf(
					"Migration Job %s already exists with an altered Job/Pod spec (%s); refusing to adopt",
					jobName, field,
				)
				return r.refuseRunningJob(ctx, release, msg)
			}
			if !job.DeletionTimestamp.IsZero() {
				// A terminal Job deleted before retrying desired can still be
				// terminating; never adopt a terminating Job as the new run.
				log.Info("Migration Job is still terminating, waiting to create fresh Job",
					"job", jobName)
				return ctrl.Result{RequeueAfter: requeueInterval}, nil
			}
			log.Info("Migration Job already exists, adopting", "job", jobName, "tag", tag)
		} else {
			return ctrl.Result{}, err
		}
	} else {
		log.Info("Created migration Job", "job", job.Name, "tag", tag)
		r.Recorder.Eventf(release, nil, "Normal", "MigrationStarted", "Reconcile",
			"Created migration Job %s for tag %s", job.Name, tag)
	}

	if src != nil {
		if err := r.pruneSourceSnapshots(ctx, release, sourceSnapshotConfigMapName(job.Name)); err != nil {
			log.Error(err, "Failed to prune superseded source snapshots")
		}
	}

	recordMigrationRunning(release.Namespace, release.Name, job)

	err := r.updateStatus(ctx, release, func(s *migrainev1.MigraineReleaseStatus) {
		s.Phase = migrainev1.PhaseRunning
		s.JobName = job.Name
		s.ObservedJobUID = job.UID
		s.Attempt = newAttempt(job, tag, migrationTag, migrationsHash, deployId, release.Spec.MigraineImage, sourceIdentity)
		setCondition(s, metav1.Condition{
			Type:               migrainev1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             migrainev1.ReasonMigrationRunning,
			Message:            "Migration Job " + job.Name + " is running",
			ObservedGeneration: release.Generation,
		})
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// readSourceConfigMap reads the migrations ConfigMap payload once for a run.
func (r *MigraineReleaseReconciler) readSourceConfigMap(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
) (map[string]string, error) {
	name := release.Spec.Source.ConfigMapRef.Name
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{
		Name:      name,
		Namespace: release.Namespace,
	}, &cm); err != nil {
		return nil, fmt.Errorf("migrations ConfigMap %q not found: %w", name, err)
	}

	return cm.Data, nil
}

// hashConfigMapData produces a deterministic hash of ConfigMap data.
func hashConfigMapData(data map[string]string) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%s=%s\n", k, data[k])
	}

	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

// validateSourceArchiveData rejects a malformed or unsafe ConfigMap catalogue
// before a migration Job can be created to extract it in a pod. It validates
// the exact bytes already read for this run rather than re-reading the source.
func validateSourceArchiveData(src *migrainev1.ConfigMapRef, sourceData map[string]string) error {
	if src == nil {
		return nil
	}
	if sourceData == nil {
		return fmt.Errorf("source ConfigMap %s payload was not read", src.Name)
	}
	data, ok := sourceData[migrationsTarKey]
	if !ok {
		return fmt.Errorf("source ConfigMap %s is missing %s", src.Name, migrationsTarKey)
	}
	if err := validateCatalogueArchive(data); err != nil {
		return fmt.Errorf("invalid catalogue archive in ConfigMap %s: %w", src.Name, err)
	}

	return nil
}

// recordedJobAlive checks whether the Job named in release.Status.JobName
// still exists and (when ObservedJobUID is recorded) has the same UID we
// last saw. Used by the Failed-phase recovery branch to detect Job
// deletion or name-collision replacement.
//
// Returns (true, nil) when the Job is alive and matches; (false, nil)
// when JobName is empty, the Job is NotFound, or UIDs differ; an error
// only for transient API failures (caller should requeue).
//
// Eventual consistency: the controller-runtime cache may briefly serve a
// stale Job that's already been deleted (or fail to surface a freshly-
// created one). We accept this — the worst-case outcome is delayed
// recovery by one reconcile cycle (10s), never a wrong recovery. The
// reverse stale-NotFound case is benign: fall through to reconcileNewTag,
// which catches the live Job via AlreadyExists, verifies ownership and
// fingerprint, and adopts it.
func (r *MigraineReleaseReconciler) recordedJobAlive(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
) (bool, error) {
	job, err := r.recordedJob(ctx, release)

	return job != nil, err
}

// recordedJob returns the Job named in Status (via status.attempt, falling
// back to legacy JobName/ObservedJobUID), or nil when it is gone. It is the
// shared definition of "gone" behind recordedJobAlive and the deletion hold:
// not found, or found under a different UID.
func (r *MigraineReleaseReconciler) recordedJob(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
) (*batchv1.Job, error) {
	attempt := observedAttempt(&release.Status)
	if attempt == nil || attempt.JobName == "" {
		return nil, nil
	}
	var job batchv1.Job
	err := r.Get(ctx, types.NamespacedName{
		Name:      attempt.JobName,
		Namespace: release.Namespace,
	}, &job)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// UID mismatch means a third party deleted+recreated the Job; treat
	// as gone. Only check when we recorded a UID (v0.10.0+); older
	// releases without ObservedJobUID get name-only matching.
	if attempt.JobUID != "" && job.UID != attempt.JobUID {
		return nil, nil
	}

	return &job, nil
}

// failedAttemptMatchesDesired reports whether the resolved desired inputs
// still equal the inputs of the failed run. Releases upgraded from a version
// without status.attempt fall back to the last recorded tag/hash pair.
func failedAttemptMatchesDesired(
	status *migrainev1.MigraineReleaseStatus,
	tag, migrationsHash, migrationTag, deployID, migraineImage, sourceIdentity string,
) bool {
	if status.Attempt != nil {
		return attemptMatchesDesired(status.Attempt, tag, migrationTag, migrationsHash, deployID, migraineImage, sourceIdentity)
	}
	return status.CurrentTag == tag &&
		(status.MigrationsHash == "" || status.MigrationsHash == migrationsHash) &&
		status.CurrentMigrationTag == migrationTag
}

func (r *MigraineReleaseReconciler) updateStatus(
	ctx context.Context,
	release *migrainev1.MigraineRelease,
	mutate func(*migrainev1.MigraineReleaseStatus),
) error {
	previousPhase := release.Status.Phase
	mutate(&release.Status)
	if release.Status.Phase != previousPhase || release.Status.LastTransitionTime == nil {
		now := metav1.Now()
		release.Status.LastTransitionTime = &now
	}

	if err := r.Status().Update(ctx, release); err != nil {
		return err
	}
	// Centralize the phase gauge with status persistence so early failures
	// (tag or migrationTag resolution) publish the same phase they report.
	recordPhase(release.Namespace, release.Name, release.Status.Phase)
	return nil
}

func isJobComplete(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			return true
		}
	}

	return false
}

func isJobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}

	return false
}

func setCondition(status *migrainev1.MigraineReleaseStatus, condition metav1.Condition) {
	now := metav1.Now()

	for i, existing := range status.Conditions {
		if existing.Type != condition.Type {
			continue
		}
		// Preserve LastTransitionTime when the observable condition state
		// (Status + Reason + Message) is unchanged. v0.10.0's per-reconcile
		// Running-branch status refresh would otherwise flip LastTransitionTime
		// every 10s, polluting the audit trail with non-transitions.
		if existing.Status == condition.Status &&
			existing.Reason == condition.Reason &&
			existing.Message == condition.Message {
			condition.LastTransitionTime = existing.LastTransitionTime
		} else {
			condition.LastTransitionTime = now
		}
		status.Conditions[i] = condition
		return
	}

	condition.LastTransitionTime = now
	status.Conditions = append(status.Conditions, condition)
}

// SetupWithManager sets up the controller with the Manager.
func (r *MigraineReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&migrainev1.MigraineRelease{}).
		Owns(&batchv1.Job{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.configMapToReleases)).
		Named("migrainerelease").
		Complete(r)
}

// configMapToReleases maps a ConfigMap change to MigraineReleases that reference it
// (via tagFrom.configMapKeyRef or source.configMapRef).
func (r *MigraineReleaseReconciler) configMapToReleases(ctx context.Context, obj client.Object) []ctrl.Request {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return nil
	}

	var releaseList migrainev1.MigraineReleaseList
	if err := r.List(ctx, &releaseList, client.InNamespace(cm.Namespace)); err != nil {
		return nil
	}

	var requests []ctrl.Request
	for _, rel := range releaseList.Items {
		match := false
		// Tag ConfigMap changed.
		if rel.Spec.TagFrom != nil && rel.Spec.TagFrom.ConfigMapKeyRef.Name == cm.Name {
			match = true
		}
		// Migration tag ConfigMap changed.
		if rel.Spec.MigrationTagFrom != nil && rel.Spec.MigrationTagFrom.ConfigMapKeyRef.Name == cm.Name {
			match = true
		}
		// Migrations ConfigMap changed.
		if rel.Spec.Source.ConfigMapRef != nil && rel.Spec.Source.ConfigMapRef.Name == cm.Name {
			match = true
		}
		// Per-deploy nonce ConfigMap changed.
		if rel.Spec.DeployIDFrom != nil && rel.Spec.DeployIDFrom.ConfigMapKeyRef.Name == cm.Name {
			match = true
		}
		if match {
			requests = append(requests, ctrl.Request{
				Name:      rel.Name,
				Namespace: rel.Namespace,
			})
		}
	}

	return requests
}

// recordArchiveOutcome puts the result of archiving on the release, so a
// failure is visible on the object rather than only in the controller's log.
func (r *MigraineReleaseReconciler) recordArchiveOutcome(
	ctx context.Context, release *migrainev1.MigraineRelease, archiveErr error,
) error {
	msg := ""
	if archiveErr != nil {
		msg = archiveErr.Error()
	}

	if release.Status.ArchiveError == msg {
		return nil
	}

	release.Status.ArchiveError = msg

	if err := r.Status().Update(ctx, release); err != nil {
		return fmt.Errorf("update archive status: %w", err)
	}

	return nil
}

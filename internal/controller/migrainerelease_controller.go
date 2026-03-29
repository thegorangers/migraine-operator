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
	"fmt"
	"sort"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

const requeueInterval = 10 * time.Second

// MigraineReleaseReconciler reconciles a MigraineRelease object
type MigraineReleaseReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=migraine.thegorangers.com,resources=migrainereleases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=migraine.thegorangers.com,resources=migrainereleases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=migraine.thegorangers.com,resources=migrainereleases/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile moves the cluster state toward the desired state defined by the MigraineRelease resource.
func (r *MigraineReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// 1. Fetch the MigraineRelease resource.
	var release migrainev1alpha1.MigraineRelease
	if err := r.Get(ctx, req.NamespacedName, &release); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("MigraineRelease not found, skipping")
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}

	// 2. Resolve the effective tag.
	tag, err := resolveTag(ctx, r.Client, &release)
	if err != nil {
		log.Error(err, "Failed to resolve tag")
		_ = r.updateStatus(ctx, &release, func(s *migrainev1alpha1.MigraineReleaseStatus) {
			s.Phase = migrainev1alpha1.PhaseFailed
			setCondition(s, metav1.Condition{
				Type:               migrainev1alpha1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1alpha1.ReasonConfigMapNotFound,
				Message:            err.Error(),
				ObservedGeneration: release.Generation,
			})
		})
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	// 3. Resolve the migration tag (for --tag flag).
	migrationTag, err := resolveMigrationTag(ctx, r.Client, &release)
	if err != nil {
		log.Info("Failed to resolve migration tag, proceeding without --tag", "error", err)
		migrationTag = ""
	}

	// Fail if migrationTagFrom is configured but tag is empty — prevents silent empty-tag revisions.
	if release.Spec.MigrationTagFrom != nil && migrationTag == "" {
		log.Error(nil, "migrationTagFrom configured but resolved tag is empty")
		_ = r.updateStatus(ctx, &release, func(s *migrainev1alpha1.MigraineReleaseStatus) {
			s.Phase = migrainev1alpha1.PhaseFailed
			setCondition(s, metav1.Condition{
				Type:               migrainev1alpha1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             "MigrationTagEmpty",
				Message:            "migrationTag is empty — ensure changelog.yml has version and CI sets migrationTag in ConfigMap",
				ObservedGeneration: release.Generation,
			})
		})
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	// 4. Compute migrations hash (for ConfigMap source).
	migrationsHash := ""
	if release.Spec.Source.ConfigMapRef != nil {
		hash, err := r.computeMigrationsHash(ctx, &release)
		if err != nil {
			log.Error(err, "Failed to compute migrations hash")
			return ctrl.Result{RequeueAfter: requeueInterval}, nil
		}
		migrationsHash = hash

		// Cross-validate: if migrations ConfigMap has a "version" key,
		// it must match migrationTag. Mismatch means ConfigMaps are being
		// updated and we should wait for the next reconcile.
		if migrationTag != "" {
			cmVersion, err := r.getMigrationsConfigMapVersion(ctx, &release)
			if err == nil && cmVersion != "" && cmVersion != migrationTag {
				log.Info("Waiting for ConfigMaps to be consistent",
					"migrationTag", migrationTag, "migrationsConfigMapVersion", cmVersion)
				return ctrl.Result{RequeueAfter: requeueInterval}, nil
			}
		}
	}

	// 5. No-op: tag, migrationTag, and migrations unchanged.
	if tag == release.Status.CurrentTag {
		migrationTagUnchanged := migrationTag == release.Status.CurrentMigrationTag
		hashUnchanged := migrationsHash == "" || migrationsHash == release.Status.MigrationsHash

		if release.Status.Phase == migrainev1alpha1.PhaseApplied && hashUnchanged && migrationTagUnchanged {
			log.Info("Tag matches current, nothing to do", "tag", tag)
			return ctrl.Result{}, nil
		}

		// Don't retry failed migrations for the same tag+hash+migrationTag — wait for a change.
		if release.Status.Phase == migrainev1alpha1.PhaseFailed && hashUnchanged && migrationTagUnchanged {
			log.Info("Last migration failed for this tag, waiting for change", "tag", tag)
			return ctrl.Result{}, nil
		}
	}

	// 6. Job running: check its status.
	if release.Status.Phase == migrainev1alpha1.PhaseRunning && release.Status.JobName != "" {
		return r.reconcileRunningJob(ctx, &release, tag, migrationsHash, migrationTag)
	}

	// 7. Tag changed or first run: create a new migration Job.
	return r.reconcileNewTag(ctx, &release, tag, migrationsHash, migrationTag)
}

func (r *MigraineReleaseReconciler) reconcileRunningJob(
	ctx context.Context,
	release *migrainev1alpha1.MigraineRelease,
	tag string,
	migrationsHash string,
	migrationTag string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var job batchv1.Job
	if err := r.Get(ctx, types.NamespacedName{
		Name:      release.Status.JobName,
		Namespace: release.Namespace,
	}, &job); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Job not found, will re-create", "job", release.Status.JobName)
			return r.reconcileNewTag(ctx, release, tag, migrationsHash, migrationTag)
		}

		return ctrl.Result{}, err
	}

	// Check if the Job completed successfully.
	if isJobComplete(&job) {
		log.Info("Migration Job succeeded", "job", job.Name, "tag", tag)
		r.Recorder.Eventf(release, nil, "Normal", "MigrationApplied", "Reconcile",
			"Migration Job %s completed successfully for tag %s", job.Name, tag)

		return ctrl.Result{}, r.updateStatus(ctx, release, func(s *migrainev1alpha1.MigraineReleaseStatus) {
			s.Phase = migrainev1alpha1.PhaseApplied
			s.CurrentTag = tag
			s.MigrationsHash = migrationsHash
			s.CurrentMigrationTag = migrationTag
			setCondition(s, metav1.Condition{
				Type:               migrainev1alpha1.ConditionReady,
				Status:             metav1.ConditionTrue,
				Reason:             migrainev1alpha1.ReasonMigrationsApplied,
				Message:            "Migrations applied for tag " + tag,
				ObservedGeneration: release.Generation,
			})
		})
	}

	// Check if the Job failed.
	if isJobFailed(&job) {
		log.Info("Migration Job failed", "job", job.Name)
		r.Recorder.Eventf(release, nil, "Warning", "MigrationFailed", "Reconcile",
			"Migration Job %s failed", job.Name)

		return ctrl.Result{}, r.updateStatus(ctx, release, func(s *migrainev1alpha1.MigraineReleaseStatus) {
			s.Phase = migrainev1alpha1.PhaseFailed
			s.CurrentTag = tag
			s.MigrationsHash = migrationsHash
			setCondition(s, metav1.Condition{
				Type:               migrainev1alpha1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrainev1alpha1.ReasonMigrationFailed,
				Message:            "Migration Job " + job.Name + " failed",
				ObservedGeneration: release.Generation,
			})
		})
	}

	// Job still running, requeue.
	log.Info("Migration Job still running, requeueing", "job", job.Name)

	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

func (r *MigraineReleaseReconciler) reconcileNewTag(
	ctx context.Context,
	release *migrainev1alpha1.MigraineRelease,
	tag string,
	migrationsHash string,
	migrationTag string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Set the resolved tag so buildMigrationJob uses it.
	release.Spec.Tag = tag

	job := buildMigrationJob(release, migrationTag)
	if err := r.Create(ctx, job); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Created migration Job", "job", job.Name, "tag", tag)
	r.Recorder.Eventf(release, nil, "Normal", "MigrationStarted", "Reconcile",
		"Created migration Job %s for tag %s", job.Name, tag)

	err := r.updateStatus(ctx, release, func(s *migrainev1alpha1.MigraineReleaseStatus) {
		s.Phase = migrainev1alpha1.PhaseRunning
		s.JobName = job.Name
		setCondition(s, metav1.Condition{
			Type:               migrainev1alpha1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             migrainev1alpha1.ReasonMigrationRunning,
			Message:            "Migration Job " + job.Name + " is running",
			ObservedGeneration: release.Generation,
		})
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// computeMigrationsHash returns a SHA-256 hash of the migrations ConfigMap data.
func (r *MigraineReleaseReconciler) computeMigrationsHash(
	ctx context.Context,
	release *migrainev1alpha1.MigraineRelease,
) (string, error) {
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{
		Name:      release.Spec.Source.ConfigMapRef.Name,
		Namespace: release.Namespace,
	}, &cm); err != nil {
		return "", fmt.Errorf("migrations ConfigMap %q not found: %w", release.Spec.Source.ConfigMapRef.Name, err)
	}

	return hashConfigMapData(cm.Data), nil
}

// getMigrationsConfigMapVersion reads the "version" key from the migrations ConfigMap.
// CI sets this key alongside migrations.tar.b64 to enable cross-validation.
func (r *MigraineReleaseReconciler) getMigrationsConfigMapVersion(
	ctx context.Context,
	release *migrainev1alpha1.MigraineRelease,
) (string, error) {
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{
		Name:      release.Spec.Source.ConfigMapRef.Name,
		Namespace: release.Namespace,
	}, &cm); err != nil {
		return "", err
	}

	return cm.Data["version"], nil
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
		fmt.Fprintf(h, "%s=%s\n", k, data[k])
	}

	return fmt.Sprintf("sha256:%x", h.Sum(nil))[:24]
}

func (r *MigraineReleaseReconciler) updateStatus(
	ctx context.Context,
	release *migrainev1alpha1.MigraineRelease,
	mutate func(*migrainev1alpha1.MigraineReleaseStatus),
) error {
	now := metav1.Now()
	release.Status.LastTransitionTime = &now
	mutate(&release.Status)

	return r.Status().Update(ctx, release)
}

func isJobComplete(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == "True" {
			return true
		}
	}

	return false
}

func isJobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == "True" {
			return true
		}
	}

	return false
}

func setCondition(status *migrainev1alpha1.MigraineReleaseStatus, condition metav1.Condition) {
	now := metav1.Now()
	condition.LastTransitionTime = now

	for i, existing := range status.Conditions {
		if existing.Type == condition.Type {
			status.Conditions[i] = condition
			return
		}
	}

	status.Conditions = append(status.Conditions, condition)
}

// SetupWithManager sets up the controller with the Manager.
func (r *MigraineReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&migrainev1alpha1.MigraineRelease{}).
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

	var releaseList migrainev1alpha1.MigraineReleaseList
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
		if match {
			requests = append(requests, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      rel.Name,
					Namespace: rel.Namespace,
				},
			})
		}
	}

	return requests
}


package controller

import (
	batchv1 "k8s.io/api/batch/v1"

	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// newAttempt snapshots the resolved inputs that named and built a migration
// Job. Once recorded on status.attempt it is immutable for that Job's run:
// terminal outcomes are attributed to these inputs even if spec or the
// referenced ConfigMaps change while the Job is running.
func newAttempt(
	job *batchv1.Job,
	tag, migrationTag, migrationsHash, deployID, migraineImage string,
) *migrainev1alpha1.MigrationAttemptStatus {
	return &migrainev1alpha1.MigrationAttemptStatus{
		Tag:            tag,
		MigrationTag:   migrationTag,
		MigrationsHash: migrationsHash,
		DeployID:       deployID,
		MigraineImage:  migraineImage,
		JobName:        job.Name,
		JobUID:         job.UID,
	}
}

// observedAttempt returns a copy of the active or last observed Job's input
// snapshot. Releases upgraded mid-flight have no status.attempt yet, so fall
// back to the legacy JobName/ObservedJobUID pair to keep observing, holding
// deletion for, and recovering the already-running Job.
func observedAttempt(status *migrainev1alpha1.MigraineReleaseStatus) *migrainev1alpha1.MigrationAttemptStatus {
	if status.Attempt != nil {
		return status.Attempt.DeepCopy()
	}
	if status.JobName == "" {
		return nil
	}
	return &migrainev1alpha1.MigrationAttemptStatus{
		JobName: status.JobName,
		JobUID:  status.ObservedJobUID,
	}
}

// attemptWithResolvedInputs backfills a legacy attempt (which recorded only
// JobName and UID) from the currently resolved inputs. Before status.attempt
// existed there was no separate snapshot, so the desired inputs observed on
// upgrade are the best available record of the legacy Job's run. Fields
// already present on the snapshot are preserved.
func attemptWithResolvedInputs(
	a *migrainev1alpha1.MigrationAttemptStatus,
	tag, migrationTag, migrationsHash, deployID, migraineImage string,
) *migrainev1alpha1.MigrationAttemptStatus {
	out := a.DeepCopy()
	if out.Tag == "" {
		out.Tag = tag
	}
	if out.MigrationTag == "" {
		out.MigrationTag = migrationTag
	}
	if out.MigrationsHash == "" {
		out.MigrationsHash = migrationsHash
	}
	if out.DeployID == "" {
		out.DeployID = deployID
	}
	if out.MigraineImage == "" {
		out.MigraineImage = migraineImage
	}
	return out
}

// attemptMatchesDesired reports whether the resolved desired inputs still
// equal the attempt's immutable inputs. Any difference means a newer desired
// migration is waiting for the active attempt to reach a terminal state.
func attemptMatchesDesired(
	a *migrainev1alpha1.MigrationAttemptStatus,
	tag, migrationTag, migrationsHash, deployID, migraineImage string,
) bool {
	return a.Tag == tag &&
		a.MigrationTag == migrationTag &&
		a.MigrationsHash == migrationsHash &&
		a.DeployID == deployID &&
		a.MigraineImage == migraineImage
}

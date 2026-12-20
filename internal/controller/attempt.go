package controller

import (
	batchv1 "k8s.io/api/batch/v1"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
)

// newAttempt snapshots the resolved inputs that named and built a migration
// Job. Once recorded on status.attempt it is immutable for that Job's run:
// terminal outcomes are attributed to these inputs even if spec or the
// referenced ConfigMaps change while the Job is running.
func newAttempt(
	job *batchv1.Job,
	tag, migrationTag, migrationsHash, deployID, migraineImage, sourceIdentity string,
) *migrainev1.MigrationAttemptStatus {
	return &migrainev1.MigrationAttemptStatus{
		Tag:            tag,
		MigrationTag:   migrationTag,
		MigrationsHash: migrationsHash,
		DeployID:       deployID,
		MigraineImage:  migraineImage,
		SourceIdentity: sourceIdentity,
		JobName:        job.Name,
		JobUID:         job.UID,
	}
}

// observedAttempt returns a copy of the active or last observed Job's input
// snapshot. Releases upgraded mid-flight have no status.attempt yet, so fall
// back to the legacy JobName/ObservedJobUID pair to keep observing, holding
// deletion for, and recovering the already-running Job. Input fields on that
// fallback are intentionally empty: its inputs are unknown and must never be
// guessed from current desired state.
func observedAttempt(status *migrainev1.MigraineReleaseStatus) *migrainev1.MigrationAttemptStatus {
	if status.Attempt != nil {
		return status.Attempt.DeepCopy()
	}
	if status.JobName == "" {
		return nil
	}
	return &migrainev1.MigrationAttemptStatus{
		JobName: status.JobName,
		JobUID:  status.ObservedJobUID,
	}
}

// attemptMatchesDesired reports whether the resolved desired inputs still
// equal the attempt's immutable inputs. Any difference means a newer desired
// migration is waiting for the active attempt to reach a terminal state.
func attemptMatchesDesired(
	a *migrainev1.MigrationAttemptStatus,
	tag, migrationTag, migrationsHash, deployID, migraineImage, sourceIdentity string,
) bool {
	return a.Tag == tag &&
		a.MigrationTag == migrationTag &&
		a.MigrationsHash == migrationsHash &&
		a.DeployID == deployID &&
		a.MigraineImage == migraineImage &&
		a.SourceIdentity == sourceIdentity
}

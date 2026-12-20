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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// MigraineReleasePhase describes the current phase of a MigraineRelease.
type MigraineReleasePhase string

const (
	PhasePending MigraineReleasePhase = "Pending"
	PhaseRunning MigraineReleasePhase = "Running"
	PhaseApplied MigraineReleasePhase = "Applied"
	PhaseFailed  MigraineReleasePhase = "Failed"
)

const (
	ConditionReady = "Ready"
)

const (
	ReasonMigrationsApplied    = "MigrationsApplied"
	ReasonMigrationRunning     = "MigrationRunning"
	ReasonMigrationFailed      = "MigrationFailed"
	ReasonPending              = "Pending"
	ReasonConfigMapNotFound    = "ConfigMapNotFound"
	ReasonImagePullError       = "ImagePullError"       // v0.10.0
	ReasonSchedulingStalled    = "SchedulingStalled"    // v0.10.0
	ReasonMigrationTimeout     = "MigrationTimeout"     // v0.10.0
	ReasonDeletionPending      = "DeletionPending"      // v1.6.0
	ReasonMigrationRunningLong = "MigrationRunningLong" // v1.6.0
	ReasonMigrationTagEmpty    = "MigrationTagEmpty"    // v1.6.0
	ReasonMigrationQueued      = "MigrationQueued"
	ReasonMigrationJobReplaced = "MigrationJobReplaced"
	ReasonMigrationConfigError = "MigrationConfigError"
)

// SourceSpec defines where to find migration files.
// Either image or configMapRef must be set (mutually exclusive).
type SourceSpec struct {
	// image is the container image that contains migration files.
	// Mutually exclusive with configMapRef.
	// +optional
	Image string `json:"image,omitempty"`
	// path is the directory inside the image where migration files are located.
	// Only used with image source.
	// +kubebuilder:default="/migrations"
	Path string `json:"path,omitempty"`
	// configMapRef references a ConfigMap containing migration files.
	// Keys are filenames, values are file contents.
	// Mutually exclusive with image.
	// +optional
	ConfigMapRef *ConfigMapRef `json:"configMapRef,omitempty"`
}

// ConfigMapRef is a reference to a ConfigMap.
type ConfigMapRef struct {
	// name is the name of the ConfigMap.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

// SecretKeyRef is a reference to a specific key in a Kubernetes Secret.
type SecretKeyRef struct {
	// name is the name of the Secret.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
	// key is the key within the Secret data.
	// +kubebuilder:validation:Required
	Key string `json:"key"`
}

// DSNSpec defines how to obtain the database connection string.
type DSNSpec struct {
	// secretRef is a reference to a Secret key containing the DSN.
	// +kubebuilder:validation:Required
	SecretRef SecretKeyRef `json:"secretRef"`
}

// ConfigMapKeyRef is a reference to a specific key in a ConfigMap.
type ConfigMapKeyRef struct {
	// name is the name of the ConfigMap.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
	// key is the key within the ConfigMap data.
	// +kubebuilder:validation:Required
	Key string `json:"key"`
}

// TagFrom defines an external source for the tag value.
type TagFrom struct {
	// configMapKeyRef reads the tag from a ConfigMap key.
	// +kubebuilder:validation:Required
	ConfigMapKeyRef ConfigMapKeyRef `json:"configMapKeyRef"`
}

// MigraineReleaseSpec defines the desired state of MigraineRelease.
type MigraineReleaseSpec struct {
	// tag is the deploy tag for this release (e.g. "v1.2.0").
	// Mutually exclusive with tagFrom.
	// +optional
	Tag string `json:"tag,omitempty"`
	// tagFrom reads the tag from an external source (e.g. ConfigMap).
	// Mutually exclusive with tag.
	// +optional
	TagFrom *TagFrom `json:"tagFrom,omitempty"`
	// migrationTagFrom reads the migration changelog tag from an external source (e.g. ConfigMap).
	// Used to pass --tag to migraine CLI for declarative forward/rollback.
	// +optional
	MigrationTagFrom *TagFrom `json:"migrationTagFrom,omitempty"`
	// deployIdFrom reads a per-deploy nonce from an external source (e.g. ConfigMap).
	// When set, the nonce is mixed into the migration Job name hash so that a retry of a prior
	// deploy produces a distinct Job name (preventing adoption of a stale completed Job during
	// rollback when tag/migrationTag/migrationsHash are identical to a baseline run).
	// Typical value: "${CI_PIPELINE_ID}-${CI_JOB_ID}" written by CI.
	// +optional
	DeployIDFrom *TagFrom `json:"deployIdFrom,omitempty"`
	// source defines where to find migration files.
	// +kubebuilder:validation:Required
	Source SourceSpec `json:"source"`
	// migraineImage is the migraine CLI image used to run migrations.
	// +kubebuilder:default="ghcr.io/thegorangers/migraine:alpine"
	MigraineImage string `json:"migraineImage,omitempty"`
	// dsn defines how to obtain the database connection string.
	// +kubebuilder:validation:Required
	DSN DSNSpec `json:"dsn"`
	// imagePullSecrets are names of Secrets for pulling container images.
	// +optional
	ImagePullSecrets []string `json:"imagePullSecrets,omitempty"`
	// historyLimit is how many migration catalogues are archived per release,
	// so a rollback can read the down migrations that exist only in the
	// version being rolled back from. The archive of the currently applied
	// catalogue is never evicted regardless of this number. 0 disables
	// archiving, leaving only the copies recorded at apply time.
	// +kubebuilder:validation:Minimum=0
	// +optional
	HistoryLimit *int32 `json:"historyLimit,omitempty"`

	// jobTTLSecondsAfterFinished controls how long the migration Job lingers
	// after it finishes (Complete or Failed). When set, it is written to the
	// created Job's spec.ttlSecondsAfterFinished so the k8s TTL controller
	// deletes the Job (and its pod) automatically. Defaults to 86400 (24h).
	// Set to a large value to keep history; set to 0 for immediate cleanup.
	// +optional
	// +kubebuilder:default=86400
	// +kubebuilder:validation:Minimum=0
	JobTTLSecondsAfterFinished *int32 `json:"jobTTLSecondsAfterFinished,omitempty"`

	// jobResources sets the resource requirements of the migration container.
	// Unset containers request nothing, which puts the pod in QoS class
	// BestEffort — first to be evicted under node pressure, and rejected
	// outright by a namespace whose ResourceQuota mandates requests. Either
	// outcome interrupts a migration.
	//
	// The default is requests only, no limits: requests buy the scheduling
	// protection, while a memory limit can only ever OOMKill a migration
	// partway through. Set limits here when a ResourceQuota requires them, or
	// when the migration's appetite is known.
	//
	// Applies to the migration container. The init containers that unpack
	// migrations keep their own small footprint.
	// +optional
	JobResources *corev1.ResourceRequirements `json:"jobResources,omitempty"`

	// jobActiveDeadlineSeconds bounds how long a migration may run before
	// Kubernetes terminates it, written to the Job's
	// spec.activeDeadlineSeconds.
	//
	// Unset by default and deliberately so: terminating a migration partway
	// through leaves the database wherever the interrupted transaction
	// stopped, so a deadline that is merely too short causes the damage it was
	// meant to prevent. Set it only for a migration whose duration you know.
	//
	// A migration running unusually long is reported regardless of this field
	// (Ready=False, reason MigrationRunningLong), which is the safe half of
	// the same protection: it makes a wedged migration visible without killing
	// anything.
	// +optional
	// +kubebuilder:validation:Minimum=1
	JobActiveDeadlineSeconds *int64 `json:"jobActiveDeadlineSeconds,omitempty"`

	// catalogueTTLSeconds bounds archived catalogues by age as well as by
	// count. historyLimit alone never trips for a release that stops being
	// deployed — no new archive arrives, so nothing is evicted and the old
	// ones stay indefinitely.
	//
	// Unset by default, and deliberately so: a default would silently discard
	// the down migrations of a service that simply deploys rarely, and the
	// first anyone would learn of it is a rollback with nothing to read.
	//
	// The archive matching the currently applied catalogue is never dropped,
	// whatever its age — it is the rollback path for the schema in the
	// database, not history.
	// +optional
	// +kubebuilder:validation:Minimum=1
	CatalogueTTLSeconds *int64 `json:"catalogueTTLSeconds,omitempty"`
}

// MigrationAttemptStatus is the immutable snapshot of the resolved inputs
// that produced a migration Job. A Job's terminal outcome is attributed to
// this snapshot, never to desired inputs changed while the Job was running.
type MigrationAttemptStatus struct {
	Tag            string `json:"tag,omitempty"`
	MigrationTag   string `json:"migrationTag,omitempty"`
	MigrationsHash string `json:"migrationsHash,omitempty"`
	DeployID       string `json:"deployId,omitempty"`
	MigraineImage  string `json:"migraineImage,omitempty"`
	// sourceIdentity is the resolved image source (image + path) for image-based catalogues.
	SourceIdentity string    `json:"sourceIdentity,omitempty"`
	JobName        string    `json:"jobName,omitempty"`
	JobUID         types.UID `json:"jobUID,omitempty"`
}

// MigraineReleaseStatus defines the observed state of MigraineRelease.
type MigraineReleaseStatus struct {
	// phase is the current phase of the release.
	// +kubebuilder:validation:Enum=Pending;Running;Applied;Failed
	Phase MigraineReleasePhase `json:"phase,omitempty"`
	// currentTag is the tag that was last successfully applied.
	CurrentTag string `json:"currentTag,omitempty"`
	// lastTransitionTime is the last time the phase transitioned.
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
	// conditions represent the current state of the MigraineRelease resource.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// jobName is the name of the currently running or last completed Job.
	JobName string `json:"jobName,omitempty"`
	// observedJobUID is the UID of the Job most recently observed by the
	// controller. Used to detect Job replacement (rare name-collision race
	// where a third party deletes + re-creates a Job with the same
	// deterministic name): if the live Job's UID differs from this value,
	// the controller treats the recorded Job as gone and re-creates.
	ObservedJobUID types.UID `json:"observedJobUID,omitempty"`
	// migrationsHash is the hash of migration files from the last successful run.
	// Used to skip no-op migrations when source is a ConfigMap.
	MigrationsHash string `json:"migrationsHash,omitempty"`
	// currentMigrationTag is the migration changelog tag from the last successful run.
	CurrentMigrationTag string `json:"currentMigrationTag,omitempty"`

	// attempt is the immutable input snapshot of the currently running or
	// most recently observed migration Job. JobName and ObservedJobUID mirror
	// the active attempt's JobName and JobUID for upgrade compatibility.
	// +optional
	Attempt *MigrationAttemptStatus `json:"attempt,omitempty"`

	// archiveError says why the migration catalogue could not be archived, and
	// is empty when it could. Archiving is not a precondition for migrating —
	// a failure here is logged and the release proceeds — which is how a
	// malformed archive name once failed on every release for days while every
	// release stayed green. A person looking at the object should be able to
	// see that the history a future rollback depends on is not being written.
	// +optional
	ArchiveError string `json:"archiveError,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tag",type=string,JSONPath=`.spec.tag`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.currentTag`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MigraineRelease is the Schema for the migrainereleases API.
type MigraineRelease struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of MigraineRelease.
	// +required
	Spec MigraineReleaseSpec `json:"spec"`

	// status defines the observed state of MigraineRelease.
	// +optional
	Status MigraineReleaseStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MigraineReleaseList contains a list of MigraineRelease.
type MigraineReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MigraineRelease `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &MigraineRelease{}, &MigraineReleaseList{})
}

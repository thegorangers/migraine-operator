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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	ReasonMigrationsApplied = "MigrationsApplied"
	ReasonMigrationRunning  = "MigrationRunning"
	ReasonMigrationFailed   = "MigrationFailed"
	ReasonPending           = "Pending"
)

// SourceSpec defines where to find migration files.
type SourceSpec struct {
	// image is the container image that contains migration files.
	// +kubebuilder:validation:Required
	Image string `json:"image"`
	// path is the directory inside the image where migration files are located.
	// +kubebuilder:default="/migrations"
	Path string `json:"path,omitempty"`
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

// MigraineReleaseSpec defines the desired state of MigraineRelease.
type MigraineReleaseSpec struct {
	// tag is the deploy tag for this release (e.g. "v1.2.0").
	// This is the single field GitOps tools update per release.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Tag string `json:"tag"`
	// source defines where to find migration files.
	// +kubebuilder:validation:Required
	Source SourceSpec `json:"source"`
	// migraineImage is the migraine CLI image used to run migrations.
	// +kubebuilder:default="ghcr.io/thegorangers/migraine:alpine"
	MigraineImage string `json:"migraineImage,omitempty"`
	// dsn defines how to obtain the database connection string.
	// +kubebuilder:validation:Required
	DSN DSNSpec `json:"dsn"`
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
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tag",type=string,JSONPath=`.spec.tag`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.currentTag`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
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
	SchemeBuilder.Register(&MigraineRelease{}, &MigraineReleaseList{})
}

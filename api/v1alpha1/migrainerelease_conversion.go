/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	v1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
)

// ConvertTo converts a v1alpha1 MigraineRelease to the v1beta1 hub version.
// At v1.0 the schemas are structurally identical, so this is a deep copy.
// When v1beta1 grows fields v1alpha1 doesn't have, set defaults here.
func (src *MigraineRelease) ConvertTo(dstRaw conversion.Hub) error {
	dst := dstRaw.(*v1beta1.MigraineRelease)
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.Spec = convertSpecToV1Beta1(src.Spec)
	dst.Status = convertStatusToV1Beta1(src.Status)
	return nil
}

// ConvertFrom converts from the v1beta1 hub version to v1alpha1.
// If v1beta1 grows fields v1alpha1 cannot represent, decide here whether to
// drop them (lossy down-conversion) or surface a conversion error.
func (dst *MigraineRelease) ConvertFrom(srcRaw conversion.Hub) error {
	src := srcRaw.(*v1beta1.MigraineRelease)
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.Spec = convertSpecFromV1Beta1(src.Spec)
	dst.Status = convertStatusFromV1Beta1(src.Status)
	return nil
}

func convertSpecToV1Beta1(src MigraineReleaseSpec) v1beta1.MigraineReleaseSpec {
	return v1beta1.MigraineReleaseSpec{
		Tag:                        src.Tag,
		TagFrom:                    convertTagFromToV1Beta1(src.TagFrom),
		MigrationTagFrom:           convertTagFromToV1Beta1(src.MigrationTagFrom),
		DeployIDFrom:               convertTagFromToV1Beta1(src.DeployIDFrom),
		Source:                     convertSourceToV1Beta1(src.Source),
		MigraineImage:              src.MigraineImage,
		DSN:                        v1beta1.DSNSpec{SecretRef: v1beta1.SecretKeyRef(src.DSN.SecretRef)},
		ImagePullSecrets:           copyStrings(src.ImagePullSecrets),
		HistoryLimit:               copyInt32Ptr(src.HistoryLimit),
		JobTTLSecondsAfterFinished: copyInt32Ptr(src.JobTTLSecondsAfterFinished),
		JobResources:               src.JobResources.DeepCopy(),
		JobActiveDeadlineSeconds:   copyInt64Ptr(src.JobActiveDeadlineSeconds),
		CatalogueTTLSeconds:        copyInt64Ptr(src.CatalogueTTLSeconds),
	}
}

func convertSpecFromV1Beta1(src v1beta1.MigraineReleaseSpec) MigraineReleaseSpec {
	return MigraineReleaseSpec{
		Tag:                        src.Tag,
		TagFrom:                    convertTagFromFromV1Beta1(src.TagFrom),
		MigrationTagFrom:           convertTagFromFromV1Beta1(src.MigrationTagFrom),
		DeployIDFrom:               convertTagFromFromV1Beta1(src.DeployIDFrom),
		Source:                     convertSourceFromV1Beta1(src.Source),
		MigraineImage:              src.MigraineImage,
		DSN:                        DSNSpec{SecretRef: SecretKeyRef(src.DSN.SecretRef)},
		ImagePullSecrets:           copyStrings(src.ImagePullSecrets),
		HistoryLimit:               copyInt32Ptr(src.HistoryLimit),
		JobTTLSecondsAfterFinished: copyInt32Ptr(src.JobTTLSecondsAfterFinished),
		JobResources:               src.JobResources.DeepCopy(),
		JobActiveDeadlineSeconds:   copyInt64Ptr(src.JobActiveDeadlineSeconds),
		CatalogueTTLSeconds:        copyInt64Ptr(src.CatalogueTTLSeconds),
	}
}

func convertStatusToV1Beta1(src MigraineReleaseStatus) v1beta1.MigraineReleaseStatus {
	return v1beta1.MigraineReleaseStatus{
		Phase:               v1beta1.MigraineReleasePhase(src.Phase),
		CurrentTag:          src.CurrentTag,
		LastTransitionTime:  src.LastTransitionTime.DeepCopy(),
		Conditions:          copyConditions(src.Conditions),
		JobName:             src.JobName,
		ObservedJobUID:      src.ObservedJobUID,
		MigrationsHash:      src.MigrationsHash,
		CurrentMigrationTag: src.CurrentMigrationTag,
		Attempt:             convertAttemptToV1Beta1(src.Attempt),
		ArchiveError:        src.ArchiveError,
	}
}

func convertStatusFromV1Beta1(src v1beta1.MigraineReleaseStatus) MigraineReleaseStatus {
	return MigraineReleaseStatus{
		Phase:               MigraineReleasePhase(src.Phase),
		CurrentTag:          src.CurrentTag,
		LastTransitionTime:  src.LastTransitionTime.DeepCopy(),
		Conditions:          copyConditions(src.Conditions),
		JobName:             src.JobName,
		ObservedJobUID:      src.ObservedJobUID,
		MigrationsHash:      src.MigrationsHash,
		CurrentMigrationTag: src.CurrentMigrationTag,
		Attempt:             convertAttemptFromV1Beta1(src.Attempt),
		ArchiveError:        src.ArchiveError,
	}
}

func convertAttemptToV1Beta1(src *MigrationAttemptStatus) *v1beta1.MigrationAttemptStatus {
	if src == nil {
		return nil
	}
	return &v1beta1.MigrationAttemptStatus{
		Tag:            src.Tag,
		MigrationTag:   src.MigrationTag,
		MigrationsHash: src.MigrationsHash,
		DeployID:       src.DeployID,
		MigraineImage:  src.MigraineImage,
		JobName:        src.JobName,
		JobUID:         src.JobUID,
	}
}

func convertAttemptFromV1Beta1(src *v1beta1.MigrationAttemptStatus) *MigrationAttemptStatus {
	if src == nil {
		return nil
	}
	return &MigrationAttemptStatus{
		Tag:            src.Tag,
		MigrationTag:   src.MigrationTag,
		MigrationsHash: src.MigrationsHash,
		DeployID:       src.DeployID,
		MigraineImage:  src.MigraineImage,
		JobName:        src.JobName,
		JobUID:         src.JobUID,
	}
}

func convertTagFromToV1Beta1(src *TagFrom) *v1beta1.TagFrom {
	if src == nil {
		return nil
	}
	return &v1beta1.TagFrom{
		ConfigMapKeyRef: v1beta1.ConfigMapKeyRef(src.ConfigMapKeyRef),
	}
}

func convertTagFromFromV1Beta1(src *v1beta1.TagFrom) *TagFrom {
	if src == nil {
		return nil
	}
	return &TagFrom{
		ConfigMapKeyRef: ConfigMapKeyRef(src.ConfigMapKeyRef),
	}
}

func convertSourceToV1Beta1(src SourceSpec) v1beta1.SourceSpec {
	dst := v1beta1.SourceSpec{
		Image: src.Image,
		Path:  src.Path,
	}
	if src.ConfigMapRef != nil {
		dst.ConfigMapRef = &v1beta1.ConfigMapRef{Name: src.ConfigMapRef.Name}
	}
	return dst
}

func convertSourceFromV1Beta1(src v1beta1.SourceSpec) SourceSpec {
	dst := SourceSpec{
		Image: src.Image,
		Path:  src.Path,
	}
	if src.ConfigMapRef != nil {
		dst.ConfigMapRef = &ConfigMapRef{Name: src.ConfigMapRef.Name}
	}
	return dst
}

// copyStrings returns a fresh slice with the same elements. Conversion must
// not alias slices between versions: the API server (or admission chain) may
// mutate one side after conversion, and aliasing would silently mutate the
// other.
func copyStrings(src []string) []string {
	if src == nil {
		return nil
	}
	return append([]string(nil), src...)
}

// copyInt32Ptr returns a fresh pointer so conversion does not alias the
// underlying value between versions.
func copyInt32Ptr(src *int32) *int32 {
	if src == nil {
		return nil
	}
	dst := *src
	return &dst
}

// copyInt64Ptr returns a fresh pointer so conversion does not alias the
// underlying value between versions.
func copyInt64Ptr(src *int64) *int64 {
	if src == nil {
		return nil
	}
	dst := *src
	return &dst
}

// copyConditions deep-copies a Conditions slice. Same rationale as
// copyStrings — Condition values themselves are flat structs (no pointer
// fields needing further deep-copy at the time of writing).
func copyConditions(src []metav1.Condition) []metav1.Condition {
	if src == nil {
		return nil
	}
	return append([]metav1.Condition(nil), src...)
}

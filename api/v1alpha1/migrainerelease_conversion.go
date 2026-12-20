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

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
)

// ConvertTo converts a v1alpha1 MigraineRelease to the v1 hub version.
// Both schemas are structurally identical, so every field round-trips.
func (src *MigraineRelease) ConvertTo(dstRaw conversion.Hub) error {
	dst := dstRaw.(*migrainev1.MigraineRelease)
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.Spec = convertSpecToV1(src.Spec)
	dst.Status = convertStatusToV1(src.Status)
	return nil
}

// ConvertFrom converts from the v1 hub version to v1alpha1.
func (dst *MigraineRelease) ConvertFrom(srcRaw conversion.Hub) error {
	src := srcRaw.(*migrainev1.MigraineRelease)
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.Spec = convertSpecFromV1(src.Spec)
	dst.Status = convertStatusFromV1(src.Status)
	return nil
}

func convertSpecToV1(src MigraineReleaseSpec) migrainev1.MigraineReleaseSpec {
	return migrainev1.MigraineReleaseSpec{
		Tag:                        src.Tag,
		TagFrom:                    convertTagFromToV1(src.TagFrom),
		MigrationTagFrom:           convertTagFromToV1(src.MigrationTagFrom),
		DeployIDFrom:               convertTagFromToV1(src.DeployIDFrom),
		Source:                     convertSourceToV1(src.Source),
		MigraineImage:              src.MigraineImage,
		DSN:                        migrainev1.DSNSpec{SecretRef: migrainev1.SecretKeyRef(src.DSN.SecretRef)},
		ImagePullSecrets:           copyStrings(src.ImagePullSecrets),
		HistoryLimit:               copyInt32Ptr(src.HistoryLimit),
		JobTTLSecondsAfterFinished: copyInt32Ptr(src.JobTTLSecondsAfterFinished),
		JobResources:               src.JobResources.DeepCopy(),
		JobActiveDeadlineSeconds:   copyInt64Ptr(src.JobActiveDeadlineSeconds),
		CatalogueTTLSeconds:        copyInt64Ptr(src.CatalogueTTLSeconds),
	}
}

func convertSpecFromV1(src migrainev1.MigraineReleaseSpec) MigraineReleaseSpec {
	return MigraineReleaseSpec{
		Tag:                        src.Tag,
		TagFrom:                    convertTagFromFromV1(src.TagFrom),
		MigrationTagFrom:           convertTagFromFromV1(src.MigrationTagFrom),
		DeployIDFrom:               convertTagFromFromV1(src.DeployIDFrom),
		Source:                     convertSourceFromV1(src.Source),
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

func convertStatusToV1(src MigraineReleaseStatus) migrainev1.MigraineReleaseStatus {
	return migrainev1.MigraineReleaseStatus{
		Phase:               migrainev1.MigraineReleasePhase(src.Phase),
		CurrentTag:          src.CurrentTag,
		LastTransitionTime:  src.LastTransitionTime.DeepCopy(),
		Conditions:          copyConditions(src.Conditions),
		JobName:             src.JobName,
		ObservedJobUID:      src.ObservedJobUID,
		MigrationsHash:      src.MigrationsHash,
		CurrentMigrationTag: src.CurrentMigrationTag,
		Attempt:             convertAttemptToV1(src.Attempt),
		ArchiveError:        src.ArchiveError,
	}
}

func convertStatusFromV1(src migrainev1.MigraineReleaseStatus) MigraineReleaseStatus {
	return MigraineReleaseStatus{
		Phase:               MigraineReleasePhase(src.Phase),
		CurrentTag:          src.CurrentTag,
		LastTransitionTime:  src.LastTransitionTime.DeepCopy(),
		Conditions:          copyConditions(src.Conditions),
		JobName:             src.JobName,
		ObservedJobUID:      src.ObservedJobUID,
		MigrationsHash:      src.MigrationsHash,
		CurrentMigrationTag: src.CurrentMigrationTag,
		Attempt:             convertAttemptFromV1(src.Attempt),
		ArchiveError:        src.ArchiveError,
	}
}

func convertAttemptToV1(src *MigrationAttemptStatus) *migrainev1.MigrationAttemptStatus {
	if src == nil {
		return nil
	}
	return &migrainev1.MigrationAttemptStatus{
		Tag:            src.Tag,
		MigrationTag:   src.MigrationTag,
		MigrationsHash: src.MigrationsHash,
		DeployID:       src.DeployID,
		MigraineImage:  src.MigraineImage,
		SourceIdentity: src.SourceIdentity,
		JobName:        src.JobName,
		JobUID:         src.JobUID,
	}
}

func convertAttemptFromV1(src *migrainev1.MigrationAttemptStatus) *MigrationAttemptStatus {
	if src == nil {
		return nil
	}
	return &MigrationAttemptStatus{
		Tag:            src.Tag,
		MigrationTag:   src.MigrationTag,
		MigrationsHash: src.MigrationsHash,
		DeployID:       src.DeployID,
		MigraineImage:  src.MigraineImage,
		SourceIdentity: src.SourceIdentity,
		JobName:        src.JobName,
		JobUID:         src.JobUID,
	}
}

func convertTagFromToV1(src *TagFrom) *migrainev1.TagFrom {
	if src == nil {
		return nil
	}
	return &migrainev1.TagFrom{
		ConfigMapKeyRef: migrainev1.ConfigMapKeyRef(src.ConfigMapKeyRef),
	}
}

func convertTagFromFromV1(src *migrainev1.TagFrom) *TagFrom {
	if src == nil {
		return nil
	}
	return &TagFrom{
		ConfigMapKeyRef: ConfigMapKeyRef(src.ConfigMapKeyRef),
	}
}

func convertSourceToV1(src SourceSpec) migrainev1.SourceSpec {
	dst := migrainev1.SourceSpec{
		Image: src.Image,
		Path:  src.Path,
	}
	if src.ConfigMapRef != nil {
		dst.ConfigMapRef = &migrainev1.ConfigMapRef{Name: src.ConfigMapRef.Name}
	}
	return dst
}

func convertSourceFromV1(src migrainev1.SourceSpec) SourceSpec {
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

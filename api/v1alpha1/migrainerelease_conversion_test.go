/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package v1alpha1_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	v1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// TestConvert_v1alpha1_To_V1_RoundTrip verifies that converting a
// v1alpha1 MigraineRelease to v1 (the conversion hub) and back yields an identical object.
// At v1.0 the schemas are structurally identical, so round-trip must be lossless.
func TestConvert_v1alpha1_To_V1_RoundTrip(t *testing.T) {
	ttl := int32(3600)
	src := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "x"},
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag: "v1.2.0",
			TagFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "cm", Key: "tag"},
			},
			MigrationTagFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "cm", Key: "migrationTag"},
			},
			DeployIDFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "cm", Key: "deployId"},
			},
			Source: v1alpha1.SourceSpec{
				Image: "registry.example/svc:v1.2.0",
				Path:  "/migrations",
				ConfigMapRef: &v1alpha1.ConfigMapRef{
					Name: "src-cm",
				},
			},
			MigraineImage:              "ghcr.io/thegorangers/migraine:alpine",
			DSN:                        v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
			ImagePullSecrets:           []string{"pull-secret"},
			JobTTLSecondsAfterFinished: &ttl,
		},
		Status: v1alpha1.MigraineReleaseStatus{
			Phase:               v1alpha1.PhaseApplied,
			CurrentTag:          "v1.2.0",
			JobName:             "test-migrate-abc",
			ObservedJobUID:      types.UID("uid-1"),
			MigrationsHash:      "sha256:abc",
			CurrentMigrationTag: "v0.0.5",
		},
	}

	dst := &v1.MigraineRelease{}
	require.NoError(t, src.ConvertTo(dst))

	back := &v1alpha1.MigraineRelease{}
	require.NoError(t, back.ConvertFrom(dst))

	assert.Equal(t, src.Spec, back.Spec, "spec must round-trip")
	assert.Equal(t, src.Status, back.Status, "status must round-trip")
	assert.Equal(t, src.ObjectMeta, back.ObjectMeta, "metadata must round-trip")
}

// TestConvert_v1alpha1_To_V1_SliceIndependence verifies that the
// converted v1 hub object does NOT alias slice fields with the v1alpha1
// source. Aliasing would silently mutate the source when the API server or
// admission chain mutates the converted object.
func TestConvert_v1alpha1_To_V1_SliceIndependence(t *testing.T) {
	src := &v1alpha1.MigraineRelease{
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag:              "v1",
			Source:           v1alpha1.SourceSpec{Image: "svc:v1"},
			DSN:              v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
			ImagePullSecrets: []string{"original-pull-secret"},
		},
		Status: v1alpha1.MigraineReleaseStatus{
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Original"},
			},
		},
	}

	dst := &v1.MigraineRelease{}
	require.NoError(t, src.ConvertTo(dst))

	// Mutate the converted object's slices.
	dst.Spec.ImagePullSecrets[0] = "mutated"
	dst.Status.Conditions[0].Reason = "Mutated"

	// Source must be unchanged.
	assert.Equal(t, "original-pull-secret", src.Spec.ImagePullSecrets[0],
		"ImagePullSecrets aliased between v1alpha1 and v1")
	assert.Equal(t, "Original", src.Status.Conditions[0].Reason,
		"Conditions aliased between v1alpha1 and v1")
}

// TestConvert_v1alpha1_To_V1_Minimal verifies conversion of a minimal
// MigraineRelease (only required fields) — guards against nil-pointer issues
// in optional-field copies.
func TestConvert_v1alpha1_To_V1_Minimal(t *testing.T) {
	src := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "min", Namespace: "default"},
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag:    "v1.0.0",
			Source: v1alpha1.SourceSpec{Image: "svc:v1"},
			DSN:    v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}

	dst := &v1.MigraineRelease{}
	require.NoError(t, src.ConvertTo(dst))

	back := &v1alpha1.MigraineRelease{}
	require.NoError(t, back.ConvertFrom(dst))

	assert.Equal(t, src.Spec, back.Spec)
	assert.Equal(t, src.Status, back.Status)
}

// TestMigraineReleaseConversionRoundTrip verifies lossless conversion in both
// directions for every spec and status field, including HistoryLimit (with an
// explicit 0 distinct from unset) and ArchiveError. It also checks that
// pointer and slice fields are deep-copied rather than aliased across versions.
func TestMigraineReleaseConversionRoundTrip(t *testing.T) {
	transition := metav1.NewTime(metav1.Now().Add(-30 * time.Minute))

	fullAlpha := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "full",
			Namespace:   "apps",
			UID:         types.UID("uid-full"),
			Labels:      map[string]string{"app": "svc"},
			Annotations: map[string]string{"deploy": "prod"},
			Finalizers:  []string{"migraine.example.com/finalizer"},
		},
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag: "v2.3.4",
			TagFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "release", Key: "tag"},
			},
			MigrationTagFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "release", Key: "migration"},
			},
			DeployIDFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "release", Key: "deploy-id"},
			},
			Source: v1alpha1.SourceSpec{
				Image:        "registry.example.com/svc:v2.3.4",
				Path:         "/db/migrations",
				ConfigMapRef: &v1alpha1.ConfigMapRef{Name: "migrations-cm"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:v1.6.0",
			DSN:           v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db-dsn", Key: "url"}},
			ImagePullSecrets: []string{
				"registry-cred-1",
				"registry-cred-2",
			},
			HistoryLimit:               new(int32(5)),
			JobTTLSecondsAfterFinished: new(int32(7200)),
			JobResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			JobActiveDeadlineSeconds: new(int64(600)),
			CatalogueTTLSeconds:      new(int64(86400)),
		},
		Status: v1alpha1.MigraineReleaseStatus{
			Phase:              v1alpha1.PhaseFailed,
			CurrentTag:         "v2.3.3",
			LastTransitionTime: &transition,
			Conditions: []metav1.Condition{
				{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonMigrationFailed, Message: "exit status 1"},
			},
			JobName:             "full-migrate-deadbeef",
			ObservedJobUID:      types.UID("job-uid-full"),
			MigrationsHash:      "sha256:0123456789abcdef",
			CurrentMigrationTag: "2026-12-17-001",
			Attempt: &v1alpha1.MigrationAttemptStatus{
				Tag:            "v2.3.3",
				MigrationTag:   "2026-12-17-001",
				MigrationsHash: "sha256:0123456789abcdef",
				DeployID:       "pipe-9-job-1",
				MigraineImage:  "ghcr.io/thegorangers/migraine:1.0.0",
				SourceIdentity: "image=registry.example.com/svc:v2.3.3|path=/migrations",
				JobName:        "full-migrate-deadbeef",
				JobUID:         types.UID("job-uid-full"),
			},
			ArchiveError: "archive ConfigMap name exceeds 63 characters",
		},
	}

	zeroAlpha := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "zero-limit", Namespace: "apps"},
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag:                        "v2.3.4",
			Source:                     v1alpha1.SourceSpec{ConfigMapRef: &v1alpha1.ConfigMapRef{Name: "sql"}},
			DSN:                        v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
			HistoryLimit:               new(int32(0)),
			JobTTLSecondsAfterFinished: new(int32(0)),
		},
		Status: v1alpha1.MigraineReleaseStatus{
			Phase:        v1alpha1.PhaseApplied,
			CurrentTag:   "v2.3.4",
			ArchiveError: "",
		},
	}

	emptyAlpha := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal"},
		Spec: v1alpha1.MigraineReleaseSpec{
			Source: v1alpha1.SourceSpec{Image: "svc:v1"},
			DSN:    v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}

	betaFromAlpha := func(src *v1alpha1.MigraineRelease) *v1.MigraineRelease {
		spec := v1.MigraineReleaseSpec{
			Tag:           src.Spec.Tag,
			MigraineImage: src.Spec.MigraineImage,
			DSN:           v1.DSNSpec{SecretRef: v1.SecretKeyRef(src.Spec.DSN.SecretRef)},
		}
		if src.Spec.HistoryLimit != nil {
			spec.HistoryLimit = new(*src.Spec.HistoryLimit)
		}
		if src.Spec.TagFrom != nil {
			spec.TagFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef(src.Spec.TagFrom.ConfigMapKeyRef)}
		}
		if src.Spec.MigrationTagFrom != nil {
			spec.MigrationTagFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef(src.Spec.MigrationTagFrom.ConfigMapKeyRef)}
		}
		if src.Spec.DeployIDFrom != nil {
			spec.DeployIDFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef(src.Spec.DeployIDFrom.ConfigMapKeyRef)}
		}
		spec.Source = v1.SourceSpec{
			Image: src.Spec.Source.Image,
			Path:  src.Spec.Source.Path,
		}
		if src.Spec.Source.ConfigMapRef != nil {
			spec.Source.ConfigMapRef = &v1.ConfigMapRef{Name: src.Spec.Source.ConfigMapRef.Name}
		}
		spec.ImagePullSecrets = append([]string(nil), src.Spec.ImagePullSecrets...)
		spec.JobTTLSecondsAfterFinished = src.Spec.JobTTLSecondsAfterFinished
		spec.JobResources = src.Spec.JobResources.DeepCopy()
		spec.JobActiveDeadlineSeconds = src.Spec.JobActiveDeadlineSeconds
		spec.CatalogueTTLSeconds = src.Spec.CatalogueTTLSeconds
		var attempt *v1.MigrationAttemptStatus
		if src.Status.Attempt != nil {
			a := src.Status.Attempt
			attempt = &v1.MigrationAttemptStatus{
				Tag:            a.Tag,
				MigrationTag:   a.MigrationTag,
				MigrationsHash: a.MigrationsHash,
				DeployID:       a.DeployID,
				MigraineImage:  a.MigraineImage,
				SourceIdentity: a.SourceIdentity,
				JobName:        a.JobName,
				JobUID:         a.JobUID,
			}
		}
		return &v1.MigraineRelease{
			ObjectMeta: src.ObjectMeta,
			Spec:       spec,
			Status: v1.MigraineReleaseStatus{
				Phase:               v1.MigraineReleasePhase(src.Status.Phase),
				CurrentTag:          src.Status.CurrentTag,
				LastTransitionTime:  src.Status.LastTransitionTime,
				Conditions:          append([]metav1.Condition(nil), src.Status.Conditions...),
				JobName:             src.Status.JobName,
				ObservedJobUID:      src.Status.ObservedJobUID,
				MigrationsHash:      src.Status.MigrationsHash,
				CurrentMigrationTag: src.Status.CurrentMigrationTag,
				Attempt:             attempt,
				ArchiveError:        src.Status.ArchiveError,
			},
		}
	}

	tests := []struct {
		name  string
		alpha *v1alpha1.MigraineRelease
		beta  *v1.MigraineRelease
	}{
		{name: "all fields populated", alpha: fullAlpha, beta: betaFromAlpha(fullAlpha)},
		{name: "explicit zero history limit", alpha: zeroAlpha, beta: betaFromAlpha(zeroAlpha)},
		{name: "minimal without optional fields", alpha: emptyAlpha, beta: betaFromAlpha(emptyAlpha)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wantAlpha := tc.alpha.DeepCopy()
			hub := &v1.MigraineRelease{}
			require.NoError(t, tc.alpha.ConvertTo(hub))
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Spec, hub.Spec), "v1 hub spec mismatch after ConvertTo")
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Status, hub.Status), "v1 hub status mismatch after ConvertTo")

			backToAlpha := &v1alpha1.MigraineRelease{}
			require.NoError(t, backToAlpha.ConvertFrom(hub))
			assert.True(t, equality.Semantic.DeepEqual(tc.alpha.ObjectMeta, backToAlpha.ObjectMeta), "ObjectMeta mismatch on alpha->beta->alpha")
			assert.True(t, equality.Semantic.DeepEqual(tc.alpha.Spec, backToAlpha.Spec), "spec mismatch on alpha->beta->alpha")
			assert.True(t, equality.Semantic.DeepEqual(tc.alpha.Status, backToAlpha.Status), "status mismatch on alpha->beta->alpha")

			wantBeta := tc.beta.DeepCopy()
			downToAlpha := &v1alpha1.MigraineRelease{}
			require.NoError(t, downToAlpha.ConvertFrom(tc.beta))
			backToBeta := &v1.MigraineRelease{}
			require.NoError(t, downToAlpha.ConvertTo(backToBeta))
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Spec, backToBeta.Spec), "spec mismatch on beta->alpha->beta")
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Status, backToBeta.Status), "status mismatch on beta->alpha->beta")

			assertIndependentPointersAndSlices(t, tc.alpha, hub)
			assert.True(t, equality.Semantic.DeepEqual(wantAlpha, tc.alpha), "mutating converted v1 hub leaked into v1alpha1 source")
			assertIndependentAlphaPointers(t, tc.beta, downToAlpha)
			assert.True(t, equality.Semantic.DeepEqual(wantBeta, tc.beta), "mutating converted v1alpha1 leaked into v1 hub source")
		})
	}
}

func assertIndependentPointersAndSlices(t *testing.T, src *v1alpha1.MigraineRelease, dst *v1.MigraineRelease) {
	t.Helper()

	if src.Labels != nil {
		orig := src.Labels["app"]
		dst.Labels["app"] = "mutated"
		assert.Equal(t, orig, src.Labels["app"], "ObjectMeta.Labels map aliased")
	}
	if src.Annotations != nil {
		orig := src.Annotations["deploy"]
		dst.Annotations["deploy"] = "mutated"
		assert.Equal(t, orig, src.Annotations["deploy"], "ObjectMeta.Annotations map aliased")
	}
	if src.Finalizers != nil {
		orig := src.Finalizers[0]
		dst.Finalizers[0] = "mutated-finalizer"
		assert.Equal(t, orig, src.Finalizers[0], "ObjectMeta.Finalizers slice aliased")
	}
	if src.Spec.HistoryLimit != nil {
		require.NotNil(t, dst.Spec.HistoryLimit)
		assert.NotSame(t, src.Spec.HistoryLimit, dst.Spec.HistoryLimit, "HistoryLimit pointer aliased")
		orig := *src.Spec.HistoryLimit
		*dst.Spec.HistoryLimit = 99
		assert.Equal(t, orig, *src.Spec.HistoryLimit, "HistoryLimit value aliased")
	}
	if src.Spec.JobTTLSecondsAfterFinished != nil {
		require.NotNil(t, dst.Spec.JobTTLSecondsAfterFinished)
		assert.NotSame(t, src.Spec.JobTTLSecondsAfterFinished, dst.Spec.JobTTLSecondsAfterFinished, "JobTTLSecondsAfterFinished pointer aliased")
		orig := *src.Spec.JobTTLSecondsAfterFinished
		*dst.Spec.JobTTLSecondsAfterFinished = 99
		assert.Equal(t, orig, *src.Spec.JobTTLSecondsAfterFinished, "JobTTLSecondsAfterFinished value aliased")
	}
	if src.Spec.JobActiveDeadlineSeconds != nil {
		require.NotNil(t, dst.Spec.JobActiveDeadlineSeconds)
		assert.NotSame(t, src.Spec.JobActiveDeadlineSeconds, dst.Spec.JobActiveDeadlineSeconds, "JobActiveDeadlineSeconds pointer aliased")
		orig := *src.Spec.JobActiveDeadlineSeconds
		*dst.Spec.JobActiveDeadlineSeconds = 99
		assert.Equal(t, orig, *src.Spec.JobActiveDeadlineSeconds, "JobActiveDeadlineSeconds value aliased")
	}
	if src.Spec.CatalogueTTLSeconds != nil {
		require.NotNil(t, dst.Spec.CatalogueTTLSeconds)
		assert.NotSame(t, src.Spec.CatalogueTTLSeconds, dst.Spec.CatalogueTTLSeconds, "CatalogueTTLSeconds pointer aliased")
		orig := *src.Spec.CatalogueTTLSeconds
		*dst.Spec.CatalogueTTLSeconds = 99
		assert.Equal(t, orig, *src.Spec.CatalogueTTLSeconds, "CatalogueTTLSeconds value aliased")
	}
	if src.Spec.TagFrom != nil {
		assert.NotSame(t, src.Spec.TagFrom, dst.Spec.TagFrom, "TagFrom pointer aliased")
		orig := src.Spec.TagFrom.ConfigMapKeyRef.Key
		dst.Spec.TagFrom.ConfigMapKeyRef.Key = "mutated"
		assert.Equal(t, orig, src.Spec.TagFrom.ConfigMapKeyRef.Key, "TagFrom value aliased")
	}
	if src.Spec.MigrationTagFrom != nil {
		assert.NotSame(t, src.Spec.MigrationTagFrom, dst.Spec.MigrationTagFrom, "MigrationTagFrom pointer aliased")
		orig := src.Spec.MigrationTagFrom.ConfigMapKeyRef.Key
		dst.Spec.MigrationTagFrom.ConfigMapKeyRef.Key = "mutated"
		assert.Equal(t, orig, src.Spec.MigrationTagFrom.ConfigMapKeyRef.Key, "MigrationTagFrom value aliased")
	}
	if src.Spec.DeployIDFrom != nil {
		assert.NotSame(t, src.Spec.DeployIDFrom, dst.Spec.DeployIDFrom, "DeployIDFrom pointer aliased")
		orig := src.Spec.DeployIDFrom.ConfigMapKeyRef.Key
		dst.Spec.DeployIDFrom.ConfigMapKeyRef.Key = "mutated"
		assert.Equal(t, orig, src.Spec.DeployIDFrom.ConfigMapKeyRef.Key, "DeployIDFrom value aliased")
	}
	if src.Spec.Source.ConfigMapRef != nil {
		assert.NotSame(t, src.Spec.Source.ConfigMapRef, dst.Spec.Source.ConfigMapRef, "Source.ConfigMapRef pointer aliased")
		orig := src.Spec.Source.ConfigMapRef.Name
		dst.Spec.Source.ConfigMapRef.Name = "mutated"
		assert.Equal(t, orig, src.Spec.Source.ConfigMapRef.Name, "Source.ConfigMapRef value aliased")
	}
	if src.Spec.JobResources != nil {
		assert.NotSame(t, src.Spec.JobResources, dst.Spec.JobResources, "JobResources pointer aliased")
		orig := src.Spec.JobResources.Requests[corev1.ResourceMemory]
		dst.Spec.JobResources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
		assert.Equal(t, orig, src.Spec.JobResources.Requests[corev1.ResourceMemory],
			"JobResources.Requests map aliased")
	}
	if src.Spec.ImagePullSecrets != nil {
		orig := src.Spec.ImagePullSecrets[0]
		dst.Spec.ImagePullSecrets[0] = "mutated"
		assert.Equal(t, orig, src.Spec.ImagePullSecrets[0], "ImagePullSecrets slice aliased")
	}
	if src.Status.LastTransitionTime != nil {
		assert.NotSame(t, src.Status.LastTransitionTime, dst.Status.LastTransitionTime, "LastTransitionTime pointer aliased")
		orig := src.Status.LastTransitionTime.Time
		dst.Status.LastTransitionTime.Time = time.Time{}
		assert.Equal(t, orig, src.Status.LastTransitionTime.Time, "LastTransitionTime value aliased")
	}
	if src.Status.Conditions != nil {
		orig := src.Status.Conditions[0].Reason
		dst.Status.Conditions[0].Reason = "Mutated"
		assert.Equal(t, orig, src.Status.Conditions[0].Reason, "Conditions slice aliased")
	}
	if src.Status.Attempt != nil {
		require.NotNil(t, dst.Status.Attempt)
		assert.NotSame(t, src.Status.Attempt, dst.Status.Attempt, "Status.Attempt pointer aliased")
		orig := src.Status.Attempt.Tag
		dst.Status.Attempt.Tag = "mutated-tag"
		assert.Equal(t, orig, src.Status.Attempt.Tag, "Status.Attempt value aliased")
	}
}

func assertIndependentAlphaPointers(t *testing.T, src *v1.MigraineRelease, dst *v1alpha1.MigraineRelease) {
	t.Helper()

	if src.Labels != nil {
		orig := src.Labels["app"]
		dst.Labels["app"] = "mutated"
		assert.Equal(t, orig, src.Labels["app"], "ObjectMeta.Labels map aliased on ConvertFrom")
	}
	if src.Annotations != nil {
		orig := src.Annotations["deploy"]
		dst.Annotations["deploy"] = "mutated"
		assert.Equal(t, orig, src.Annotations["deploy"], "ObjectMeta.Annotations map aliased on ConvertFrom")
	}
	if src.Finalizers != nil {
		orig := src.Finalizers[0]
		dst.Finalizers[0] = "mutated-finalizer"
		assert.Equal(t, orig, src.Finalizers[0], "ObjectMeta.Finalizers slice aliased on ConvertFrom")
	}
	if src.Spec.HistoryLimit != nil {
		require.NotNil(t, dst.Spec.HistoryLimit)
		assert.NotSame(t, src.Spec.HistoryLimit, dst.Spec.HistoryLimit, "HistoryLimit pointer aliased on ConvertFrom")
		orig := *src.Spec.HistoryLimit
		*dst.Spec.HistoryLimit = 99
		assert.Equal(t, orig, *src.Spec.HistoryLimit, "HistoryLimit value aliased on ConvertFrom")
	}
	if src.Spec.JobTTLSecondsAfterFinished != nil {
		require.NotNil(t, dst.Spec.JobTTLSecondsAfterFinished)
		assert.NotSame(t, src.Spec.JobTTLSecondsAfterFinished, dst.Spec.JobTTLSecondsAfterFinished, "JobTTLSecondsAfterFinished pointer aliased on ConvertFrom")
		orig := *src.Spec.JobTTLSecondsAfterFinished
		*dst.Spec.JobTTLSecondsAfterFinished = 99
		assert.Equal(t, orig, *src.Spec.JobTTLSecondsAfterFinished, "JobTTLSecondsAfterFinished value aliased on ConvertFrom")
	}
	if src.Spec.JobActiveDeadlineSeconds != nil {
		require.NotNil(t, dst.Spec.JobActiveDeadlineSeconds)
		assert.NotSame(t, src.Spec.JobActiveDeadlineSeconds, dst.Spec.JobActiveDeadlineSeconds, "JobActiveDeadlineSeconds pointer aliased on ConvertFrom")
		orig := *src.Spec.JobActiveDeadlineSeconds
		*dst.Spec.JobActiveDeadlineSeconds = 99
		assert.Equal(t, orig, *src.Spec.JobActiveDeadlineSeconds, "JobActiveDeadlineSeconds value aliased on ConvertFrom")
	}
	if src.Spec.CatalogueTTLSeconds != nil {
		require.NotNil(t, dst.Spec.CatalogueTTLSeconds)
		assert.NotSame(t, src.Spec.CatalogueTTLSeconds, dst.Spec.CatalogueTTLSeconds, "CatalogueTTLSeconds pointer aliased on ConvertFrom")
		orig := *src.Spec.CatalogueTTLSeconds
		*dst.Spec.CatalogueTTLSeconds = 99
		assert.Equal(t, orig, *src.Spec.CatalogueTTLSeconds, "CatalogueTTLSeconds value aliased on ConvertFrom")
	}
	if src.Spec.TagFrom != nil {
		assert.NotSame(t, src.Spec.TagFrom, dst.Spec.TagFrom, "TagFrom pointer aliased on ConvertFrom")
		orig := src.Spec.TagFrom.ConfigMapKeyRef.Key
		dst.Spec.TagFrom.ConfigMapKeyRef.Key = "mutated"
		assert.Equal(t, orig, src.Spec.TagFrom.ConfigMapKeyRef.Key, "TagFrom value aliased on ConvertFrom")
	}
	if src.Spec.MigrationTagFrom != nil {
		assert.NotSame(t, src.Spec.MigrationTagFrom, dst.Spec.MigrationTagFrom, "MigrationTagFrom pointer aliased on ConvertFrom")
		orig := src.Spec.MigrationTagFrom.ConfigMapKeyRef.Key
		dst.Spec.MigrationTagFrom.ConfigMapKeyRef.Key = "mutated"
		assert.Equal(t, orig, src.Spec.MigrationTagFrom.ConfigMapKeyRef.Key, "MigrationTagFrom value aliased on ConvertFrom")
	}
	if src.Spec.DeployIDFrom != nil {
		assert.NotSame(t, src.Spec.DeployIDFrom, dst.Spec.DeployIDFrom, "DeployIDFrom pointer aliased on ConvertFrom")
		orig := src.Spec.DeployIDFrom.ConfigMapKeyRef.Key
		dst.Spec.DeployIDFrom.ConfigMapKeyRef.Key = "mutated"
		assert.Equal(t, orig, src.Spec.DeployIDFrom.ConfigMapKeyRef.Key, "DeployIDFrom value aliased on ConvertFrom")
	}
	if src.Spec.Source.ConfigMapRef != nil {
		assert.NotSame(t, src.Spec.Source.ConfigMapRef, dst.Spec.Source.ConfigMapRef, "Source.ConfigMapRef pointer aliased on ConvertFrom")
		orig := src.Spec.Source.ConfigMapRef.Name
		dst.Spec.Source.ConfigMapRef.Name = "mutated"
		assert.Equal(t, orig, src.Spec.Source.ConfigMapRef.Name, "Source.ConfigMapRef value aliased on ConvertFrom")
	}
	if src.Spec.JobResources != nil {
		assert.NotSame(t, src.Spec.JobResources, dst.Spec.JobResources, "JobResources pointer aliased on ConvertFrom")
		orig := src.Spec.JobResources.Requests[corev1.ResourceMemory]
		dst.Spec.JobResources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
		assert.Equal(t, orig, src.Spec.JobResources.Requests[corev1.ResourceMemory],
			"JobResources.Requests map aliased on ConvertFrom")
	}
	if src.Spec.ImagePullSecrets != nil {
		orig := src.Spec.ImagePullSecrets[0]
		dst.Spec.ImagePullSecrets[0] = "mutated-alpha"
		assert.Equal(t, orig, src.Spec.ImagePullSecrets[0], "ImagePullSecrets slice aliased on ConvertFrom")
	}
	if src.Status.LastTransitionTime != nil {
		assert.NotSame(t, src.Status.LastTransitionTime, dst.Status.LastTransitionTime, "LastTransitionTime pointer aliased on ConvertFrom")
		orig := src.Status.LastTransitionTime.Time
		dst.Status.LastTransitionTime.Time = time.Time{}
		assert.Equal(t, orig, src.Status.LastTransitionTime.Time, "LastTransitionTime value aliased on ConvertFrom")
	}
	if src.Status.Conditions != nil {
		orig := src.Status.Conditions[0].Reason
		dst.Status.Conditions[0].Reason = "Mutated"
		assert.Equal(t, orig, src.Status.Conditions[0].Reason, "Conditions slice aliased on ConvertFrom")
	}
	if src.Status.Attempt != nil {
		require.NotNil(t, dst.Status.Attempt)
		assert.NotSame(t, src.Status.Attempt, dst.Status.Attempt, "Status.Attempt pointer aliased on ConvertFrom")
		orig := src.Status.Attempt.Tag
		dst.Status.Attempt.Tag = "mutated-tag"
		assert.Equal(t, orig, src.Status.Attempt.Tag, "Status.Attempt value aliased on ConvertFrom")
	}
}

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
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	v1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
)

// TestConvert_v1alpha1_To_v1beta1_RoundTrip verifies that converting a
// v1alpha1 MigraineRelease to v1beta1 and back yields an identical object.
// At v1.0 the schemas are structurally identical, so round-trip must be lossless.
func TestConvert_v1alpha1_To_v1beta1_RoundTrip(t *testing.T) {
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

	dst := &v1beta1.MigraineRelease{}
	require.NoError(t, src.ConvertTo(dst))

	back := &v1alpha1.MigraineRelease{}
	require.NoError(t, back.ConvertFrom(dst))

	assert.Equal(t, src.Spec, back.Spec, "spec must round-trip")
	assert.Equal(t, src.Status, back.Status, "status must round-trip")
	assert.Equal(t, src.ObjectMeta, back.ObjectMeta, "metadata must round-trip")
}

// TestConvert_v1alpha1_To_v1beta1_SliceIndependence verifies that the
// converted v1beta1 object does NOT alias slice fields with the v1alpha1
// source. Aliasing would silently mutate the source when the API server or
// admission chain mutates the converted object.
func TestConvert_v1alpha1_To_v1beta1_SliceIndependence(t *testing.T) {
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

	dst := &v1beta1.MigraineRelease{}
	require.NoError(t, src.ConvertTo(dst))

	// Mutate the converted object's slices.
	dst.Spec.ImagePullSecrets[0] = "mutated"
	dst.Status.Conditions[0].Reason = "Mutated"

	// Source must be unchanged.
	assert.Equal(t, "original-pull-secret", src.Spec.ImagePullSecrets[0],
		"ImagePullSecrets aliased between v1alpha1 and v1beta1")
	assert.Equal(t, "Original", src.Status.Conditions[0].Reason,
		"Conditions aliased between v1alpha1 and v1beta1")
}

// TestConvert_v1alpha1_To_v1beta1_Minimal verifies conversion of a minimal
// MigraineRelease (only required fields) — guards against nil-pointer issues
// in optional-field copies.
func TestConvert_v1alpha1_To_v1beta1_Minimal(t *testing.T) {
	src := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "min", Namespace: "default"},
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag:    "v1.0.0",
			Source: v1alpha1.SourceSpec{Image: "svc:v1"},
			DSN:    v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}

	dst := &v1beta1.MigraineRelease{}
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
			Annotations: map[string]string{"deploy": "prod"},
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
			HistoryLimit:               ptr.To(int32(5)),
			JobTTLSecondsAfterFinished: ptr.To(int32(7200)),
			JobResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			JobActiveDeadlineSeconds: ptr.To(int64(600)),
			CatalogueTTLSeconds:      ptr.To(int64(86400)),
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
			ArchiveError:        "archive ConfigMap name exceeds 63 characters",
		},
	}

	zeroAlpha := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "zero-limit", Namespace: "apps"},
		Spec: v1alpha1.MigraineReleaseSpec{
			Tag:          "v2.3.4",
			Source:       v1alpha1.SourceSpec{ConfigMapRef: &v1alpha1.ConfigMapRef{Name: "sql"}},
			DSN:          v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
			HistoryLimit: ptr.To(int32(0)),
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

	betaFromAlpha := func(src *v1alpha1.MigraineRelease) *v1beta1.MigraineRelease {
		spec := v1beta1.MigraineReleaseSpec{
			Tag:           src.Spec.Tag,
			MigraineImage: src.Spec.MigraineImage,
			DSN:           v1beta1.DSNSpec{SecretRef: v1beta1.SecretKeyRef(src.Spec.DSN.SecretRef)},
		}
		if src.Spec.HistoryLimit != nil {
			spec.HistoryLimit = ptr.To(*src.Spec.HistoryLimit)
		}
		if src.Spec.TagFrom != nil {
			spec.TagFrom = &v1beta1.TagFrom{ConfigMapKeyRef: v1beta1.ConfigMapKeyRef(src.Spec.TagFrom.ConfigMapKeyRef)}
		}
		if src.Spec.MigrationTagFrom != nil {
			spec.MigrationTagFrom = &v1beta1.TagFrom{ConfigMapKeyRef: v1beta1.ConfigMapKeyRef(src.Spec.MigrationTagFrom.ConfigMapKeyRef)}
		}
		if src.Spec.DeployIDFrom != nil {
			spec.DeployIDFrom = &v1beta1.TagFrom{ConfigMapKeyRef: v1beta1.ConfigMapKeyRef(src.Spec.DeployIDFrom.ConfigMapKeyRef)}
		}
		spec.Source = v1beta1.SourceSpec{
			Image: src.Spec.Source.Image,
			Path:  src.Spec.Source.Path,
		}
		if src.Spec.Source.ConfigMapRef != nil {
			spec.Source.ConfigMapRef = &v1beta1.ConfigMapRef{Name: src.Spec.Source.ConfigMapRef.Name}
		}
		spec.ImagePullSecrets = append([]string(nil), src.Spec.ImagePullSecrets...)
		spec.JobTTLSecondsAfterFinished = src.Spec.JobTTLSecondsAfterFinished
		spec.JobResources = src.Spec.JobResources.DeepCopy()
		spec.JobActiveDeadlineSeconds = src.Spec.JobActiveDeadlineSeconds
		spec.CatalogueTTLSeconds = src.Spec.CatalogueTTLSeconds
		return &v1beta1.MigraineRelease{
			ObjectMeta: src.ObjectMeta,
			Spec:       spec,
			Status: v1beta1.MigraineReleaseStatus{
				Phase:               v1beta1.MigraineReleasePhase(src.Status.Phase),
				CurrentTag:          src.Status.CurrentTag,
				LastTransitionTime:  src.Status.LastTransitionTime,
				Conditions:          append([]metav1.Condition(nil), src.Status.Conditions...),
				JobName:             src.Status.JobName,
				ObservedJobUID:      src.Status.ObservedJobUID,
				MigrationsHash:      src.Status.MigrationsHash,
				CurrentMigrationTag: src.Status.CurrentMigrationTag,
				ArchiveError:        src.Status.ArchiveError,
			},
		}
	}

	tests := []struct {
		name  string
		alpha *v1alpha1.MigraineRelease
		beta  *v1beta1.MigraineRelease
	}{
		{name: "all fields populated", alpha: fullAlpha, beta: betaFromAlpha(fullAlpha)},
		{name: "explicit zero history limit", alpha: zeroAlpha, beta: betaFromAlpha(zeroAlpha)},
		{name: "minimal without optional fields", alpha: emptyAlpha, beta: betaFromAlpha(emptyAlpha)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hub := &v1beta1.MigraineRelease{}
			require.NoError(t, tc.alpha.ConvertTo(hub))
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Spec, hub.Spec), "v1beta1 spec mismatch after ConvertTo")
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Status, hub.Status), "v1beta1 status mismatch after ConvertTo")

			backToAlpha := &v1alpha1.MigraineRelease{}
			require.NoError(t, backToAlpha.ConvertFrom(hub))
			assert.True(t, equality.Semantic.DeepEqual(tc.alpha.ObjectMeta, backToAlpha.ObjectMeta), "ObjectMeta mismatch on alpha->beta->alpha")
			assert.True(t, equality.Semantic.DeepEqual(tc.alpha.Spec, backToAlpha.Spec), "spec mismatch on alpha->beta->alpha")
			assert.True(t, equality.Semantic.DeepEqual(tc.alpha.Status, backToAlpha.Status), "status mismatch on alpha->beta->alpha")

			downToAlpha := &v1alpha1.MigraineRelease{}
			require.NoError(t, downToAlpha.ConvertFrom(tc.beta))
			backToBeta := &v1beta1.MigraineRelease{}
			require.NoError(t, downToAlpha.ConvertTo(backToBeta))
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Spec, backToBeta.Spec), "spec mismatch on beta->alpha->beta")
			assert.True(t, equality.Semantic.DeepEqual(tc.beta.Status, backToBeta.Status), "status mismatch on beta->alpha->beta")

			assertIndependentPointersAndSlices(t, tc.alpha, hub)
			assertIndependentAlphaPointers(t, tc.beta, downToAlpha)
		})
	}
}

func assertIndependentPointersAndSlices(t *testing.T, src *v1alpha1.MigraineRelease, dst *v1beta1.MigraineRelease) {
	t.Helper()

	if src.Spec.HistoryLimit != nil {
		require.NotNil(t, dst.Spec.HistoryLimit)
		assert.NotSame(t, src.Spec.HistoryLimit, dst.Spec.HistoryLimit, "HistoryLimit pointer aliased")
	}
	if src.Spec.TagFrom != nil {
		assert.NotSame(t, src.Spec.TagFrom, dst.Spec.TagFrom, "TagFrom pointer aliased")
	}
	if src.Spec.MigrationTagFrom != nil {
		assert.NotSame(t, src.Spec.MigrationTagFrom, dst.Spec.MigrationTagFrom, "MigrationTagFrom pointer aliased")
	}
	if src.Spec.DeployIDFrom != nil {
		assert.NotSame(t, src.Spec.DeployIDFrom, dst.Spec.DeployIDFrom, "DeployIDFrom pointer aliased")
	}
	if src.Spec.Source.ConfigMapRef != nil {
		assert.NotSame(t, src.Spec.Source.ConfigMapRef, dst.Spec.Source.ConfigMapRef, "Source.ConfigMapRef pointer aliased")
	}
	if src.Spec.JobResources != nil {
		assert.NotSame(t, src.Spec.JobResources, dst.Spec.JobResources, "JobResources pointer aliased")
		src.Spec.JobResources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
		assert.Equal(t, resource.MustParse("128Mi"), dst.Spec.JobResources.Requests[corev1.ResourceMemory],
			"JobResources.Requests map aliased")
	}
	if src.Spec.ImagePullSecrets != nil {
		dst.Spec.ImagePullSecrets[0] = "mutated"
		assert.Equal(t, src.Spec.ImagePullSecrets[0], "registry-cred-1", "ImagePullSecrets slice aliased")
	}
	if src.Status.LastTransitionTime != nil {
		assert.NotSame(t, src.Status.LastTransitionTime, dst.Status.LastTransitionTime, "LastTransitionTime pointer aliased")
	}
	if src.Status.Conditions != nil {
		dst.Status.Conditions[0].Reason = "Mutated"
		assert.Equal(t, v1alpha1.ReasonMigrationFailed, src.Status.Conditions[0].Reason, "Conditions slice aliased")
	}
}

func assertIndependentAlphaPointers(t *testing.T, src *v1beta1.MigraineRelease, dst *v1alpha1.MigraineRelease) {
	t.Helper()

	if src.Spec.HistoryLimit != nil {
		require.NotNil(t, dst.Spec.HistoryLimit)
		assert.NotSame(t, src.Spec.HistoryLimit, dst.Spec.HistoryLimit, "HistoryLimit pointer aliased on ConvertFrom")
	}
	if src.Spec.ImagePullSecrets != nil {
		dst.Spec.ImagePullSecrets[0] = "mutated-alpha"
		assert.Equal(t, src.Spec.ImagePullSecrets[0], "registry-cred-1", "ImagePullSecrets slice aliased on ConvertFrom")
	}
}

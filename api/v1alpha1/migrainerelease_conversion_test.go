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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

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

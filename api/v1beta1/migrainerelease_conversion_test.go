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

package v1beta1_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
	v1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	v1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
)

// TestConvert_V1Beta1_V1_RoundTrip exercises every spec and status field of
// the v1beta1 spoke through the v1 hub, including explicit zero pointers,
// nil optional pointers, and the immutable MigrationAttemptStatus snapshot.
func TestConvert_V1Beta1_V1_RoundTrip(t *testing.T) {
	transition := metav1.NewTime(metav1.Now().Add(-15 * time.Minute))

	full := &v1beta1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "beta-full",
			Namespace:   "apps",
			UID:         types.UID("beta-uid-full"),
			Labels:      map[string]string{"app": "svc"},
			Annotations: map[string]string{"deploy": "prod"},
			Finalizers:  []string{"migraine.gorangers.dev/migration-protection"},
		},
		Spec: v1beta1.MigraineReleaseSpec{
			Tag: "v3.1.4",
			TagFrom: &v1beta1.TagFrom{
				ConfigMapKeyRef: v1beta1.ConfigMapKeyRef{Name: "release", Key: "tag"},
			},
			MigrationTagFrom: &v1beta1.TagFrom{
				ConfigMapKeyRef: v1beta1.ConfigMapKeyRef{Name: "release", Key: "migration"},
			},
			DeployIDFrom: &v1beta1.TagFrom{
				ConfigMapKeyRef: v1beta1.ConfigMapKeyRef{Name: "release", Key: "deploy-id"},
			},
			Source: v1beta1.SourceSpec{
				Image:        "registry.example.com/svc:v3.1.4",
				Path:         "/db/migrations",
				ConfigMapRef: &v1beta1.ConfigMapRef{Name: "migrations-cm"},
			},
			MigraineImage:              "ghcr.io/thegorangers/migraine:v1.6.0",
			DSN:                        v1beta1.DSNSpec{SecretRef: v1beta1.SecretKeyRef{Name: "db-dsn", Key: "url"}},
			ImagePullSecrets:           []string{"pull-1", "pull-2"},
			HistoryLimit:               new(int32(7)),
			JobTTLSecondsAfterFinished: new(int32(3600)),
			JobResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
			JobActiveDeadlineSeconds: new(int64(900)),
			CatalogueTTLSeconds:      new(int64(172800)),
		},
		Status: v1beta1.MigraineReleaseStatus{
			Phase:              v1beta1.PhaseRunning,
			CurrentTag:         "v3.1.3",
			LastTransitionTime: &transition,
			Conditions: []metav1.Condition{
				{
					Type:               v1beta1.ConditionReady,
					Status:             metav1.ConditionFalse,
					Reason:             v1beta1.ReasonMigrationRunning,
					Message:            "Migration Job beta-full-migrate is running",
					ObservedGeneration: 4,
				},
			},
			JobName:             "beta-full-migrate-cafebabe",
			ObservedJobUID:      types.UID("beta-job-uid"),
			MigrationsHash:      "sha256:feedface",
			CurrentMigrationTag: "2026-12-17-002",
			Attempt: &v1beta1.MigrationAttemptStatus{
				Tag:            "v3.1.4",
				MigrationTag:   "2026-12-17-002",
				MigrationsHash: "sha256:feedface",
				DeployID:       "pipe-42-job-7",
				MigraineImage:  "ghcr.io/thegorangers/migraine:v1.6.0",
				SourceIdentity: "image=registry.example.com/svc:v3.1.4|path=/db",
				JobName:        "beta-full-migrate-cafebabe",
				JobUID:         types.UID("beta-job-uid"),
			},
			ArchiveError: "archive write throttled",
		},
	}

	explicitZero := &v1beta1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "beta-zero", Namespace: "apps"},
		Spec: v1beta1.MigraineReleaseSpec{
			TagFrom:                    &v1beta1.TagFrom{ConfigMapKeyRef: v1beta1.ConfigMapKeyRef{Name: "tags", Key: "current"}},
			Source:                     v1beta1.SourceSpec{ConfigMapRef: &v1beta1.ConfigMapRef{Name: "sql"}},
			DSN:                        v1beta1.DSNSpec{SecretRef: v1beta1.SecretKeyRef{Name: "db", Key: "dsn"}},
			HistoryLimit:               new(int32(0)),
			JobTTLSecondsAfterFinished: new(int32(0)),
		},
		Status: v1beta1.MigraineReleaseStatus{
			Phase:      v1beta1.PhaseFailed,
			CurrentTag: "v3.1.2",
			Attempt: &v1beta1.MigrationAttemptStatus{
				Tag:           "v3.1.3",
				MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
				JobName:       "beta-zero-migrate-00000000",
				JobUID:        types.UID("zero-job-uid"),
			},
		},
	}

	minimal := &v1beta1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "beta-minimal", Namespace: "default"},
		Spec: v1beta1.MigraineReleaseSpec{
			Tag:    "v1.0.0",
			Source: v1beta1.SourceSpec{Image: "svc:v1"},
			DSN:    v1beta1.DSNSpec{SecretRef: v1beta1.SecretKeyRef{Name: "db", Key: "dsn"}},
		},
	}

	for _, tc := range []struct {
		name string
		src  *v1beta1.MigraineRelease
	}{
		{name: "all fields populated", src: full},
		{name: "explicit zero pointers", src: explicitZero},
		{name: "minimal nil optional pointers", src: minimal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := tc.src.DeepCopy()

			hub := &migrainev1.MigraineRelease{}
			require.NoError(t, tc.src.ConvertTo(hub))
			assert.True(t, equality.Semantic.DeepEqual(original.ObjectMeta, hub.ObjectMeta), "ObjectMeta mismatch beta->v1")
			assertSpecFieldsEqual(t, original.Spec, hub.Spec)
			assertStatusFieldsEqual(t, original.Status, hub.Status)

			back := &v1beta1.MigraineRelease{}
			require.NoError(t, back.ConvertFrom(hub))
			assert.True(t, equality.Semantic.DeepEqual(original, back), "v1beta1 -> v1 -> v1beta1 round-trip lost data")

			// Verify pointer/slice independence in both directions.
			if original.Spec.HistoryLimit != nil {
				require.NotNil(t, hub.Spec.HistoryLimit)
				assert.NotSame(t, original.Spec.HistoryLimit, hub.Spec.HistoryLimit)
				assert.NotSame(t, original.Spec.HistoryLimit, back.Spec.HistoryLimit)
				*hub.Spec.HistoryLimit = 99
				assert.Equal(t, *original.Spec.HistoryLimit, *back.Spec.HistoryLimit)
			}
			if original.Status.Attempt != nil {
				require.NotNil(t, hub.Status.Attempt)
				assert.NotSame(t, original.Status.Attempt, hub.Status.Attempt)
				hub.Status.Attempt.Tag = "mutated"
				assert.Equal(t, original.Status.Attempt.Tag, back.Status.Attempt.Tag)
			}
			if original.Spec.JobResources != nil {
				origMem := original.Spec.JobResources.Requests[corev1.ResourceMemory]
				hub.Spec.JobResources.Requests[corev1.ResourceMemory] = resource.MustParse("2Gi")
				assert.Equal(t, origMem, original.Spec.JobResources.Requests[corev1.ResourceMemory])
			}
			if original.Spec.ImagePullSecrets != nil {
				hub.Spec.ImagePullSecrets[0] = "mutated"
				assert.Equal(t, original.Spec.ImagePullSecrets[0], back.Spec.ImagePullSecrets[0])
			}
		})
	}
}

// TestConvert_V1Alpha1_V1_V1Beta1_CrossSpokeRoundTrip verifies a real
// cross-spoke conversion with populated alpha spec/status: alpha -> v1 hub ->
// beta, and beta -> v1 hub -> alpha. Neither spoke may drop fields that only
// exist on the other spoke's fixture.
func TestConvert_V1Alpha1_V1_V1Beta1_CrossSpokeRoundTrip(t *testing.T) {
	transition := metav1.NewTime(metav1.Now().Add(-5 * time.Minute))
	alpha := &v1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "cross-spoke",
			Namespace:   "apps",
			UID:         types.UID("cross-uid"),
			Labels:      map[string]string{"source": "alpha"},
			Annotations: map[string]string{"deploy": "cross"},
			Finalizers:  []string{"migraine.gorangers.dev/migration-protection"},
		},
		Spec: v1alpha1.MigraineReleaseSpec{
			TagFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "release", Key: "tag"},
			},
			MigrationTagFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "release", Key: "migration"},
			},
			DeployIDFrom: &v1alpha1.TagFrom{
				ConfigMapKeyRef: v1alpha1.ConfigMapKeyRef{Name: "release", Key: "deploy"},
			},
			Source: v1alpha1.SourceSpec{
				ConfigMapRef: &v1alpha1.ConfigMapRef{Name: "alpha-migrations"},
			},
			MigraineImage:              "ghcr.io/thegorangers/migraine:v1.6.0",
			DSN:                        v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "alpha-db", Key: "url"}},
			ImagePullSecrets:           []string{"alpha-pull"},
			HistoryLimit:               new(int32(4)),
			JobTTLSecondsAfterFinished: new(int32(1800)),
			JobResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")},
			},
			JobActiveDeadlineSeconds: new(int64(300)),
			CatalogueTTLSeconds:      new(int64(3600)),
		},
		Status: v1alpha1.MigraineReleaseStatus{
			Phase:              v1alpha1.PhaseFailed,
			CurrentTag:         "v1.0.0",
			LastTransitionTime: &transition,
			Conditions: []metav1.Condition{{
				Type:    v1alpha1.ConditionReady,
				Status:  metav1.ConditionFalse,
				Reason:  v1alpha1.ReasonMigrationFailed,
				Message: "exit status 1",
			}},
			JobName:             "cross-spoke-migrate-abcdef12",
			ObservedJobUID:      types.UID("cross-job-uid"),
			MigrationsHash:      "sha256:alpha-hash",
			CurrentMigrationTag: "2026-12-17-009",
			Attempt: &v1alpha1.MigrationAttemptStatus{
				Tag:            "v1.0.1",
				MigrationTag:   "2026-12-17-009",
				MigrationsHash: "sha256:alpha-hash",
				DeployID:       "alpha-pipe-3",
				MigraineImage:  "ghcr.io/thegorangers/migraine:v1.6.0",
				JobName:        "cross-spoke-migrate-abcdef12",
				JobUID:         types.UID("cross-job-uid"),
			},
			ArchiveError: "alpha archive warning",
		},
	}

	hub := &migrainev1.MigraineRelease{}
	require.NoError(t, alpha.ConvertTo(hub))
	fromAlpha := &v1beta1.MigraineRelease{}
	require.NoError(t, fromAlpha.ConvertFrom(hub))
	wantSpecJSON, err := json.Marshal(alpha.Spec)
	require.NoError(t, err)
	gotSpecJSON, err := json.Marshal(fromAlpha.Spec)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantSpecJSON), string(gotSpecJSON), "alpha -> v1 -> beta spec mismatch")

	wantStatusJSON, err := json.Marshal(alpha.Status)
	require.NoError(t, err)
	gotStatusJSON, err := json.Marshal(fromAlpha.Status)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantStatusJSON), string(gotStatusJSON), "alpha -> v1 -> beta status mismatch")
	assert.True(t, equality.Semantic.DeepEqual(alpha.ObjectMeta, fromAlpha.ObjectMeta), "alpha -> v1 -> beta metadata mismatch")

	backHub := &migrainev1.MigraineRelease{}
	require.NoError(t, fromAlpha.ConvertTo(backHub))
	backAlpha := &v1alpha1.MigraineRelease{}
	require.NoError(t, backAlpha.ConvertFrom(backHub))
	assert.True(t, equality.Semantic.DeepEqual(alpha, backAlpha), "beta -> v1 -> alpha round-trip lost fields")
}

func assertSpecFieldsEqual(t *testing.T, src v1beta1.MigraineReleaseSpec, dst migrainev1.MigraineReleaseSpec) {
	t.Helper()
	assert.Equal(t, src.Tag, dst.Tag, "Tag")
	assert.Equal(t, src.MigraineImage, dst.MigraineImage, "MigraineImage")
	assert.Equal(t, src.DSN.SecretRef.Name, dst.DSN.SecretRef.Name, "DSN.SecretRef.Name")
	assert.Equal(t, src.DSN.SecretRef.Key, dst.DSN.SecretRef.Key, "DSN.SecretRef.Key")
	assert.Equal(t, src.Source.Image, dst.Source.Image, "Source.Image")
	assert.Equal(t, src.Source.Path, dst.Source.Path, "Source.Path")
	if src.Source.ConfigMapRef == nil {
		assert.Nil(t, dst.Source.ConfigMapRef)
	} else {
		require.NotNil(t, dst.Source.ConfigMapRef)
		assert.Equal(t, src.Source.ConfigMapRef.Name, dst.Source.ConfigMapRef.Name)
	}
	for _, pair := range []struct {
		name string
		src  *v1beta1.TagFrom
		dst  *migrainev1.TagFrom
	}{
		{"TagFrom", src.TagFrom, dst.TagFrom},
		{"MigrationTagFrom", src.MigrationTagFrom, dst.MigrationTagFrom},
		{"DeployIDFrom", src.DeployIDFrom, dst.DeployIDFrom},
	} {
		if pair.src == nil {
			assert.Nil(t, pair.dst, pair.name)
		} else {
			require.NotNil(t, pair.dst, pair.name)
			assert.Equal(t, pair.src.ConfigMapKeyRef.Name, pair.dst.ConfigMapKeyRef.Name, pair.name+".Name")
			assert.Equal(t, pair.src.ConfigMapKeyRef.Key, pair.dst.ConfigMapKeyRef.Key, pair.name+".Key")
		}
	}
	assert.Equal(t, src.ImagePullSecrets, dst.ImagePullSecrets, "ImagePullSecrets")
	assert.Equal(t, src.HistoryLimit, dst.HistoryLimit, "HistoryLimit")
	assert.Equal(t, src.JobTTLSecondsAfterFinished, dst.JobTTLSecondsAfterFinished, "JobTTLSecondsAfterFinished")
	assert.Equal(t, src.JobResources, dst.JobResources, "JobResources")
	assert.Equal(t, src.JobActiveDeadlineSeconds, dst.JobActiveDeadlineSeconds, "JobActiveDeadlineSeconds")
	assert.Equal(t, src.CatalogueTTLSeconds, dst.CatalogueTTLSeconds, "CatalogueTTLSeconds")
}

func assertStatusFieldsEqual(t *testing.T, src v1beta1.MigraineReleaseStatus, dst migrainev1.MigraineReleaseStatus) {
	t.Helper()
	assert.Equal(t, string(src.Phase), string(dst.Phase), "Phase")
	assert.Equal(t, src.CurrentTag, dst.CurrentTag, "CurrentTag")
	assert.Equal(t, src.LastTransitionTime, dst.LastTransitionTime, "LastTransitionTime")
	assert.Equal(t, src.Conditions, dst.Conditions, "Conditions")
	assert.Equal(t, src.JobName, dst.JobName, "JobName")
	assert.Equal(t, src.ObservedJobUID, dst.ObservedJobUID, "ObservedJobUID")
	assert.Equal(t, src.MigrationsHash, dst.MigrationsHash, "MigrationsHash")
	assert.Equal(t, src.CurrentMigrationTag, dst.CurrentMigrationTag, "CurrentMigrationTag")
	assert.Equal(t, src.ArchiveError, dst.ArchiveError, "ArchiveError")
	if src.Attempt == nil {
		assert.Nil(t, dst.Attempt, "Attempt")
	} else {
		require.NotNil(t, dst.Attempt, "Attempt")
		assert.Equal(t, src.Attempt.Tag, dst.Attempt.Tag)
		assert.Equal(t, src.Attempt.MigrationTag, dst.Attempt.MigrationTag)
		assert.Equal(t, src.Attempt.MigrationsHash, dst.Attempt.MigrationsHash)
		assert.Equal(t, src.Attempt.DeployID, dst.Attempt.DeployID)
		assert.Equal(t, src.Attempt.MigraineImage, dst.Attempt.MigraineImage)
		assert.Equal(t, src.Attempt.JobName, dst.Attempt.JobName)
		assert.Equal(t, src.Attempt.JobUID, dst.Attempt.JobUID)
	}
}

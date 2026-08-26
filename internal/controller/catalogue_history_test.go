package controller

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

func historyScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, batchv1.AddToScheme(s))
	require.NoError(t, migrav1alpha1.AddToScheme(s))

	return s
}

func releaseWithSource(limit *int32) *migrav1alpha1.MigraineRelease {
	//nolint:exhaustruct
	return &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "svc", UID: "uid-1"},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Source:       migrav1alpha1.SourceSpec{ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "svc-image"}},
			HistoryLimit: limit,
		},
	}
}

func sourceConfigMap() *corev1.ConfigMap {
	//nolint:exhaustruct
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "svc"},
		Data:       map[string]string{migrationsTarKey: "dGFyLWJ5dGVz"},
	}
}

func archiveNames(t *testing.T, c client.Client) []string {
	t.Helper()

	var list corev1.ConfigMapList
	require.NoError(t, c.List(context.Background(), &list,
		client.InNamespace("svc"), client.MatchingLabels{labelRelease: "svc"}))

	out := make([]string, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, list.Items[i].Name)
	}

	return out
}

// The catalogue is archived when the Job is launched, not when it succeeds:
// rolling back a release whose migrations failed is precisely the case the
// archive exists for.
func TestArchiveCatalogue_StoresPayloadKeyedByHash(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().WithScheme(historyScheme(t)).WithObjects(sourceConfigMap()).Build()
	r := &MigraineReleaseReconciler{Client: c, Scheme: historyScheme(t)}

	release := releaseWithSource(nil)
	require.NoError(t, r.archiveCatalogue(context.Background(), release, "v1.0.0", "abcdef0123456789"))

	var archive corev1.ConfigMap
	require.NoError(t, c.Get(context.Background(),
		client.ObjectKey{Namespace: "svc", Name: "svc-migrations-abcdef012345"}, &archive))

	require.Equal(t, "dGFyLWJ5dGVz", archive.Data[migrationsTarKey])
	require.Equal(t, "v1.0.0", archive.Labels[labelTag])
	require.Len(t, archive.OwnerReferences, 1, "the archive must die with its release")
}

// Two catalogues can share a tag — that is why the controller tracks a hash
// at all — so the hash is what keys the archive.
func TestArchiveCatalogue_SameTagDifferentCatalogues(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().WithScheme(historyScheme(t)).WithObjects(sourceConfigMap()).Build()
	r := &MigraineReleaseReconciler{Client: c, Scheme: historyScheme(t)}

	release := releaseWithSource(nil)
	ctx := context.Background()

	require.NoError(t, r.archiveCatalogue(ctx, release, "v1.0.0", "aaaaaaaaaaaaaaaa"))
	require.NoError(t, r.archiveCatalogue(ctx, release, "v1.0.0", "bbbbbbbbbbbbbbbb"))

	require.Len(t, archiveNames(t, c), 2, "one tag must not overwrite another catalogue")
}

// After a rollback the archive of the applied catalogue is among the oldest
// objects. Evicting by age would delete the history for the very version now
// in the database.
func TestEvictOldCatalogues_KeepsTheAppliedOne(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().WithScheme(historyScheme(t)).WithObjects(sourceConfigMap()).Build()
	r := &MigraineReleaseReconciler{Client: c, Scheme: historyScheme(t)}

	ctx := context.Background()
	limit := int32(2)
	release := releaseWithSource(&limit)

	// The first archive is the one that ends up applied.
	require.NoError(t, r.archiveCatalogue(ctx, release, "v1.0.0", "oldest0000000000"))
	release.Status.MigrationsHash = "oldest0000000000"

	for _, h := range []string{"second0000000000", "third00000000000", "fourth0000000000"} {
		require.NoError(t, r.archiveCatalogue(ctx, release, "v2.0.0", h))
	}

	require.Contains(t, archiveNames(t, c), "svc-migrations-oldest000000",
		"the applied catalogue must survive eviction")
}

// Archiving off means the copies recorded at apply time are all there is —
// today's behaviour, deliberately available.
func TestArchiveCatalogue_ZeroLimitDisables(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().WithScheme(historyScheme(t)).WithObjects(sourceConfigMap()).Build()
	r := &MigraineReleaseReconciler{Client: c, Scheme: historyScheme(t)}

	zero := int32(0)
	require.NoError(t, r.archiveCatalogue(context.Background(), releaseWithSource(&zero), "v1", "hash"))

	require.Empty(t, archiveNames(t, c))
}

// The archive has to exist for the catalogue that produced the schema in the
// database right now, because that is the one holding the down migrations a
// rollback needs. Creating it only when a Job runs leaves every service
// without one after the operator is upgraded: the catalogue is already
// applied, so no Job runs, so no archive appears — and the first rollback,
// the case the archive exists for, finds nothing.
func TestReconcile_ArchivesTheAppliedCatalogueEvenWhenThereIsNothingToDo(t *testing.T) {
	t.Parallel()

	//nolint:exhaustruct
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "svc", UID: "uid-1"},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Tag:    "img-tag",
			Source: migrav1alpha1.SourceSpec{ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "svc-image"}},
		},
	}

	//nolint:exhaustruct
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: "svc"},
		Data:       map[string]string{migrationsTarKey: "dGFyLWJ5dGVz", "tag": "img-tag"},
	}

	hash := hashConfigMapData(source.Data)

	release.Status = migrav1alpha1.MigraineReleaseStatus{
		Phase:          migrav1alpha1.PhaseApplied,
		CurrentTag:     "img-tag",
		MigrationsHash: hash,
	}

	scheme := historyScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(release, source).WithStatusSubresource(release).Build()

	r := &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: events.NewFakeRecorder(10)}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "svc", Namespace: "svc"}})
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobs))
	require.Empty(t, jobs.Items, "nothing to migrate, so no Job")

	require.NotEmpty(t, archiveNames(t, cl), "yet the applied catalogue must be archived")
}

// Real hashes arrive as "sha256:ebe2620df364a5d13". A colon is legal in
// neither an object name nor a label value, so the algorithm prefix has to be
// stripped — the earlier unit test used a bare hex string and so never saw
// this. The cluster did: every archive creation failed on validation.
func TestHistoryConfigMapName_HandlesAlgorithmPrefixedHashes(t *testing.T) {
	t.Parallel()

	name := HistoryConfigMapName("cart-service", "sha256:ebe2620df364a5d13")

	require.NotContains(t, name, ":", "an object name cannot contain a colon")
	require.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, name)
	require.LessOrEqual(t, len(name), 253)
}

func TestHashLabelValue_IsAValidLabel(t *testing.T) {
	t.Parallel()

	v := hashLabelValue("sha256:ebe2620df364a5d13")

	require.NotContains(t, v, ":")
	require.Regexp(t, `^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`, v)
	require.LessOrEqual(t, len(v), 63)
}

// Two catalogues differing only after the prefix must still get distinct names.
func TestHistoryConfigMapName_StaysDistinct(t *testing.T) {
	t.Parallel()

	a := HistoryConfigMapName("svc", "sha256:aaaaaaaaaaaaaaaaaa")
	b := HistoryConfigMapName("svc", "sha256:bbbbbbbbbbbbbbbbbb")

	require.NotEqual(t, a, b)
}

package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// realMigrationsPayload and realMigrationsHash are captured from a running
// cluster, not invented. Hashes carry their algorithm — "sha256:…" — and a
// colon is legal in neither an object name nor a label value; tests built on
// bare hex never saw that, and every archive creation in the cluster failed on
// it.
func realMigrationsPayload(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", "migrations.tar.b64"))
	require.NoError(t, err)

	return strings.TrimSpace(string(b))
}

func realMigrationsHash(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", "hash.txt"))
	require.NoError(t, err)

	return strings.TrimSpace(string(b))
}

// namespaced gives each test its own namespace on the shared API server.
func namespaced(t *testing.T) string {
	t.Helper()

	name := strings.ToLower(strings.ReplaceAll(t.Name(), "_", "-"))
	if len(name) > 40 {
		name = name[len(name)-40:]
	}

	name = strings.Trim(name, "-")

	//nolint:exhaustruct
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	require.NoError(t, k8sClient.Create(context.Background(), ns))

	return name
}

// releaseWithSource creates the release in the API server rather than handing
// back a detached struct. An owner reference needs a UID, and only the server
// assigns one — the fake client happily wrote archives owned by "".
func releaseWithSource(t *testing.T, ns string, limit *int32) *migrav1alpha1.MigraineRelease {
	t.Helper()

	//nolint:exhaustruct
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Source:       migrav1alpha1.SourceSpec{ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "svc-image"}},
			HistoryLimit: limit,
		},
	}

	var existing migrav1alpha1.MigraineRelease
	if err := k8sClient.Get(context.Background(),
		client.ObjectKey{Namespace: ns, Name: "svc"}, &existing); err == nil {
		return &existing
	}

	require.NoError(t, k8sClient.Create(context.Background(), release))

	return release
}

func sourceConfigMap(t *testing.T, ns string) *corev1.ConfigMap {
	t.Helper()

	//nolint:exhaustruct
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: ns},
		Data:       map[string]string{migrationsTarKey: realMigrationsPayload(t)},
	}
}

func archiveNames(t *testing.T, c client.Client, ns string) []string {
	t.Helper()

	var list corev1.ConfigMapList
	require.NoError(t, c.List(context.Background(), &list,
		client.InNamespace(ns), client.MatchingLabels{labelRelease: "svc"}))

	out := make([]string, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, list.Items[i].Name)
	}

	return out
}

// Archives are created against a real API server. The fake client accepts an
// object name a cluster refuses — verified: creating a ConfigMap called
// "svc-migrations-sha256:ebe26" through it returns no error at all — which is
// how a colon in every archive name reached the cluster and failed there
// eleven times over.
func newHistoryFixture(t *testing.T) (*MigraineReleaseReconciler, string) {
	t.Helper()

	ns := namespaced(t)
	require.NoError(t, k8sClient.Create(context.Background(), sourceConfigMap(t, ns)))

	return &MigraineReleaseReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}, ns
}

func TestArchiveCatalogue_StoresTheRealPayloadKeyedByHash(t *testing.T) {
	r, ns := newHistoryFixture(t)
	ctx := context.Background()

	hash := realMigrationsHash(t)
	require.NoError(t, r.archiveCatalogue(ctx, releaseWithSource(t, ns, nil), "v0.0.1", hash))

	var archive corev1.ConfigMap
	require.NoError(t, k8sClient.Get(ctx,
		client.ObjectKey{Namespace: ns, Name: HistoryConfigMapName("svc", hash)}, &archive))

	require.Equal(t, realMigrationsPayload(t), archive.Data[migrationsTarKey])
	require.Equal(t, "v0.0.1", archive.Labels[labelTag])
}

// Two catalogues can share a tag — that is why the controller tracks a hash at
// all — so the hash is what keys the archive.
func TestArchiveCatalogue_SameTagDifferentCatalogues(t *testing.T) {
	r, ns := newHistoryFixture(t)
	ctx := context.Background()

	require.NoError(t, r.archiveCatalogue(ctx, releaseWithSource(t, ns, nil), "v0.0.1", "sha256:aaaaaaaaaaaaaaaaaa"))
	require.NoError(t, r.archiveCatalogue(ctx, releaseWithSource(t, ns, nil), "v0.0.1", "sha256:bbbbbbbbbbbbbbbbbb"))

	require.Len(t, archiveNames(t, k8sClient, ns), 2, "one tag must not overwrite another catalogue")
}

// After a rollback the archive of the applied catalogue is among the oldest
// objects. Evicting by age would delete the history for the very version now
// in the database.
func TestEvictOldCatalogues_KeepsTheAppliedOne(t *testing.T) {
	r, ns := newHistoryFixture(t)
	ctx := context.Background()

	limit := int32(2)
	release := releaseWithSource(t, ns, &limit)

	applied := "sha256:0000000000oldest"
	require.NoError(t, r.archiveCatalogue(ctx, release, "v0.0.1", applied))
	release.Status.MigrationsHash = applied

	for _, h := range []string{"sha256:1111111111second", "sha256:2222222222third0", "sha256:3333333333fourth"} {
		require.NoError(t, r.archiveCatalogue(ctx, release, "v0.0.2", h))
	}

	require.Contains(t, archiveNames(t, k8sClient, ns), HistoryConfigMapName("svc", applied),
		"the applied catalogue must survive eviction")
}

// Archiving off means the copies recorded at apply time are all there is —
// today's behaviour, deliberately available.
func TestArchiveCatalogue_ZeroLimitDisables(t *testing.T) {
	r, ns := newHistoryFixture(t)

	zero := int32(0)
	require.NoError(t, r.archiveCatalogue(context.Background(),
		releaseWithSource(t, ns, &zero), "v0.0.1", realMigrationsHash(t)))

	require.Empty(t, archiveNames(t, k8sClient, ns))
}

// The archive has to exist for the catalogue that produced the schema in the
// database right now, because that is the one holding the down migrations a
// rollback needs. Creating it only when a Job runs leaves every service
// without one after the operator is upgraded: the catalogue is already
// applied, so no Job runs, so no archive appears — and the first rollback, the
// case the archive exists for, finds nothing.
func TestReconcile_ArchivesTheAppliedCatalogueEvenWhenThereIsNothingToDo(t *testing.T) {
	ns := namespaced(t)
	ctx := context.Background()

	//nolint:exhaustruct
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: ns},
		Data:       map[string]string{migrationsTarKey: realMigrationsPayload(t), "tag": "img-tag"},
	}
	require.NoError(t, k8sClient.Create(ctx, source))

	//nolint:exhaustruct
	release := &migrav1alpha1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
		Spec: migrav1alpha1.MigraineReleaseSpec{
			Tag:    "img-tag",
			Source: migrav1alpha1.SourceSpec{ConfigMapRef: &migrav1alpha1.ConfigMapRef{Name: "svc-image"}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, release))

	release.Status = migrav1alpha1.MigraineReleaseStatus{ //nolint:exhaustruct
		Phase:          migrav1alpha1.PhaseApplied,
		CurrentTag:     "img-tag",
		MigrationsHash: hashConfigMapData(source.Data),
	}
	require.NoError(t, k8sClient.Status().Update(ctx, release))

	r := &MigraineReleaseReconciler{
		Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(10),
	}

	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "svc", Namespace: ns}})
	require.NoError(t, err)

	var jobs batchv1.JobList
	require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(ns)))
	require.Empty(t, jobs.Items, "nothing to migrate, so no Job")

	require.NotEmpty(t, archiveNames(t, k8sClient, ns), "yet the applied catalogue must be archived")
}

// Real hashes carry their algorithm. A colon is legal in neither an object
// name nor a label value, and the fake client this test used to run against
// never said so.
func TestHistoryConfigMapName_HandlesAlgorithmPrefixedHashes(t *testing.T) {
	name := HistoryConfigMapName("cart-service", "sha256:ebe2620df364a5d13")

	require.NotContains(t, name, ":", "an object name cannot contain a colon")
	require.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, name)
}

func TestHashLabelValue_IsAValidLabel(t *testing.T) {
	v := hashLabelValue("sha256:ebe2620df364a5d13")

	require.NotContains(t, v, ":")
	require.Regexp(t, `^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`, v)
	require.LessOrEqual(t, len(v), 63)
}

// Two catalogues differing only after the prefix must still get distinct names.
func TestHistoryConfigMapName_StaysDistinct(t *testing.T) {
	a := HistoryConfigMapName("svc", "sha256:aaaaaaaaaaaaaaaaaa")
	b := HistoryConfigMapName("svc", "sha256:bbbbbbbbbbbbbbbbbb")

	require.NotEqual(t, a, b)
}

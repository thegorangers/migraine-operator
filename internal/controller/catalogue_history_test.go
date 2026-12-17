package controller

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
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
//
// The name is generated rather than derived from the test name: derived names
// collide between tests sharing a suffix, and repeat across `-count=2`, which
// turns a passing suite red for a reason that has nothing to do with the code.
func namespaced(t *testing.T) string {
	t.Helper()

	//nolint:exhaustruct
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "t-"}}
	require.NoError(t, k8sClient.Create(context.Background(), ns))

	return ns.Name
}

// releaseWithSource creates the release in the API server rather than handing
// back a detached struct. An owner reference needs a UID, and only the server
// assigns one — the fake client happily wrote archives owned by "".
func releaseWithSource(t *testing.T, ns string, limit *int32) *migrav1.MigraineRelease {
	t.Helper()

	//nolint:exhaustruct
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
		Spec: migrav1.MigraineReleaseSpec{
			Source:       migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-image"}},
			HistoryLimit: limit,
		},
	}

	var existing migrav1.MigraineRelease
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
	require.NoError(t, r.archiveCatalogue(ctx, releaseWithSource(t, ns, nil), "v0.0.1", hash, sourceConfigMap(t, ns).Data))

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

	require.NoError(t, r.archiveCatalogue(ctx, releaseWithSource(t, ns, nil), "v0.0.1", "sha256:aaaaaaaaaaaaaaaaaa", sourceConfigMap(t, ns).Data))
	require.NoError(t, r.archiveCatalogue(ctx, releaseWithSource(t, ns, nil), "v0.0.1", "sha256:bbbbbbbbbbbbbbbbbb", sourceConfigMap(t, ns).Data))

	require.Len(t, archiveNames(t, k8sClient, ns), 2, "one tag must not overwrite another catalogue")
}

// After a rollback the archive of the applied catalogue is among the oldest
// objects. Evicting by age would delete the history for the very version now
// in the database.
//
// The archives must be aged apart deliberately: CreationTimestamp has
// one-second granularity, so four objects written in the same second sort
// arbitrarily and the protected one survives by luck. An earlier version of
// this test did exactly that and passed with the protection deleted outright.
func TestEvictOldCatalogues_KeepsTheAppliedOne(t *testing.T) {
	r, ns := newHistoryFixture(t)
	ctx := context.Background()

	limit := int32(2)
	release := releaseWithSource(t, ns, &limit)

	applied := "sha256:0000000000oldest"
	require.NoError(t, r.archiveCatalogue(ctx, release, "v0.0.1", applied, sourceConfigMap(t, ns).Data))
	release.Status.MigrationsHash = applied

	newer := []string{"sha256:1111111111second", "sha256:2222222222third0", "sha256:3333333333fourth"}
	for i, h := range newer {
		ageArchivesBy(t, ns, time.Duration(len(newer)-i)*time.Second)
		require.NoError(t, r.archiveCatalogue(ctx, release, "v0.0.2", h, sourceConfigMap(t, ns).Data))
	}

	names := archiveNames(t, k8sClient, ns)

	require.Contains(t, names, HistoryConfigMapName("svc", applied),
		"the applied catalogue must survive eviction even as the oldest object")
	require.Len(t, names, int(limit)+1,
		"the protected archive is kept in addition to the limit, not counted against it")
}

// ageArchivesBy backdates every archive already in the namespace, so the next
// one written is unambiguously the newest. CreationTimestamp cannot be set on
// create, so it is patched afterwards.
func ageArchivesBy(t *testing.T, ns string, d time.Duration) {
	t.Helper()

	ctx := context.Background()

	var list corev1.ConfigMapList
	require.NoError(t, k8sClient.List(ctx, &list,
		client.InNamespace(ns), client.MatchingLabels{labelRelease: "svc"}))

	for i := range list.Items {
		item := &list.Items[i]
		item.CreationTimestamp = metav1.NewTime(item.CreationTimestamp.Add(-d))
		require.NoError(t, k8sClient.Update(ctx, item))
	}
}

// Archiving off means the copies recorded at apply time are all there is —
// today's behaviour, deliberately available.
func TestArchiveCatalogue_ZeroLimitDisables(t *testing.T) {
	r, ns := newHistoryFixture(t)

	zero := int32(0)
	require.NoError(t, r.archiveCatalogue(context.Background(),
		releaseWithSource(t, ns, &zero), "v0.0.1", realMigrationsHash(t), sourceConfigMap(t, ns).Data))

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
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
		Spec: migrav1.MigraineReleaseSpec{
			Tag:    "img-tag",
			Source: migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-image"}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, release))

	release.Status = migrav1.MigraineReleaseStatus{ //nolint:exhaustruct
		Phase:          migrav1.PhaseApplied,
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
	name := HistoryConfigMapName("payments-service", "sha256:ebe2620df364a5d13")

	require.NotContains(t, name, ":", "an object name cannot contain a colon")
	require.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, name)
}

func TestHashLabelValue_IsAValidLabel(t *testing.T) {
	v := hashLabelValue("sha256:ebe2620df364a5d13")

	require.NotContains(t, v, ":")
	require.Regexp(t, `^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`, v)
	require.LessOrEqual(t, len(v), 63)
}

// Names are truncated, so the part that survives has to be the part that
// differs. Fixtures differing in their first character never exercised that:
// shortening the name to a single character kept every test green while two
// catalogues would have collided into one archive, silently overwriting each
// other — the exact failure keying by hash exists to prevent.
func TestHistoryConfigMapName_DistinguishesHashesSharingAPrefix(t *testing.T) {
	const shared = "sha256:aaaaaaaaaaaaaaaa"

	a := HistoryConfigMapName("svc", shared+"1111")
	b := HistoryConfigMapName("svc", shared+"2222")

	require.NotEqual(t, a, b,
		"two catalogues must not share an archive because their hashes start alike")
}

// A failure to archive is swallowed by the reconcile loop — it is logged and
// the release proceeds. That is deliberate: the archive is a convenience for a
// later rollback, not a precondition for migrating. But it is also exactly how
// the colon-in-the-name defect reached the cluster and failed on every release
// for as long as nobody read the controller's log.
//
// So the outcome is recorded on the object a person looks at.
func TestRecordArchiveOutcome_ShowsAndClearsTheFailure(t *testing.T) {
	ns := namespaced(t)
	ctx := context.Background()

	release := releaseWithSource(t, ns, nil)
	r := &MigraineReleaseReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: nil}

	require.NoError(t, r.recordArchiveOutcome(ctx, release, errors.New("quota exceeded")))

	var got migrav1.MigraineRelease
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "svc"}, &got))
	require.Contains(t, got.Status.ArchiveError, "quota exceeded",
		"a person looking at the release must see that history is not being written")

	// And it must clear, or a transient failure would look permanent forever.
	require.NoError(t, r.recordArchiveOutcome(ctx, &got, nil))

	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "svc"}, &got))
	require.Empty(t, got.Status.ArchiveError)
}

// Reconcile has to be the thing that records it, or the field is decoration.
func TestReconcile_RecordsThatArchivingSucceeded(t *testing.T) {
	ns := namespaced(t)
	ctx := context.Background()

	//nolint:exhaustruct
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-image", Namespace: ns},
		Data:       map[string]string{migrationsTarKey: realMigrationsPayload(t), "tag": "img-tag"},
	}
	require.NoError(t, k8sClient.Create(ctx, source))

	//nolint:exhaustruct
	release := &migrav1.MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
		Spec: migrav1.MigraineReleaseSpec{
			Tag:    "img-tag",
			Source: migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-image"}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, release))

	release.Status = migrav1.MigraineReleaseStatus{ //nolint:exhaustruct
		Phase:          migrav1.PhaseApplied,
		CurrentTag:     "img-tag",
		MigrationsHash: hashConfigMapData(source.Data),
		ArchiveError:   "a stale failure from an earlier reconcile",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, release))

	r := &MigraineReleaseReconciler{
		Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(10),
	}

	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "svc", Namespace: ns}})
	require.NoError(t, err)

	var got migrav1.MigraineRelease
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "svc"}, &got))

	require.Empty(t, got.Status.ArchiveError, "a successful archive must clear the previous failure")
	require.NotEmpty(t, archiveNames(t, k8sClient, ns))
}

func TestConfigMapHash_FullSHA256(t *testing.T) {
	t.Parallel()

	hash := hashConfigMapData(map[string]string{"migrations.tar.b64": "payload"})
	require.Regexp(t, `^sha256:[0-9a-f]{64}$`, hash,
		"content identity must keep all 64 hex characters, not truncate to 24 characters")
}

func TestArchiveCatalogue_AlreadyExistsValidatesOwnerAndData(t *testing.T) {
	ctx := context.Background()

	t.Run("matching owner and data is idempotent", func(t *testing.T) {
		r, ns := newHistoryFixture(t)
		release := releaseWithSource(t, ns, nil)
		hash := hashConfigMapData(map[string]string{migrationsTarKey: realMigrationsPayload(t)})

		require.NoError(t, r.archiveCatalogue(ctx, release, "v0.0.1", hash, sourceConfigMap(t, ns).Data))
		require.NoError(t, r.archiveCatalogue(ctx, release, "v0.0.1", hash, sourceConfigMap(t, ns).Data))
		require.Len(t, archiveNames(t, k8sClient, ns), 1)
	})

	t.Run("foreign owner is rejected", func(t *testing.T) {
		r, ns := newHistoryFixture(t)
		release := releaseWithSource(t, ns, nil)
		hash := hashConfigMapData(map[string]string{migrationsTarKey: realMigrationsPayload(t)})

		foreign := &corev1.ConfigMap{ //nolint:exhaustruct
			ObjectMeta: metav1.ObjectMeta{
				Name:      HistoryConfigMapName("svc", hash),
				Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: migrav1.GroupVersion.String(),
					Kind:       "MigraineRelease",
					Name:       "svc",
					UID:        "uid-foreign",
					Controller: ptr.To(true),
				}},
			},
			Data: map[string]string{migrationsTarKey: realMigrationsPayload(t)},
		}
		require.NoError(t, k8sClient.Create(ctx, foreign))

		err := r.archiveCatalogue(ctx, release, "v0.0.1", hash, sourceConfigMap(t, ns).Data)
		require.ErrorContains(t, err, "owner")
	})

	t.Run("modified payload is rejected", func(t *testing.T) {
		r, ns := newHistoryFixture(t)
		release := releaseWithSource(t, ns, nil)
		hash := hashConfigMapData(map[string]string{migrationsTarKey: realMigrationsPayload(t)})

		tampered := &corev1.ConfigMap{ //nolint:exhaustruct
			ObjectMeta: metav1.ObjectMeta{
				Name:      HistoryConfigMapName("svc", hash),
				Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: migrav1.GroupVersion.String(),
					Kind:       "MigraineRelease",
					Name:       "svc",
					UID:        release.UID,
					Controller: ptr.To(true),
				}},
			},
			Data: map[string]string{migrationsTarKey: "dGFtcGVyZWQ="},
		}
		require.NoError(t, k8sClient.Create(ctx, tampered))

		err := r.archiveCatalogue(ctx, release, "v0.0.1", hash, sourceConfigMap(t, ns).Data)
		require.ErrorContains(t, err, "contents")
	})
}

func TestArchiveCatalogue_RejectsInvalidArchive(t *testing.T) {
	r, ns := newHistoryFixture(t)
	release := releaseWithSource(t, ns, nil)

	src := sourceConfigMap(t, ns)
	src.Data[migrationsTarKey] = encodeTar(t, testTarEntry{
		name: "../outside.sql", typeflag: tar.TypeReg, body: "SELECT 1;",
	})
	require.NoError(t, k8sClient.Update(context.Background(), src))

	err := r.archiveCatalogue(context.Background(), release, "v0.0.1", "sha256:bad", src.Data)
	require.ErrorContains(t, err, "catalogue archive")
	require.Empty(t, archiveNames(t, k8sClient, ns))
}

func TestReconcile_InvalidArchiveBlocksJobCreation(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{
		ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"},
	}
	cm := &corev1.ConfigMap{ //nolint:exhaustruct
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: release.Namespace},
		Data: map[string]string{migrationsTarKey: encodeTar(t, testTarEntry{
			name: "/etc/passwd", typeflag: tar.TypeReg, body: "root:x:0:0",
		})},
	}

	r, cl := newReconciler(release, cm)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.ErrorContains(t, err, "catalogue archive")

	var jobs batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobs))
	require.Empty(t, jobs.Items, "an unsafe catalogue must never reach a Job extraction")
}

func TestEvictOldCatalogues_ComparesFullHashAnnotation(t *testing.T) {
	release := newTestRelease()
	release.Name = "svc"
	release.Spec.HistoryLimit = ptr.To(int32(0))
	prefix := strings.Repeat("a", 63)
	hashA := "sha256:" + prefix + "0"
	hashB := "sha256:" + prefix + "1"
	release.Status.MigrationsHash = hashB

	archA := archiveOfAge(release, "arch-a", hashA, 2*time.Hour)
	archB := archiveOfAge(release, "arch-b", hashB, time.Hour)
	for _, arch := range []*corev1.ConfigMap{archA, archB} {
		require.Equal(t, prefix, arch.Labels[labelHash],
			"the truncated label cannot tell these two hashes apart")
	}
	archA.Annotations = map[string]string{annotationCatalogueHash: hashA}
	archB.Annotations = map[string]string{annotationCatalogueHash: hashB}

	r, cl := newReconciler(release, archA, archB)
	require.NoError(t, r.evictOldCatalogues(context.Background(), release))

	names := archiveNames(t, cl, release.Namespace)
	assert.NotContains(t, names, "arch-a", "a different full hash must not hide behind a shared label prefix")
	assert.Contains(t, names, "arch-b", "the applied full hash must stay protected")
}

func TestEvictOldCatalogues_LegacyTruncatedHashKeepsLastSuccessfulArchive(t *testing.T) {
	release := newTestRelease()
	release.Name = "svc"
	release.Spec.HistoryLimit = ptr.To(int32(0))
	// Hash recorded by an operator before full SHA-256 hashing: 17 hex chars.
	legacyHash := realMigrationsHash(t)
	release.Status.MigrationsHash = legacyHash

	legacy := archiveOfAge(release, "arch-legacy", legacyHash, 48*time.Hour)
	legacy.Annotations = nil
	other := archiveOfAge(release, "arch-other", "sha256:bbbbbbbbbbbbbbbbb", time.Hour)
	other.Annotations = map[string]string{annotationCatalogueHash: "sha256:bbbbbbbbbbbbbbbbb"}

	r, cl := newReconciler(release, legacy, other)
	require.NoError(t, r.evictOldCatalogues(context.Background(), release))

	names := archiveNames(t, cl, release.Namespace)
	assert.Contains(t, names, "arch-legacy",
		"an un-annotated archive matching the applied truncated hash is still the last successful history")
	assert.NotContains(t, names, "arch-other")
}

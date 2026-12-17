package controller

import (
	"archive/tar"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
)

// hookClient runs a hook immediately before Create so tests can inject a
// source-ConfigMap mutation at Job-creation time or a crash after the
// per-attempt snapshot has been persisted.
type hookClient struct {
	client.Client
	beforeCreate func(obj client.Object) error
}

func (h *hookClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if h.beforeCreate != nil {
		if err := h.beforeCreate(obj); err != nil {
			return err
		}
	}
	return h.Client.Create(ctx, obj, opts...)
}

func sourceSnapshotForJob(t *testing.T, ctx context.Context, cl client.Client, namespace, jobName string) *corev1.ConfigMap {
	t.Helper()

	var job batchv1.Job
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: jobName, Namespace: namespace}, &job))
	vol := volumeByName(t, &job, "migrations-raw")
	require.NotNil(t, vol)
	require.NotNil(t, vol.ConfigMap)
	require.NotEqual(t, "svc-migrations", vol.ConfigMap.Name,
		"Job must mount the immutable per-attempt snapshot, not the mutable source ConfigMap")

	var snapshot corev1.ConfigMap
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: vol.ConfigMap.Name, Namespace: namespace}, &snapshot))
	return &snapshot
}

func TestReconcile_ConfigMapSourceSnapshotIsImmutableAndMounted(t *testing.T) {
	payloadA := validTestArchive(t)
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "production"},
		Data:       map[string]string{migrationsTarKey: payloadA},
	}
	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"}}
	// Per-attempt snapshots are a correctness boundary, not history retention:
	// historyLimit=0 disables history archives but must NOT disable snapshots.
	release.Spec.HistoryLimit = ptr.To(int32(0))

	r, cl := newReconciler(release, source)
	ctx := context.Background()
	req := requestFor(release)

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updated))
	require.NotNil(t, updated.Status.Attempt)

	snapshot := sourceSnapshotForJob(t, ctx, cl, release.Namespace, updated.Status.JobName)
	require.NotNil(t, snapshot.Immutable)
	assert.True(t, *snapshot.Immutable)
	assert.Equal(t, payloadA, snapshot.Data[migrationsTarKey])
	require.NotNil(t, metav1.GetControllerOf(snapshot))
	assert.Equal(t, release.UID, metav1.GetControllerOf(snapshot).UID)
	assert.Equal(t, hashConfigMapData(source.Data), updated.Status.Attempt.MigrationsHash)

	// historyLimit=0 writes no history archive, only the per-attempt snapshot.
	var archives corev1.ConfigMapList
	require.NoError(t, cl.List(ctx, &archives))
	assert.Len(t, archives.Items, 2, "only the source ConfigMap and the per-attempt snapshot exist")

	// Mutating the source afterwards must not alter the snapshot bound to the run.
	payloadB := encodeTar(t, testTarEntry{name: "./v2/next.up.sql", typeflag: tar.TypeReg, body: "SELECT 2;"})
	source.Data[migrationsTarKey] = payloadB
	require.NoError(t, cl.Update(ctx, source))

	var after corev1.ConfigMap
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: snapshot.Name, Namespace: snapshot.Namespace}, &after))
	assert.Equal(t, payloadA, after.Data[migrationsTarKey])
}

func TestReconcile_SourceMutationAtJobStartUsesValidatedBytes(t *testing.T) {
	payloadA := validTestArchive(t)
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "production"},
		Data:       map[string]string{migrationsTarKey: payloadA},
	}
	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"}}

	r, baseClient := newReconciler(release, source)
	ctx := context.Background()
	malicious := encodeTar(t, testTarEntry{name: "../escape.sql", typeflag: tar.TypeReg, body: "SELECT evil();"})
	injected := false
	r.Client = &hookClient{
		Client: baseClient,
		beforeCreate: func(obj client.Object) error {
			if _, ok := obj.(*batchv1.Job); ok && !injected {
				injected = true
				var live corev1.ConfigMap
				if err := baseClient.Get(ctx, types.NamespacedName{Name: source.Name, Namespace: source.Namespace}, &live); err != nil {
					return err
				}
				live.Data[migrationsTarKey] = malicious
				return baseClient.Update(ctx, &live)
			}
			return nil
		},
	}

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.True(t, injected, "test must mutate the source ConfigMap right as the Job is created")

	var liveSource corev1.ConfigMap
	require.NoError(t, baseClient.Get(ctx, types.NamespacedName{Name: source.Name, Namespace: source.Namespace}, &liveSource))
	require.Equal(t, malicious, liveSource.Data[migrationsTarKey], "source ConfigMap did mutate before Job start")

	var updated migrav1.MigraineRelease
	require.NoError(t, baseClient.Get(ctx, requestFor(release).NamespacedName, &updated))
	snapshot := sourceSnapshotForJob(t, ctx, baseClient, release.Namespace, updated.Status.JobName)
	assert.Equal(t, payloadA, snapshot.Data[migrationsTarKey],
		"Pod-mounted snapshot must carry the exact bytes that were hashed and validated")

	archive := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, types.NamespacedName{
		Name: HistoryConfigMapName(release.Name, updated.Status.Attempt.MigrationsHash), Namespace: release.Namespace,
	}, archive))
	assert.Equal(t, payloadA, archive.Data[migrationsTarKey],
		"history archive must be written from the same validated bytes as the snapshot")
}

func TestReconcile_SourceSnapshotCrashAdoptionAndValidation(t *testing.T) {
	newFixture := func(t *testing.T) (*MigraineReleaseReconciler, client.Client, *migrav1.MigraineRelease) {
		source := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "svc-migrations", Namespace: "production"},
			Data:       map[string]string{migrationsTarKey: validTestArchive(t)},
		}
		release := newTestRelease()
		release.Spec.Source = migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "svc-migrations"}}
		r, cl := newReconciler(release, source)
		return r, cl, release
	}

	t.Run("crash after snapshot creation recovers and adopts it", func(t *testing.T) {
		r, baseClient, release := newFixture(t)
		ctx := context.Background()
		crash := errors.New("injected crash before Job create")
		crashed := false
		r.Client = &hookClient{
			Client: baseClient,
			beforeCreate: func(obj client.Object) error {
				if _, ok := obj.(*batchv1.Job); ok && !crashed {
					crashed = true
					return crash
				}
				return nil
			},
		}

		_, err := r.Reconcile(ctx, requestFor(release))
		require.ErrorIs(t, err, crash)

		var cms corev1.ConfigMapList
		require.NoError(t, baseClient.List(ctx, &cms))
		var snapshotName string
		for _, cm := range cms.Items {
			if cm.Labels[labelSourceSnapshot] == labelValueTrue {
				snapshotName = cm.Name
			}
		}
		require.NotEmpty(t, snapshotName, "snapshot was persisted before the crash")

		// Retry adopts the existing immutable snapshot and creates the Job.
		_, err = r.Reconcile(ctx, requestFor(release))
		require.NoError(t, err)
		var updated migrav1.MigraineRelease
		require.NoError(t, baseClient.Get(ctx, requestFor(release).NamespacedName, &updated))
		assert.Equal(t, snapshotName, sourceSnapshotForJob(t, ctx, baseClient, release.Namespace, updated.Status.JobName).Name)
	})

	for _, tc := range []struct {
		name    string
		tamper  func(cm *corev1.ConfigMap)
		wantErr string
	}{
		{"foreign owner rejected", func(cm *corev1.ConfigMap) {
			cm.OwnerReferences[0].UID = types.UID("uid-foreign")
		}, "owner"},
		{"fingerprint mismatch rejected", func(cm *corev1.ConfigMap) {
			cm.Annotations[annotationRunFingerprint] = "sha256:wrong"
		}, "fingerprint"},
		{"payload mismatch rejected", func(cm *corev1.ConfigMap) {
			cm.Data[migrationsTarKey] = "dGFtcGVyZWQ="
		}, "contents"},
		{"mutable snapshot rejected", func(cm *corev1.ConfigMap) {
			cm.Immutable = nil
		}, "immutable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, baseClient, release := newFixture(t)
			ctx := context.Background()
			crash := errors.New("stop before Job create")
			r.Client = &hookClient{
				Client: baseClient,
				beforeCreate: func(obj client.Object) error {
					if _, ok := obj.(*batchv1.Job); ok {
						return crash
					}
					return nil
				},
			}
			_, err := r.Reconcile(ctx, requestFor(release))
			require.ErrorIs(t, err, crash)

			var cms corev1.ConfigMapList
			require.NoError(t, baseClient.List(ctx, &cms))
			var snapshot *corev1.ConfigMap
			for i := range cms.Items {
				if cms.Items[i].Labels[labelSourceSnapshot] == "true" {
					snapshot = &cms.Items[i]
				}
			}
			require.NotNil(t, snapshot)
			// Re-create the snapshot with the tampered field (fake client enforces
			// immutability of Data on update for immutable ConfigMaps).
			require.NoError(t, baseClient.Delete(ctx, snapshot))
			tampered := snapshot.DeepCopy()
			tampered.ResourceVersion = ""
			tampered.UID = ""
			tc.tamper(tampered)
			require.NoError(t, baseClient.Create(ctx, tampered))
			r.Client = baseClient

			_, err = r.Reconcile(ctx, requestFor(release))
			require.ErrorContains(t, err, tc.wantErr)
			var jobs batchv1.JobList
			require.NoError(t, baseClient.List(ctx, &jobs))
			assert.Empty(t, jobs.Items, "must not start a Job from an unverified snapshot")
		})
	}
}

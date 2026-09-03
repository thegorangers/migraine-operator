package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

func archiveOfAge(release *migrav1alpha1.MigraineRelease, name, hash string, age time.Duration) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         release.Namespace,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			Labels: map[string]string{
				labelRelease: release.Name,
				labelHash:    hashLabelValue(hash),
			},
		},
		Data: map[string]string{migrationsTarKey: "payload"},
	}
}

// A release that stops being deployed keeps its archives forever: the count
// limit never trips because no new archive arrives. A TTL bounds them by age
// as well, so history does not outlive its usefulness.
func TestEvictCatalogues_TTLDropsArchivesPastTheirAge(t *testing.T) {
	release := newTestRelease()
	release.Name = "svc"
	release.Spec.CatalogueTTLSeconds = ptr.To(int64(3600))
	release.Status.MigrationsHash = "current"

	old := archiveOfAge(release, "arch-old", "older", 3*time.Hour)
	fresh := archiveOfAge(release, "arch-fresh", "newer", 10*time.Minute)

	r, cl := newReconciler(release, old, fresh)

	require.NoError(t, r.evictOldCatalogues(context.Background(), release))

	names := archiveNames(t, cl, release.Namespace)
	assert.NotContains(t, names, "arch-old", "an archive past the TTL must go")
	assert.Contains(t, names, "arch-fresh", "one inside the TTL must stay")
}

// The invariant the count limit already protects has to hold for the TTL too:
// the archive matching what is applied right now is the down migrations for
// the schema in the database. Age is no reason to drop it.
func TestEvictCatalogues_TTLNeverDropsTheAppliedCatalogue(t *testing.T) {
	release := newTestRelease()
	release.Name = "svc"
	release.Spec.CatalogueTTLSeconds = ptr.To(int64(60))
	release.Status.MigrationsHash = "applied"

	applied := archiveOfAge(release, "arch-applied", "applied", 30*24*time.Hour)

	r, cl := newReconciler(release, applied)

	require.NoError(t, r.evictOldCatalogues(context.Background(), release))

	assert.Contains(t, archiveNames(t, cl, release.Namespace), "arch-applied",
		"the catalogue for the schema in the database is not history, it is the rollback path")
}

// Unset means unset. A default TTL would silently discard rollback material
// from a release that simply deploys rarely.
func TestEvictCatalogues_NoTTLByDefault(t *testing.T) {
	release := newTestRelease()
	release.Name = "svc"
	release.Status.MigrationsHash = "current"

	ancient := archiveOfAge(release, "arch-ancient", "ancient", 365*24*time.Hour)

	r, cl := newReconciler(release, ancient)

	require.NoError(t, r.evictOldCatalogues(context.Background(), release))

	assert.Contains(t, archiveNames(t, cl, release.Namespace), "arch-ancient",
		"without a TTL only the count limit applies, and one archive is under it")
}

// The two bounds are independent: whichever removes an archive first wins.
func TestEvictCatalogues_CountLimitStillAppliesWithinTheTTL(t *testing.T) {
	release := newTestRelease()
	release.Name = "svc"
	release.Spec.HistoryLimit = ptr.To(int32(1))
	release.Spec.CatalogueTTLSeconds = ptr.To(int64(24 * 3600))
	release.Status.MigrationsHash = "applied"

	r, cl := newReconciler(release,
		archiveOfAge(release, "arch-applied", "applied", 5*time.Hour),
		archiveOfAge(release, "arch-a", "aaa", 4*time.Hour),
		archiveOfAge(release, "arch-b", "bbb", 3*time.Hour),
	)

	require.NoError(t, r.evictOldCatalogues(context.Background(), release))

	names := archiveNames(t, cl, release.Namespace)
	assert.Contains(t, names, "arch-applied", "protected regardless of either bound")
	assert.Contains(t, names, "arch-b", "the newest unprotected archive fits the limit of 1")
	assert.NotContains(t, names, "arch-a", "the older one is over the count limit, though inside the TTL")
}

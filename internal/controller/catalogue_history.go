package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
)

// Labels on archived catalogues, used to find and evict them.
const (
	labelRelease = "migraine.gorangers.dev/release"
	labelTag     = "migraine.gorangers.dev/tag"
	labelHash    = "migraine.gorangers.dev/hash"

	annotationCatalogueHash = "migraine.gorangers.dev/archive-hash"
)

// defaultHistoryLimit is how many catalogues are kept per release.
//
// The archive of the currently applied catalogue is never evicted regardless
// of this number, so the limit governs how far back a rollback can reach on
// reviewed files before falling back to the copies recorded at apply time.
const defaultHistoryLimit = 3

// archiveCatalogue stores the migration catalogue of this run so a later
// rollback can read the down migrations that only exist in it.
//
// Undoing a migration needs the file that introduced it, and that file lives
// in a release later than the one being rolled back to — the artifact being
// deployed cannot contain it. Keeping the catalogue is the same thing a
// Deployment does by keeping old ReplicaSets: history is what lets a
// declarative controller converge backwards.
func (r *MigraineReleaseReconciler) archiveCatalogue(
	ctx context.Context,
	release *migrav1.MigraineRelease,
	migrationTag, migrationsHash string,
	sourceData map[string]string,
) error {
	if migrationsHash == "" || historyLimit(release) == 0 {
		return nil
	}

	// sourceData was read and validated once for this run; archiving from the
	// same map guarantees the history archive matches the attempt's full hash.
	if sourceData == nil {
		return nil
	}

	data, ok := sourceData[migrationsTarKey]
	if !ok {
		return nil
	}
	if err := validateCatalogueArchive(data); err != nil {
		return fmt.Errorf("validate catalogue archive: %w", err)
	}

	archive := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HistoryConfigMapName(release.Name, migrationsHash),
			Namespace: release.Namespace,
			Labels: map[string]string{
				labelRelease: release.Name,
				labelTag:     migrationTag,
				labelHash:    hashLabelValue(migrationsHash),
			},
			Annotations: map[string]string{
				annotationCatalogueHash: migrationsHash,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       releaseKind,
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Data: map[string]string{migrationsTarKey: data},
	}

	if err := r.Create(ctx, archive); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create catalogue archive: %w", err)
		}

		var existing corev1.ConfigMap
		if getErr := r.Get(ctx, client.ObjectKey{
			Namespace: release.Namespace, Name: archive.Name,
		}, &existing); getErr != nil {
			return fmt.Errorf("read existing catalogue archive: %w", getErr)
		}
		if !controllerOwnedByRelease(&existing, release) {
			return fmt.Errorf("catalogue archive %s exists with a different owner; refusing to adopt", archive.Name)
		}
		if existing.Data[migrationsTarKey] != data {
			return fmt.Errorf("catalogue archive %s exists with different contents; refusing to adopt", archive.Name)
		}
	}

	return r.evictOldCatalogues(ctx, release)
}

// evictOldCatalogues keeps the newest archives within the limit.
//
// The archive matching the applied catalogue is never evicted: after a
// rollback it is one of the oldest objects, and dropping it would remove the
// history for exactly the version now in the database.
func (r *MigraineReleaseReconciler) evictOldCatalogues(
	ctx context.Context, release *migrav1.MigraineRelease,
) error {
	limit := historyLimit(release)

	var archives corev1.ConfigMapList
	if err := r.List(ctx, &archives,
		client.InNamespace(release.Namespace),
		client.MatchingLabels{labelRelease: release.Name},
	); err != nil {
		return fmt.Errorf("list catalogue archives: %w", err)
	}

	// Per-attempt source snapshots carry labelRelease too, but they are a
	// correctness boundary for running Jobs, not rollback history.
	keep := make([]corev1.ConfigMap, 0, len(archives.Items))
	for _, item := range archives.Items {
		if item.Labels[labelSourceSnapshot] == labelValueTrue {
			continue
		}
		keep = append(keep, item)
	}
	ttl := catalogueTTL(release)

	// Two independent bounds, so the cheap early exit only applies when
	// neither can bite: without a TTL, an archive count within the limit means
	// nothing to evict.
	if ttl == 0 && len(keep) <= limit {
		return nil
	}

	sort.Slice(keep, func(i, j int) bool {
		return keep[j].CreationTimestamp.Before(&keep[i].CreationTimestamp)
	})

	protected := release.Status.MigrationsHash

	var kept int

	for i := range keep {
		item := &keep[i]

		// The catalogue matching what is applied right now is the down
		// migrations for the schema in the database. Neither bound touches it.
		if isProtectedCatalogue(item, protected) {
			continue
		}

		overTTL := ttl > 0 && time.Since(item.CreationTimestamp.Time) > ttl

		kept++
		overCount := kept > limit

		if !overTTL && !overCount {
			continue
		}

		if err := r.Delete(ctx, item); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("evict catalogue archive %s: %w", item.Name, err)
		}
	}

	return nil
}

// isProtectedCatalogue reports whether an archive holds the currently applied
// catalogue. New archives compare their full-hash annotation; an archive
// written before full hashes existed falls back to its exact truncated label
// so the still-referenced last successful history is not deleted on upgrade.
func isProtectedCatalogue(item *corev1.ConfigMap, protectedHash string) bool {
	if protectedHash == "" {
		return false
	}
	if full := item.Annotations[annotationCatalogueHash]; full != "" {
		return full == protectedHash
	}

	return item.Labels[labelHash] == hashLabelValue(protectedHash)
}

// catalogueTTL is how long an archive may live regardless of how few there
// are. Zero means no age bound, which is the default.
func catalogueTTL(release *migrav1.MigraineRelease) time.Duration {
	if release.Spec.CatalogueTTLSeconds == nil {
		return 0
	}

	return time.Duration(*release.Spec.CatalogueTTLSeconds) * time.Second
}

func historyLimit(release *migrav1.MigraineRelease) int {
	if release.Spec.HistoryLimit == nil {
		return defaultHistoryLimit
	}

	return int(*release.Spec.HistoryLimit)
}

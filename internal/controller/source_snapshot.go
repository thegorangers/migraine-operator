package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
)

// labelSourceSnapshot marks per-attempt immutable source ConfigMaps so they
// are never mistaken for history archives by catalogue retention.
const (
	labelSourceSnapshot = "migraine.gorangers.dev/source-snapshot"
	labelValueTrue      = "true"
)

// sourceSnapshotConfigMapName returns the deterministic name of the immutable
// ConfigMap holding the validated catalogue bytes for the run named jobName.
// ConfigMap names are DNS subdomains (up to 253 chars), so the 63-char Job
// name plus "-source" always fits while preserving the full 10-hex digest.
func sourceSnapshotConfigMapName(jobName string) string {
	return jobName + "-source"
}

// ensureSourceSnapshot persists the exact source bytes that were hashed and
// validated for this attempt as an owned, immutable ConfigMap. Creation is
// deterministic and idempotent: after a crash before or after Job creation,
// an AlreadyExists snapshot is adopted only when its owner UID, full run
// fingerprint, immutability, and payload all match.
func (r *MigraineReleaseReconciler) ensureSourceSnapshot(
	ctx context.Context,
	release *migrav1.MigraineRelease,
	jobName, fingerprint string,
	sourceData map[string]string,
) error {
	if release.Spec.Source.ConfigMapRef == nil {
		return nil
	}

	name := sourceSnapshotConfigMapName(jobName)
	snapshot := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: release.Namespace,
			Labels: map[string]string{
				labelRelease:        release.Name,
				labelSourceSnapshot: labelValueTrue,
			},
			Annotations: map[string]string{
				annotationRunFingerprint: fingerprint,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       releaseKind,
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
		Immutable: ptr.To(true),
		Data:      sourceData,
	}

	if err := r.Create(ctx, snapshot); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create source snapshot: %w", err)
		}

		var existing corev1.ConfigMap
		if getErr := r.Get(ctx, client.ObjectKey{
			Namespace: release.Namespace, Name: name,
		}, &existing); getErr != nil {
			return fmt.Errorf("read existing source snapshot: %w", getErr)
		}
		if !controllerOwnedByRelease(&existing, release) {
			return fmt.Errorf("source snapshot %s exists with a different owner; refusing to adopt", name)
		}
		if existing.Annotations[annotationRunFingerprint] != fingerprint {
			return fmt.Errorf("source snapshot %s exists with a different run fingerprint; refusing to adopt", name)
		}
		if existing.Immutable == nil || !*existing.Immutable {
			return fmt.Errorf("source snapshot %s exists without immutable=true; refusing to adopt", name)
		}
		if !equality.Semantic.DeepEqual(existing.Data, sourceData) {
			return fmt.Errorf("source snapshot %s exists with different contents; refusing to adopt", name)
		}
	}

	return nil
}

// pruneSourceSnapshots removes superseded per-attempt snapshots once a new
// attempt has been started. Only terminal attempts reach reconcileNewTag, so
// no running Pod can still reference the removed volumes.
func (r *MigraineReleaseReconciler) pruneSourceSnapshots(
	ctx context.Context, release *migrav1.MigraineRelease, keepName string,
) error {
	var list corev1.ConfigMapList
	if err := r.List(ctx, &list,
		client.InNamespace(release.Namespace),
		client.MatchingLabels{labelRelease: release.Name, labelSourceSnapshot: labelValueTrue},
	); err != nil {
		return fmt.Errorf("list source snapshots: %w", err)
	}

	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == keepName || !controllerOwnedByRelease(item, release) {
			continue
		}
		if err := r.Delete(ctx, item); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete superseded source snapshot %s: %w", item.Name, err)
		}
	}

	return nil
}

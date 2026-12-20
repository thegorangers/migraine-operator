package controller

import (
	"context"
	"fmt"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// resolveTag returns the effective tag for a MigraineRelease.
// It reads from spec.tag or spec.tagFrom.configMapKeyRef.
func resolveTag(ctx context.Context, cl client.Reader, release *migrav1.MigraineRelease) (string, error) {
	if release.Spec.Tag != "" {
		return release.Spec.Tag, nil
	}

	if release.Spec.TagFrom == nil {
		return "", fmt.Errorf("either spec.tag or spec.tagFrom must be set")
	}

	ref := release.Spec.TagFrom.ConfigMapKeyRef

	var cm corev1.ConfigMap
	if err := cl.Get(ctx, types.NamespacedName{
		Name:      ref.Name,
		Namespace: release.Namespace,
	}, &cm); err != nil {
		return "", fmt.Errorf("ConfigMap %q not found: %w", ref.Name, err)
	}

	tag, ok := cm.Data[ref.Key]
	if !ok {
		return "", fmt.Errorf("key %q not found in ConfigMap %q", ref.Key, ref.Name)
	}

	if tag == "" {
		return "", fmt.Errorf("tag value is empty in ConfigMap %q key %q", ref.Name, ref.Key)
	}

	return tag, nil
}

// resolveMigrationTag returns the migration changelog tag for a MigraineRelease.
// It reads from spec.migrationTagFrom.configMapKeyRef. Returns "" if not configured.
func resolveMigrationTag(ctx context.Context, cl client.Reader, release *migrav1.MigraineRelease) (string, error) {
	if release.Spec.MigrationTagFrom == nil {
		return "", nil
	}

	ref := release.Spec.MigrationTagFrom.ConfigMapKeyRef

	var cm corev1.ConfigMap
	if err := cl.Get(ctx, types.NamespacedName{
		Name:      ref.Name,
		Namespace: release.Namespace,
	}, &cm); err != nil {
		return "", fmt.Errorf("failed to get ConfigMap %s: %w", ref.Name, err)
	}

	val, ok := cm.Data[ref.Key]
	if !ok || val == "" {
		return "", nil
	}

	return val, nil
}

// resolveDeployID returns the per-deploy nonce for a MigraineRelease, used to disambiguate
// Job names across retries of the same (tag, migrationTag, migrationsHash) triple (e.g. CI
// rollback via retry of a prior deploy job). It reads from spec.deployIdFrom.configMapKeyRef.
// Returns "" only when deployIdFrom is not configured. Once configured, a read
// error or a missing/empty key fails closed: silently dropping the nonce would
// reuse the baseline Job name and re-run or adopt the wrong migration.
func resolveDeployID(ctx context.Context, cl client.Reader, release *migrav1.MigraineRelease) (string, error) {
	if release.Spec.DeployIDFrom == nil {
		return "", nil
	}

	ref := release.Spec.DeployIDFrom.ConfigMapKeyRef

	var cm corev1.ConfigMap
	if err := cl.Get(ctx, types.NamespacedName{
		Name:      ref.Name,
		Namespace: release.Namespace,
	}, &cm); err != nil {
		return "", fmt.Errorf("failed to get deployId ConfigMap %s: %w", ref.Name, err)
	}

	val, ok := cm.Data[ref.Key]
	if !ok || val == "" {
		return "", fmt.Errorf("deployId value is empty or missing in ConfigMap %q key %q", ref.Name, ref.Key)
	}

	return val, nil
}

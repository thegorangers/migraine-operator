package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// migrationJobName returns a deterministic Job name for (release, tag, migrationTag, migrationsHash, deployId).
// Deterministic names let concurrent reconciles converge on the same Job via AlreadyExists,
// preventing the race where a stale client cache causes multiple Create() calls per deploy.
// deployId is a per-deploy nonce (e.g. CI pipeline+job ID); it ensures a retry of a prior deploy
// produces a distinct Job name so the operator re-runs the migration instead of adopting a stale
// completed Job with the same (tag, migrationTag, migrationsHash).
func migrationJobName(releaseName, tag, migrationTag, migrationsHash, deployId string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s", tag, migrationTag, migrationsHash, deployId)
	short := hex.EncodeToString(h.Sum(nil))[:10]

	prefix := fmt.Sprintf("%s-migrate-", releaseName)
	const maxLen = 63
	if len(prefix)+len(short) > maxLen {
		prefix = prefix[:maxLen-len(short)]
	}
	return prefix + short
}

// defaultJobTTL is the fallback TTL applied when MigraineRelease.spec.jobTTLSecondsAfterFinished
// is nil. Matches the kubebuilder default on the CRD field. 24h is long enough for an operator
// to inspect a failed Job's logs but short enough that history doesn't pile up across deploys.
const defaultJobTTL int32 = 86400

func buildMigrationJob(release *migrav1alpha1.MigraineRelease, migrationTag, jobName string) *batchv1.Job {
	backoffLimit := int32(0)

	ttl := defaultJobTTL
	if release.Spec.JobTTLSecondsAfterFinished != nil {
		ttl = *release.Spec.JobTTLSecondsAfterFinished
	}

	var initContainers []corev1.Container
	var volumes []corev1.Volume
	migrationsMount := corev1.VolumeMount{Name: "migrations", MountPath: "/work/migrations"}

	if release.Spec.Source.ConfigMapRef != nil {
		// ConfigMap mode: CI stores a base64-encoded tar of the migrations directory
		// in the "migrations.tar.b64" key. An initContainer decodes and extracts it.
		volumes = []corev1.Volume{
			{
				Name: "migrations-raw",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: release.Spec.Source.ConfigMapRef.Name,
						},
					},
				},
			},
			{
				Name: "migrations",
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			},
		}
		initContainers = []corev1.Container{{
			Name:    "untar-migrations",
			Image:   "busybox:1.37",
			Command: []string{"sh", "-c", "base64 -d /raw/migrations.tar.b64 | tar -xf - -C /work/migrations && chmod -R 777 /work/migrations"},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "migrations-raw", MountPath: "/raw", ReadOnly: true},
				migrationsMount,
			},
		}}
	} else {
		// Image mode: initContainer copies migrations from app image.
		sourcePath := release.Spec.Source.Path
		if sourcePath == "" {
			sourcePath = "/migrations"
		}
		appImage := fmt.Sprintf("%s:%s", release.Spec.Source.Image, release.Spec.Tag)

		initContainers = []corev1.Container{{
			Name:         "copy-migrations",
			Image:        appImage,
			Command:      []string{"cp", "-r", sourcePath, "/work/migrations"},
			VolumeMounts: []corev1.VolumeMount{migrationsMount},
		}}
		volumes = []corev1.Volume{{
			Name: "migrations",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		}}
	}

	// Convert imagePullSecrets.
	pullSecrets := make([]corev1.LocalObjectReference, 0, len(release.Spec.ImagePullSecrets))
	for _, name := range release.Spec.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: name})
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: release.Namespace,
			Labels: map[string]string{
				"migraine.thegorangers.com/release": release.Name,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1alpha1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptrBool(true),
			}},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:    corev1.RestartPolicyNever,
					ImagePullSecrets: pullSecrets,
					InitContainers:   initContainers,
					Containers: []corev1.Container{{
						Name:  "migraine",
						Image: release.Spec.MigraineImage,
						Args:  buildMigraineArgs(migrationTag),
						Env: []corev1.EnvVar{{
							Name: "MIGRAINE_DSN",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: release.Spec.DSN.SecretRef.Name,
									},
									Key: release.Spec.DSN.SecretRef.Key,
								},
							},
						}},
						VolumeMounts: []corev1.VolumeMount{migrationsMount},
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

func buildMigraineArgs(migrationTag string) []string {
	args := []string{"apply", "--yes", "-d", "/work/migrations"}
	if migrationTag != "" {
		args = append(args, "--tag", migrationTag)
	}
	return args
}

func ptrBool(b bool) *bool {
	return &b
}

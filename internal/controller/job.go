package controller

import (
	"fmt"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func buildMigrationJob(release *migrav1alpha1.MigraineRelease) *batchv1.Job {
	backoffLimit := int32(0)

	sourcePath := release.Spec.Source.Path
	if sourcePath == "" {
		sourcePath = "/migrations"
	}

	appImage := fmt.Sprintf("%s:%s", release.Spec.Source.Image, release.Spec.Tag)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-migrate-", release.Name),
			Namespace:    release.Namespace,
			Labels: map[string]string{
				"migraine.thegorangers.com/release": release.Name,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: migrav1alpha1.GroupVersion.String(),
					Kind:       "MigraineRelease",
					Name:       release.Name,
					UID:        release.UID,
					Controller: ptrBool(true),
				},
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{
						{
							Name:    "copy-migrations",
							Image:   appImage,
							Command: []string{"cp", "-r", sourcePath, "/work/migrations"},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "migrations", MountPath: "/work/migrations"},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name:  "migraine",
							Image: release.Spec.MigraineImage,
							Args:  []string{"apply", "--yes", "-d", "/work/migrations", "--tag", release.Spec.Tag},
							Env: []corev1.EnvVar{
								{
									Name: "MIGRAINE_DSN",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{
												Name: release.Spec.DSN.SecretRef.Name,
											},
											Key: release.Spec.DSN.SecretRef.Key,
										},
									},
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "migrations", MountPath: "/work/migrations"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "migrations",
							VolumeSource: corev1.VolumeSource{
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						},
					},
				},
			},
		},
	}
}

func ptrBool(b bool) *bool {
	return &b
}

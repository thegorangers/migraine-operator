//go:build e2e

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	postgresImage      = "postgres:16-alpine"
	postgresAppName    = "postgres"
	postgresDatabase   = "migraine"
	postgresUser       = "migraine"
	dsnSecretKey       = "dsn"
	postgresPGPassPath = "/tmp/.pgpass"
	postgresReadyWait  = 180 * time.Second
)

// InstallPostgreSQL creates a throwaway PostgreSQL instance in namespace with
// a readiness/liveness health check, writes a .pgpass file for diagnostic
// psql queries, and returns the name of a unique Secret holding the DSN.
func InstallPostgreSQL(ctx context.Context, namespace string) (string, error) {
	password, err := randomHex(24)
	if err != nil {
		return "", fmt.Errorf("generate postgres password: %w", err)
	}

	if err := createPostgresResources(ctx, namespace, password); err != nil {
		return "", err
	}

	if err := waitForPostgresPod(ctx, namespace); err != nil {
		return "", fmt.Errorf("wait for PostgreSQL pod: %w", err)
	}

	pgpass := fmt.Sprintf("127.0.0.1:5432:%s:%s:%s\n", postgresDatabase, postgresUser, password)
	passCmd := exec.CommandContext(ctx, "kubectl", "exec", "-i", "deploy/"+postgresAppName,
		"-n", namespace, "--", "sh", "-c", "umask 077 && cat > "+postgresPGPassPath)
	passCmd.Stdin = bytes.NewBufferString(pgpass)
	if _, err := runCommand(passCmd); err != nil {
		return "", fmt.Errorf("write postgres .pgpass: %w", err)
	}

	dsnSecretName, err := randomHexName("migraine-dsn")
	if err != nil {
		return "", err
	}
	dsn := fmt.Sprintf("postgres://%s:%s@%s.%s.svc.cluster.local:5432/%s?sslmode=disable",
		postgresUser, password, postgresAppName, namespace, postgresDatabase)
	registerSecret(dsn)
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsnSecretName,
			Namespace: namespace,
			Labels:    map[string]string{"migraine.gorangers.dev/e2e-postgres": postgresAppName},
		},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{dsnSecretKey: dsn},
	}
	if err := applyK8sObject(ctx, namespace, secret); err != nil {
		return "", fmt.Errorf("create DSN secret: %w", err)
	}

	return dsnSecretName, nil
}

// waitForPostgresPod tolerates the brief window right after Deployment creation
// where the ReplicaSet has not yet created the Pod: a single immediate
// `kubectl wait` fails with "no matching resources found" instead of waiting.
func waitForPostgresPod(ctx context.Context, namespace string) error {
	deadline := time.Now().Add(60 * time.Second)
	for {
		_, err := runKubectl(ctx, "wait", "--for=condition=ready", "pod",
			"-l", "app="+postgresAppName, "-n", namespace, "--timeout="+postgresReadyWait.String())
		if err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "no matching resources found") || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func createPostgresResources(ctx context.Context, namespace, password string) error {
	authSecret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "postgres-auth", Namespace: namespace},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{"password": password},
	}
	if err := applyK8sObject(ctx, namespace, authSecret); err != nil {
		return err
	}

	labels := map[string]string{"app": postgresAppName}
	runAsUser := int64(70)
	pgService := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: postgresAppName, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{{
				Name: "postgres", Port: 5432, TargetPort: intstr.FromInt(5432),
			}},
		},
	}
	if err := applyK8sObject(ctx, namespace, pgService); err != nil {
		return err
	}

	pgDeployment := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name: postgresAppName, Namespace: namespace, Labels: labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To(runAsUser),
						RunAsGroup:     ptr.To(runAsUser),
						FSGroup:        ptr.To(runAsUser),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  postgresAppName,
						Image: postgresImage,
						Ports: []corev1.ContainerPort{{Name: "postgres", ContainerPort: 5432}},
						Env: []corev1.EnvVar{
							{Name: "POSTGRES_USER", Value: postgresUser},
							{Name: "POSTGRES_DB", Value: postgresDatabase},
							{Name: "PGDATA", Value: "/var/lib/postgresql/data/pgdata"},
							{
								Name: "POSTGRES_PASSWORD",
								ValueFrom: &corev1.EnvVarSource{
									SecretKeyRef: &corev1.SecretKeySelector{
										LocalObjectReference: corev1.LocalObjectReference{Name: "postgres-auth"},
										Key:                  "password",
									},
								},
							},
						},
						ReadinessProbe: postgresProbe(10),
						LivenessProbe:  postgresProbe(30),
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("50m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "pgdata", MountPath: "/var/lib/postgresql/data"},
							{Name: "run", MountPath: "/var/run/postgresql"},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "pgdata", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "run", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
	return applyK8sObject(ctx, namespace, pgDeployment)
}

func postgresProbe(initialDelay int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"pg_isready", "-h", "127.0.0.1", "-U", postgresUser, "-d", postgresDatabase},
			},
		},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       5,
		TimeoutSeconds:      3,
		FailureThreshold:    20,
	}
}

func applyK8sObject(ctx context.Context, namespace string, obj runtime.Object) error {
	payload, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal object: %w", err)
	}
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "-n", namespace, "-f", "-")
	cmd.Stdin = bytes.NewReader(payload)
	if _, err := runCommand(cmd); err != nil {
		return err
	}
	return nil
}

// queryPostgres runs a read-only SQL query inside the PostgreSQL pod and
// returns the unaligned, tuples-only output.
func queryPostgres(ctx context.Context, namespace, sql string) (string, error) {
	out, err := runKubectl(ctx, "exec", "deploy/"+postgresAppName, "-n", namespace, "--",
		"env", "PGPASSFILE="+postgresPGPassPath,
		"psql", "-h", "127.0.0.1", "-U", postgresUser, "-d", postgresDatabase,
		"-v", "ON_ERROR_STOP=1", "-At", "-c", sql)
	if err != nil {
		return "", fmt.Errorf("psql query failed: %w", err)
	}
	return out, nil
}

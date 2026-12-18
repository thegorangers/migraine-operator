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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/onsi/gomega"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/test/utils"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	faultProxyImage    = "migraine-e2e-faultproxy:v1"
	faultProxyApp      = "postgres-proxy"
	faultProxyCtrlPort = 8080
	cliContainerName   = "migraine"
)

type repairMarker struct {
	ID        uuid.UUID
	Direction string
	Name      string
	Tag       string
}

type proxyStatus struct {
	Mode      string `json:"mode"`
	Needle    string `json:"needle"`
	Armed     bool   `json:"armed"`
	Triggered bool   `json:"triggered"`
}

// installPGFaultProxy deploys a test-only TCP proxy in front of PostgreSQL,
// writes a DSN Secret pointing at the proxy Service, and returns the Secret
// name plus a local HTTP control URL (via port-forward).
func installPGFaultProxy(ctx context.Context, namespace, baseDSNSecret string) (string, string, func(), error) {
	if err := ensureFaultProxyImage(ctx); err != nil {
		return "", "", nil, err
	}
	rawDSN, err := runKubectl(ctx, kubectlGet, "secret", baseDSNSecret, "-n", namespace,
		"-o", "jsonpath={.data."+migraineDSNKey+"}")
	if err != nil {
		return "", "", nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(rawDSN)
	if err != nil {
		return "", "", nil, err
	}
	proxyDSN := strings.Replace(string(decoded),
		postgresAppName+"."+namespace+".svc.cluster.local",
		faultProxyApp+"."+namespace+".svc.cluster.local", 1)
	registerSecret(proxyDSN)

	proxySecret, err := randomHexName("migraine-dsn-proxy")
	if err != nil {
		return "", "", nil, err
	}
	if err := applyK8sObject(ctx, namespace, &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: proxySecret, Namespace: namespace,
			Labels: map[string]string{"migraine.gorangers.dev/e2e-postgres": faultProxyApp},
		},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{migraineDSNKey: proxyDSN},
	}); err != nil {
		return "", "", nil, err
	}

	if err := createFaultProxyWorkload(ctx, namespace); err != nil {
		return "", "", nil, err
	}
	if _, err := runKubectl(ctx, "wait", "--for=condition=Available",
		"deployment/"+faultProxyApp, "-n", namespace, "--timeout=120s"); err != nil {
		return "", "", nil, fmt.Errorf("wait for fault proxy: %w", err)
	}

	port := freeLocalPort()
	pfCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pfCtx, "kubectl", "port-forward", "svc/"+faultProxyApp,
		"-n", namespace, "--address=127.0.0.1", fmt.Sprintf("%d:%d", port, faultProxyCtrlPort))
	var pfOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &pfOut, &pfOut
	if err := cmd.Start(); err != nil {
		cancel()
		return "", "", nil, err
	}
	stop := func() {
		cancel()
		_ = cmd.Wait()
	}
	controlURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, getErr := http.Get(controlURL + "/healthz") //nolint:noctx // local port-forward readiness probe
		if getErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return proxySecret, controlURL, stop, nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	stop()
	return "", "", nil, fmt.Errorf("fault proxy control endpoint not ready: %s", pfOut.String())
}

func ensureFaultProxyImage(ctx context.Context) error {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		return fmt.Errorf("resolve fault proxy source path")
	}
	tmpDir, err := os.MkdirTemp("", "migraine-faultproxy-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	srcPkg := filepath.Join(filepath.Dir(thisFile), "testdata", "faultproxy")
	buildBin := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w",
		"-o", filepath.Join(tmpDir, "faultproxy"), srcPkg)
	buildBin.Env = append(os.Environ(), "CGO_ENABLED=0")
	if _, err := runCommand(buildBin); err != nil {
		return fmt.Errorf("build fault proxy binary: %w", err)
	}
	dockerfile := "FROM alpine:3.21\n" +
		"COPY faultproxy /usr/local/bin/faultproxy\n" +
		"USER 65532:65532\n" +
		"ENTRYPOINT [\"/usr/local/bin/faultproxy\"]\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	if _, err := runCommand(exec.CommandContext(ctx, "docker", "build", "-q",
		"-t", faultProxyImage, tmpDir)); err != nil {
		return fmt.Errorf("package fault proxy image: %w", err)
	}
	return utils.LoadImageToKindClusterWithName(faultProxyImage)
}

func createFaultProxyWorkload(ctx context.Context, namespace string) error {
	labels := map[string]string{"app": faultProxyApp}
	upstream := fmt.Sprintf("%s.%s.svc.cluster.local:5432", postgresAppName, namespace)
	deploy := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: faultProxyApp, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To[int64](65532),
						RunAsGroup:     ptr.To[int64](65532),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "proxy",
						Image: faultProxyImage,
						Env:   []corev1.EnvVar{{Name: "UPSTREAM_ADDR", Value: upstream}},
						Ports: []corev1.ContainerPort{
							{ContainerPort: 5432}, {ContainerPort: faultProxyCtrlPort},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
								Path: "/healthz", Port: intstr.FromInt(faultProxyCtrlPort),
							}},
							PeriodSeconds: 2,
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("16Mi"),
							},
						},
						SecurityContext: hardenedTestContainerContext(),
					}},
				},
			},
		},
	}
	if err := applyK8sObject(ctx, namespace, deploy); err != nil {
		return err
	}
	return applyK8sObject(ctx, namespace, &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: faultProxyApp, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{Name: "postgres", Port: 5432, TargetPort: intstr.FromInt(5432)},
				{Name: "control", Port: faultProxyCtrlPort, TargetPort: intstr.FromInt(faultProxyCtrlPort)},
			},
		},
	})
}

func hardenedTestContainerContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func armPGProxyFault(ctx context.Context, controlURL, mode, needle string) error {
	u := fmt.Sprintf("%s/arm?mode=%s&needle=%s", controlURL, mode, url.QueryEscape(needle))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("arm fault proxy returned %d", resp.StatusCode)
	}
	return nil
}

func waitForPGProxyFault(ctx context.Context, controlURL string) error {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, controlURL+"/status", nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var st proxyStatus
			decodeErr := json.NewDecoder(resp.Body).Decode(&st)
			_ = resp.Body.Close()
			if decodeErr == nil && st.Triggered {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("fault proxy did not trigger within 2m")
}

// runMigraineCLIJob runs a one-off restricted-PSA Job with the pinned migraine
// image (e.g. `repair list` or `repair resolve`) and returns its raw logs.
func runMigraineCLIJob(
	ctx context.Context, namespace, name, cliImage, dsnSecret string, args ...string,
) (string, error) {
	job := &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To[int32](0),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To[int64](65532),
						RunAsGroup:     ptr.To[int64](65532),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  cliContainerName,
						Image: cliImage,
						Args:  args,
						Env: []corev1.EnvVar{{
							Name: "MIGRAINE_DSN",
							ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: dsnSecret},
								Key:                  migraineDSNKey,
							}},
						}},
						SecurityContext: hardenedTestContainerContext(),
					}},
				},
			},
		},
	}
	if err := applyK8sObject(ctx, namespace, job); err != nil {
		return "", err
	}
	defer func() {
		_, _ = runKubectl(ctx, "delete", "job", name, "-n", namespace, "--ignore-not-found", "--wait=false")
	}()

	if _, err := runKubectl(ctx, "wait", "--for=condition=Complete", "job/"+name,
		"-n", namespace, "--timeout=90s"); err != nil {
		if _, failErr := runKubectl(ctx, "wait", "--for=condition=Failed", "job/"+name,
			"-n", namespace, "--timeout=30s"); failErr != nil {
			return "", fmt.Errorf("wait for CLI job %s: %w", name, err)
		}
	}
	logs, err := jobContainerLogs(ctx, namespace, name)
	if err != nil {
		return "", fmt.Errorf("read CLI job %s logs: %w", name, err)
	}
	return logs, nil
}

// parseRepairList parses the tab-separated output of `migraine repair list`.
func parseRepairList(logs string) ([]repairMarker, error) {
	trimmed := strings.TrimSpace(logs)
	if strings.Contains(trimmed, "No unresolved repair operations.") {
		return nil, nil
	}
	lines := strings.Split(trimmed, "\n")
	var out []repairMarker
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "up" && fields[1] != "down" {
			continue
		}
		id, err := uuid.Parse(fields[0])
		if err != nil {
			return nil, fmt.Errorf("invalid repair marker UUID %q: %w", fields[0], err)
		}
		out = append(out, repairMarker{
			ID: id, Direction: fields[1], Name: fields[2], Tag: fields[3],
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no repair markers parsed from repair list output: %q", logs)
	}
	return out, nil
}

func extractPasswordFromSecret(ctx context.Context, g gomega.Gomega, ns, secretName string) string {
	raw, err := runKubectl(ctx, kubectlGet, "secret", secretName, "-n", ns,
		"-o", "jsonpath={.data."+migraineDSNKey+"}")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	decoded, err := base64.StdEncoding.DecodeString(raw)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	pw := extractPassword(string(decoded))
	g.Expect(pw).NotTo(gomega.BeEmpty())
	return pw
}

// waitForReleaseFailure waits until a NEW attempt (different Job UID than
// prevJobUID) reaches PhaseFailed and returns the release and raw job logs.
// Comparing UIDs rather than names handles deterministic Job-name reuse.
func waitForReleaseFailure(
	ctx context.Context, g gomega.Gomega, ns, name, prevJobUID string,
) (*v1.MigraineRelease, string) {
	deadline := time.Now().Add(3 * time.Minute)
	var current *v1.MigraineRelease
	for time.Now().Before(deadline) {
		var err error
		current, err = getWorkflowRelease(ctx, ns, name)
		if err == nil && current.Status.Attempt != nil &&
			current.Status.Attempt.JobUID != "" && string(current.Status.Attempt.JobUID) != prevJobUID &&
			current.Status.Phase == v1.PhaseFailed {
			logs, logErr := jobContainerLogs(ctx, ns, current.Status.Attempt.JobName)
			g.Expect(logErr).NotTo(gomega.HaveOccurred())
			return current, logs
		}
		select {
		case <-ctx.Done():
			g.Expect(ctx.Err()).NotTo(gomega.HaveOccurred())
			return current, ""
		case <-time.After(2 * time.Second):
		}
	}
	g.Expect(fmt.Errorf("release %s did not reach Failed for a fresh attempt after UID %s",
		name, prevJobUID)).NotTo(gomega.HaveOccurred(), collectHarnessDiagnostics(ctx, ns, name))
	return current, ""
}

// waitForFreshReleaseAppliedAfterJobDelete deletes the recorded failed Job so
// the operator's Failed-recovery path creates a fresh attempt with a new UID.
func waitForFreshReleaseAppliedAfterJobDelete(
	ctx context.Context, g gomega.Gomega, ns, name, failedJobName string,
) *v1.MigraineRelease {
	before, err := getWorkflowRelease(ctx, ns, name)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	var prevUID string
	if before.Status.Attempt != nil {
		prevUID = string(before.Status.Attempt.JobUID)
	}
	_, err = runKubectl(ctx, "delete", "job", failedJobName, "-n", ns, "--wait=true", "--timeout=60s")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return waitForReleaseAppliedWithNewUID(ctx, g, ns, name, prevUID)
}

func waitForReleaseAppliedWithNewUID(
	ctx context.Context, g gomega.Gomega, ns, name, prevJobUID string,
) *v1.MigraineRelease {
	deadline := time.Now().Add(3 * time.Minute)
	var current *v1.MigraineRelease
	var lastErr error
	for time.Now().Before(deadline) {
		current, lastErr = getWorkflowRelease(ctx, ns, name)
		if lastErr == nil && current.Status.Attempt != nil &&
			current.Status.Attempt.JobUID != "" && string(current.Status.Attempt.JobUID) != prevJobUID {
			if current.Status.Phase == v1.PhaseFailed {
				lastErr = formatReleaseFailure(name, current.Status.Conditions)
				g.Expect(sanitizeError(lastErr)).NotTo(gomega.HaveOccurred(),
					collectHarnessDiagnostics(ctx, ns, name))
				return current
			}
			if current.Status.Phase == v1.PhaseApplied {
				return current
			}
		}
		select {
		case <-ctx.Done():
			g.Expect(ctx.Err()).NotTo(gomega.HaveOccurred())
			return current
		case <-time.After(2 * time.Second):
		}
	}
	g.Expect(sanitizeError(lastErr)).NotTo(gomega.HaveOccurred(), collectHarnessDiagnostics(ctx, ns, name))
	return current
}

func scaleManagerTo(ctx context.Context, g gomega.Gomega, replicas int) {
	_, err := runKubectl(ctx, "scale", "deployment", "migraine-operator-controller-manager",
		"-n", namespace, fmt.Sprintf("--replicas=%d", replicas))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	waitForManagerReadyCount(ctx, g, replicas)
}

func waitForManagerReadyCount(ctx context.Context, g gomega.Gomega, want int) {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		out, err := runKubectl(ctx, kubectlGet, "pods", "-n", namespace,
			"-l", "control-plane=controller-manager",
			"-o", `jsonpath={range .items[?(@.status.phase=="Running")]}{.metadata.name}{"|"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`)
		if err == nil {
			ready := 0
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if strings.HasSuffix(line, "|True") {
					ready++
				}
			}
			if ready == want {
				return
			}
		}
		time.Sleep(2 * time.Second)
	}
	g.Expect(fmt.Errorf("manager did not reach %d ready replicas", want)).NotTo(gomega.HaveOccurred())
}

func currentLeaderPodName(ctx context.Context, g gomega.Gomega) string {
	var holder string
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		out, err := runKubectl(ctx, kubectlGet, "lease", "migraine-operator.gorangers.dev",
			"-n", namespace, "-o", "jsonpath={.spec.holderIdentity}")
		if err == nil && strings.TrimSpace(out) != "" {
			holder = strings.TrimSpace(out)
			break
		}
		time.Sleep(time.Second)
	}
	g.Expect(holder).NotTo(gomega.BeEmpty(), "leader Lease holderIdentity not set")
	podName, _, _ := strings.Cut(holder, "_")
	return podName
}

// waitForReleaseRunningWithJob waits until the release records an active
// attempt in PhaseRunning and returns it.
func waitForReleaseRunningWithJob(
	ctx context.Context, g gomega.Gomega, ns, name string,
) *v1.MigraineRelease {
	deadline := time.Now().Add(2 * time.Minute)
	var current *v1.MigraineRelease
	for time.Now().Before(deadline) {
		var err error
		current, err = getWorkflowRelease(ctx, ns, name)
		if err == nil && current.Status.Phase == v1.PhaseRunning &&
			current.Status.Attempt != nil && current.Status.Attempt.JobName != "" {
			return current
		}
		time.Sleep(500 * time.Millisecond)
	}
	g.Expect(fmt.Errorf("release %s did not enter Running", name)).NotTo(gomega.HaveOccurred(),
		collectHarnessDiagnostics(ctx, ns, name))
	return current
}

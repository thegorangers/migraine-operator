//go:build e2e
// +build e2e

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
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/thegorangers/migraine-operator/test/utils"
)

// namespace where the project is deployed in
const namespace = "migraine-operator-system"

// serviceAccountName created for the project
const serviceAccountName = "migraine-operator-controller-manager"

var _ = Describe("Manager", Ordered, func() {
	var controllerPodName string

	// Before running the tests, set up the environment by creating the namespace,
	// enforce the restricted security policy to the namespace, installing CRDs,
	// and deploying the controller.
	BeforeAll(func() {
		By("creating manager namespace")
		cmd := exec.Command("kubectl", "create", "ns", namespace)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling the namespace to enforce the restricted security policy")
		cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
			"pod-security.kubernetes.io/enforce=restricted")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("installing CRDs")
		cmd = exec.Command("make", "install")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller-manager")
		cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", managerImage))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")
	})

	// After all tests have been executed, clean up by undeploying the controller, uninstalling CRDs,
	// and deleting the namespace.
	AfterAll(func() {
		By("undeploying the controller-manager")
		cmd := exec.Command("make", "undeploy")
		_, _ = utils.Run(cmd)

		By("uninstalling CRDs")
		cmd = exec.Command("make", "uninstall")
		_, _ = utils.Run(cmd)

		By("removing manager namespace")
		cmd = exec.Command("kubectl", "delete", "ns", namespace)
		_, _ = utils.Run(cmd)
	})

	// After each test, check for failures and collect logs, events,
	// and pod descriptions for debugging.
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			By("Fetching controller manager pod logs")
			cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
			controllerLogs, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n %s", controllerLogs)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Controller logs: %s", err)
			}

			By("Fetching Kubernetes events")
			cmd = exec.Command("kubectl", "get", "events", "-n", namespace, "--sort-by=.lastTimestamp")
			eventsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Kubernetes events:\n%s", eventsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Kubernetes events: %s", err)
			}

			By("Fetching curl-metrics logs")
			cmd = exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
			metricsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Metrics logs:\n %s", metricsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get curl-metrics logs: %s", err)
			}

			By("Fetching controller manager pod description")
			cmd = exec.Command("kubectl", "describe", "pod", controllerPodName, "-n", namespace)
			podDescription, err := utils.Run(cmd)
			if err == nil {
				fmt.Println("Pod description:\n", podDescription)
			} else {
				fmt.Println("Failed to describe controller pod")
			}
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("Manager", func() {
		It("should run successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			verifyControllerUp := func(g Gomega) {
				// Get the name of the controller-manager pod
				cmd := exec.Command("kubectl", "get",
					"pods", "-l", "control-plane=controller-manager",
					"-o", "go-template={{ range .items }}"+
						"{{ if not .metadata.deletionTimestamp }}"+
						"{{ .metadata.name }}"+
						"{{ \"\\n\" }}{{ end }}{{ end }}",
					"-n", namespace,
				)

				podOutput, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
				podNames := utils.GetNonEmptyLines(podOutput)
				g.Expect(podNames).To(HaveLen(1), "expected 1 controller pod running")
				controllerPodName = podNames[0]
				g.Expect(controllerPodName).To(ContainSubstring("controller-manager"))

				// Validate the pod's status
				cmd = exec.Command("kubectl", "get",
					"pods", controllerPodName, "-o", "jsonpath={.status.phase}",
					"-n", namespace,
				)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Running"), "Incorrect controller-manager pod status")
			}
			Eventually(verifyControllerUp).Should(Succeed())
		})

		// Metrics endpoint is disabled (--metrics-bind-address=0) in production.
		// TLS metrics test removed — not applicable to this operator.

		It("should run hardened image and ConfigMap migration jobs under restricted PSA", func() {
			const (
				migraineImage   = "migraine-e2e-verifier:v1.0.0"
				sourceImage     = "migraine-e2e-source:v1.0.0"
				dsnSentinelPass = "e2e-sentinel-password"
			)

			By("building a local application image with /migrations/changelog.yml and a CLI verifier")
			buildDir, err := os.MkdirTemp("", "migraine-e2e-source-*")
			Expect(err).NotTo(HaveOccurred())
			defer os.RemoveAll(buildDir)

			changelog := "version: v0.0.1\nrevisions: []\n"
			Expect(os.MkdirAll(filepath.Join(buildDir, "migrations", "v0.0.1"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(buildDir, "migrations", "changelog.yml"),
				[]byte(changelog), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(buildDir, "migrations", "v0.0.1", "0001_init.up.sql"),
				[]byte("SELECT 1;\n"), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(buildDir, "migrations", "v0.0.1", "0001_init.down.sql"),
				[]byte("SELECT 1;\n"), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(buildDir, "verify.sh"), []byte(`#!/bin/sh
set -eu
uid=$(id -u)
[ "$uid" != "0" ] || { echo "expected non-root uid"; exit 1; }
[ "$*" = "apply --yes -d /work/migrations" ] || { echo "unexpected args: $*"; exit 1; }
[ ! -e /var/run/secrets/kubernetes.io/serviceaccount/token ] || { echo "serviceaccount token mounted"; exit 1; }
if (touch /rootfs-must-be-readonly) 2>/dev/null; then echo "root filesystem is writable"; exit 1; fi
[ -s /work/migrations/changelog.yml ] || { echo "missing /work/migrations/changelog.yml"; exit 1; }
[ ! -e /work/migrations/migrations/changelog.yml ] || { echo "catalogue nested under basename"; exit 1; }
echo "verified uid=$uid changelog=/work/migrations/changelog.yml"
`), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte(`FROM alpine:3.21
COPY migrations /migrations
COPY verify.sh /verify.sh
RUN chmod 0555 /verify.sh
ENTRYPOINT ["/verify.sh"]
`), 0o644)).To(Succeed())

			_, err = utils.Run(exec.Command("docker", "build", "-t", sourceImage, buildDir))
			Expect(err).NotTo(HaveOccurred(), "Failed to build source fixture image")
			_, err = utils.Run(exec.Command("docker", "tag", sourceImage, migraineImage))
			Expect(err).NotTo(HaveOccurred())
			Expect(utils.LoadImageToKindClusterWithName(sourceImage)).To(Succeed())
			Expect(utils.LoadImageToKindClusterWithName(migraineImage)).To(Succeed())
			// busybox:1.37 is pulled from Docker Hub by the cluster directly.

			By("creating a dummy DSN secret and a ConfigMap source archive")
			_, _ = utils.Run(exec.Command("kubectl", "delete", "secret", "e2e-dsn",
				"-n", namespace, "--ignore-not-found"))
			_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", "e2e-dsn",
				"-n", namespace,
				"--from-literal=dsn=postgres://migraine:"+dsnSentinelPass+"@127.0.0.1:5432/postgres?sslmode=disable"))
			Expect(err).NotTo(HaveOccurred())

			archiveB64 := buildCatalogueTarB64(GinkgoT(), changelog)
			_, _ = utils.Run(exec.Command("kubectl", "delete", "configmap", "e2e-migrations",
				"-n", namespace, "--ignore-not-found"))
			_, err = utils.Run(exec.Command("kubectl", "create", "configmap", "e2e-migrations",
				"-n", namespace, "--from-literal=migrations.tar.b64="+archiveB64))
			Expect(err).NotTo(HaveOccurred())

			By("creating image-source and ConfigMap-source MigraineReleases")
			manifest := fmt.Sprintf(`apiVersion: migraine.gorangers.dev/v1alpha1
kind: MigraineRelease
metadata:
  name: e2e-image
  namespace: %s
spec:
  tag: v1.0.0
  source:
    image: migraine-e2e-source
    path: /migrations
  migraineImage: %s
  dsn:
    secretRef:
      name: e2e-dsn
      key: dsn
---
apiVersion: migraine.gorangers.dev/v1alpha1
kind: MigraineRelease
metadata:
  name: e2e-configmap
  namespace: %s
spec:
  tag: v1.0.0
  source:
    configMapRef:
      name: e2e-migrations
  migraineImage: %s
  dsn:
    secretRef:
      name: e2e-dsn
      key: dsn
`, namespace, migraineImage, namespace, migraineImage)
			// The manager pod reports Running before the embedded webhook
			// server finishes certificate setup and accepts conversion calls,
			// so retry the idempotent apply until the webhook endpoint is up.
			Eventually(func() error {
				applyCmd := exec.Command("kubectl", "apply", "-f", "-")
				applyCmd.Stdin = bytes.NewBufferString(manifest)
				_, applyErr := utils.Run(applyCmd)
				return applyErr
			}, 1*time.Minute, 3*time.Second).Should(Succeed(), "Failed to create MigraineReleases")

			// Best-effort fallback so finalizers are cleared while the
			// controller is still running even if an assertion below fails.
			defer func() {
				_, _ = utils.Run(exec.Command("kubectl", "delete", "migrainerelease",
					"e2e-image", "e2e-configmap", "-n", namespace, "--wait=true", "--timeout=60s"))
			}()

			for _, tc := range []struct {
				release  string
				initName string
			}{
				{release: "e2e-image", initName: "copy-migrations"},
				{release: "e2e-configmap", initName: "untar-migrations"},
			} {
				By(fmt.Sprintf("verifying restricted-PSA admission and catalogue extraction for %s", tc.release))
				Eventually(func(g Gomega) {
					podName := singleJobPodName(g, tc.release)

					// Restricted PSA admitted the pod and the hardened fields
					// survived into the actual scheduled pod spec.
					specJSON := jsonpath(g, "pod", podName,
						"{.spec.automountServiceAccountToken}|{.spec.securityContext.seccompProfile.type}|"+
							"{.spec.securityContext.runAsNonRoot}|{.spec.securityContext.runAsUser}|"+
							"{.spec.securityContext.fsGroup}")
					g.Expect(specJSON).To(Equal("false|RuntimeDefault|true|1000|2000"))

					initName := jsonpath(g, "pod", podName, "{.spec.initContainers[0].name}")
					g.Expect(initName).To(Equal(tc.initName))
					initScript := jsonpath(g, "pod", podName, "{.spec.initContainers[0].command[2]}")
					if tc.initName == "copy-migrations" {
						g.Expect(initScript).To(Equal("/migrations/."))
					} else {
						g.Expect(initScript).To(ContainSubstring("tar -xf - -C /work/migrations"))
						g.Expect(initScript).To(ContainSubstring(
							"find /work/migrations -mindepth 1 -exec chmod u=rwX,go=rX {} +"))
						g.Expect(initScript).NotTo(ContainSubstring("777"))
					}

					// No pod was rejected or stuck on security configuration:
					// both the init container and the verifier main container
					// ran to completion as non-root with a read-only root FS.
					phase := jsonpath(g, "pod", podName, "{.status.phase}")
					initExit := jsonpath(g, "pod", podName,
						`{.status.initContainerStatuses[?(@.name=="`+tc.initName+`")].state.terminated.exitCode}`)
					mainExit := jsonpath(g, "pod", podName,
						`{.status.containerStatuses[?(@.name=="migraine")].state.terminated.exitCode}`)
					describe, _ := utils.Run(exec.Command("kubectl", "describe", "pod", podName, "-n", namespace))
					g.Expect(phase).To(Equal("Succeeded"), "job pod phase\n%s", describe)
					g.Expect(initExit).To(Equal("0"), "init container %s exit\n%s", tc.initName, describe)
					g.Expect(mainExit).To(Equal("0"), "main container exit\n%s", describe)

					logs, logErr := utils.Run(exec.Command("kubectl", "logs", podName,
						"-c", "migraine", "-n", namespace))
					g.Expect(logErr).NotTo(HaveOccurred())
					g.Expect(logs).To(ContainSubstring("verified uid=1000 changelog=/work/migrations/changelog.yml"))
					g.Expect(logs).NotTo(ContainSubstring(dsnSentinelPass))
				}, 2*time.Minute, 2*time.Second).Should(Succeed())

				// A completed Job transitions the release to Applied, and
				// status diagnostics never echo the DSN value.
				Eventually(func(g Gomega) {
					g.Expect(jsonpath(g, "migrainerelease", tc.release, "{.status.phase}")).To(Equal("Applied"))
				}).Should(Succeed())
				statusOut, statusErr := utils.Run(exec.Command("kubectl", "get", "migrainerelease",
					tc.release, "-n", namespace, "-o", "json"))
				Expect(statusErr).NotTo(HaveOccurred())
				Expect(statusOut).NotTo(ContainSubstring(dsnSentinelPass))
			}

			// Remove the releases while the controller is still running so it
			// clears their finalizers; otherwise AfterAll's undeploy blocks
			// waiting for the namespace to terminate.
			_, err = utils.Run(exec.Command("kubectl", "delete", "migrainerelease",
				"e2e-image", "e2e-configmap", "-n", namespace, "--wait=true", "--timeout=60s"))
			Expect(err).NotTo(HaveOccurred())
		})

		registerWebhookHARotationIt()
	})
})

// TestHarnessAppliesOneRevision is the joint Kind/PostgreSQL smoke test:
// it provisions an isolated PostgreSQL instance in a random-suffix namespace,
// deploys one real revision with the CLI built from MIGRAINE_CLI_ROOT, and
// verifies both the resulting schema and the migraine_revisions bookkeeping.
func TestHarnessAppliesOneRevision(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	const releaseName = "smoke"
	var harnessNS string
	// Collect diagnostics on ANY failure in this test (CLI pin/build,
	// PostgreSQL install, fixture apply, SQL, Events, or DSN assertions).
	defer func() {
		if t.Failed() {
			t.Logf("harness failure diagnostics:\n%s", reportHarnessFailure(ctx, harnessNS, releaseName))
		}
	}()

	t.Log("verifying the kubeconfig context belongs to the isolated Kind cluster")
	requireKindContext(g)

	t.Log("ensuring CRDs and the controller-manager are installed")
	ensureManagerForHarness(g)
	t.Cleanup(func() { cleanupManagerForHarness(g) })

	ns := createHarnessNamespace(g, "harness")
	harnessNS = ns
	t.Cleanup(func() { cleanupHarnessNamespace(g, ns) })
	ctx = WithNamespace(ctx, ns)

	t.Log("building and loading the real migraine CLI image")
	cliImage := configuredMigraineImage()
	g.Expect(LoadMigrationImage(ctx, cliImage)).To(Succeed())

	t.Log("installing PostgreSQL and a unique DSN Secret")
	dsnSecretName, err := InstallPostgreSQL(ctx, ns)
	g.Expect(err).NotTo(HaveOccurred())

	t.Log("creating the migration ConfigMap from testdata/migrations")
	archiveB64, err := buildTestdataCatalogueTarB64()
	g.Expect(err).NotTo(HaveOccurred())
	_, err = runKubectl(ctx, "create", "configmap", "smoke-migrations",
		"-n", ns, "--from-literal=migrations.tar.b64="+archiveB64)
	g.Expect(err).NotTo(HaveOccurred())

	t.Log("deploying a MigraineRelease for one revision")
	release := NewMigraineRelease(Fixture{
		Namespace:     ns,
		Name:          releaseName,
		Tag:           "v1.0.0",
		DSNSecretName: dsnSecretName,
		ConfigMapName: "smoke-migrations",
		MigraineImage: cliImage,
	})
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())

	t.Log("waiting for the release to reach Applied")
	waitForReleaseApplied(ctx, g, ns, release.Name)

	t.Log("checking real events.k8s.io migration Events were recorded")
	assertMigrationEventsRecorded(ctx, g, ns, release.Name)

	t.Log("checking the actual PostgreSQL schema and migraine_revisions")
	assertTableExists(ctx, g, ns, "widgets")
	revisions, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(revisions).To(HaveLen(1))
	g.Expect(revisions[0].Name).To(Equal("0001_create_widgets"))
	g.Expect(revisions[0].Tag).To(Equal("v1.0.0"))
	g.Expect(revisions[0].Checksum).NotTo(BeEmpty())
	g.Expect(revisions[0].DownSQL).To(ContainSubstring("DROP TABLE widgets"))
	g.Expect(revisions[0].DeletedAt).To(BeNil())

	t.Log("checking raw status, migration logs, Events and operator logs do not leak the DSN")
	assertNoDSNLeak(ctx, g, ns, release.Name, dsnSecretName)
}

// singleJobPodName returns the single pod owned by the release's migration
// Job. Job metadata labels are not copied onto pods by Kubernetes, so look up
// the Job by the release label and then the pod by its job-name label.
func singleJobPodName(g Gomega, releaseName string) string {
	jobOut, err := utils.Run(exec.Command("kubectl", "get", "jobs", "-n", namespace,
		"-l", "migraine.gorangers.dev/release="+releaseName,
		"-o", "jsonpath={.items[*].metadata.name}"))
	g.Expect(err).NotTo(HaveOccurred())
	jobs := utils.GetNonEmptyLines(jobOut)
	g.Expect(jobs).To(HaveLen(1))

	for _, label := range []string{"batch.kubernetes.io/job-name", "job-name"} {
		out, podErr := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
			"-l", label+"="+jobs[0],
			"-o", "jsonpath={.items[*].metadata.name}"))
		if podErr == nil {
			if names := utils.GetNonEmptyLines(out); len(names) == 1 {
				return names[0]
			}
		}
	}
	g.Expect(false).To(BeTrue(), "expected one pod for migration job %s", jobs[0])
	return ""
}

func jsonpath(g Gomega, kind, name, path string) string {
	out, err := utils.Run(exec.Command("kubectl", "get", kind, name, "-n", namespace,
		"-o", "jsonpath="+path))
	g.Expect(err).NotTo(HaveOccurred())
	return out
}

// buildCatalogueTarB64 produces the base64-encoded tar CI stores in
// ConfigMap.Data["migrations.tar.b64"], with changelog.yml at the tar root.
func buildCatalogueTarB64(t GinkgoTInterface, changelog string) string {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range map[string]string{
		"./changelog.yml":             changelog,
		"./v0.0.1/0001_init.up.sql":   "SELECT 1;\n",
		"./v0.0.1/0001_init.down.sql": "SELECT 1;\n",
	} {
		Expect(tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(body)),
		})).To(Succeed())
		_, err := tw.Write([]byte(body))
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(tw.Close()).To(Succeed())

	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

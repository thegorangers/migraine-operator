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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/test/utils"
)

const (
	previousVersion    = "v1.6.0"
	previousImage      = "example.com/migraine-operator:v1.6.0"
	upgradeSlowImage   = "migraine-upgrade-slow:v0.0.1"
	upgradeFastImage   = "migraine-upgrade-fast:v0.0.1"
	upgradeFailImage   = "migraine-upgrade-fail:v1.0.0"
	migrationFinalizer = "migraine.gorangers.dev/migration-protection"
)

type releaseSnapshot struct {
	UID        string         `json:"uid"`
	Generation int64          `json:"generation"`
	Finalizers []string       `json:"finalizers"`
	Spec       map[string]any `json:"spec"`
	Status     map[string]any `json:"status"`
	JobName    string         `json:"jobName"`
	JobUID     string         `json:"jobUID"`
	JobOwnerGV string         `json:"jobOwnerAPIVersion"`
}

// Upgrade from the supported previous release (v1.6.0) must preserve served
// v1alpha1/v1beta1 objects, their UIDs/finalizers/spec/status, and keep an
// in-flight migration Job running until the new v1 controller observes it.
var _ = Describe("Upgrade from v1.6.0", Ordered, func() {
	var (
		workDir     string
		alphaBefore releaseSnapshot
		betaBefore  releaseSnapshot
	)

	BeforeAll(func() {
		By("cleaning any leftover operator installation before installing " + previousVersion)
		_, _ = utils.Run(exec.Command("make", "undeploy"))
		_, _ = utils.Run(exec.Command("make", "uninstall"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "crd", "migrainereleases.migraine.gorangers.dev",
			"--ignore-not-found", "--wait=true", "--timeout=60s"))
		rotateKubectlDiscoveryCache(NewGomega(Fail))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", namespace,
			"--ignore-not-found", "--wait=true", "--timeout=120s"))
		_, err := utils.Run(exec.Command("kubectl", "wait", "--for=condition=Ready", "node", "--all", "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred(), "Kind node did not become Ready")

		By("extracting the " + previousVersion + " source archive")
		// Prefix with "_" so Go's ./... package pattern (and controller-gen)
		// ignores the extracted v1.6.0 module even if a prior run aborted.
		workDir, err = os.MkdirTemp("", "_migraine-upgrade-e2e-*")
		Expect(err).NotTo(HaveOccurred())

		srcDir := filepath.Join(workDir, "src")
		Expect(os.MkdirAll(srcDir, 0o755)).To(Succeed())
		archiveCmd := exec.Command("git", "archive", previousVersion)
		tarCmd := exec.Command("tar", "-xf", "-", "-C", srcDir)
		pipe, err := archiveCmd.StdoutPipe()
		Expect(err).NotTo(HaveOccurred())
		tarCmd.Stdin = pipe
		Expect(archiveCmd.Start()).To(Succeed())
		Expect(tarCmd.Start()).To(Succeed())
		Expect(archiveCmd.Wait()).To(Succeed())
		Expect(tarCmd.Wait()).To(Succeed())

		By("building the " + previousVersion + " manager image from the local git tag")
		dockerCtx := filepath.Join(workDir, "docker")
		Expect(os.MkdirAll(dockerCtx, 0o755)).To(Succeed())
		managerBin := filepath.Join(dockerCtx, "manager")
		buildCmd := exec.Command("go", "build", "-o", managerBin, "./cmd")
		buildCmd.Dir = srcDir
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
		out, err := buildCmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "Failed to build %s manager binary: %s", previousVersion, out)
		// Drop the extracted Go sources so controller-gen paths="./..." never
		// picks up pre-v1 webhook markers from inside the repository tree;
		// only config/ is needed for the kustomize install below.
		for _, goPath := range []string{"api", "cmd", "internal", "go.mod", "go.sum"} {
			Expect(os.RemoveAll(filepath.Join(srcDir, goPath))).To(Succeed())
		}

		Expect(os.WriteFile(filepath.Join(dockerCtx, "Dockerfile"), []byte(`FROM gcr.io/distroless/static:nonroot
COPY manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
`), 0o644)).To(Succeed())
		_, err = utils.Run(exec.Command("docker", "build", "-t", previousImage, dockerCtx))
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.LoadImageToKindClusterWithName(previousImage)).To(Succeed())

		By("building slow and failing migration fixture images")
		fixturesDir := filepath.Join(workDir, "fixtures")
		Expect(os.MkdirAll(fixturesDir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fixturesDir, "slow.sh"), []byte(`#!/bin/sh
set -eu
[ -s /work/migrations/changelog.yml ] || { echo "missing changelog"; exit 1; }
# Wait for the test to verify the original Job across the storage upgrade.
trap 'echo "slow migration finished"; exit 0' USR1
echo "waiting for upgrade test signal"
while true; do sleep 1; done
`), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fixturesDir, "fail.sh"), []byte("#!/bin/sh\necho 'intentional migration failure'\nexit 1\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fixturesDir, "Dockerfile"), []byte(`FROM alpine:3.21
COPY migrations /migrations
RUN cp -r /migrations /custom-migrations
COPY slow.sh /slow.sh
COPY fail.sh /fail.sh
RUN chmod 0555 /slow.sh /fail.sh
ENTRYPOINT ["/slow.sh"]
`), 0o644)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(fixturesDir, "migrations"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fixturesDir, "migrations", "changelog.yml"),
			[]byte("version: v0.0.1\nrevisions: []\n"), 0o644)).To(Succeed())
		_, err = utils.Run(exec.Command("docker", "build", "-t", upgradeSlowImage, fixturesDir))
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.LoadImageToKindClusterWithName(upgradeSlowImage)).To(Succeed())

		fastCtx := filepath.Join(workDir, "fast-docker")
		Expect(os.MkdirAll(fastCtx, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fastCtx, "Dockerfile"), []byte("FROM "+upgradeSlowImage+"\nENTRYPOINT [\"/bin/true\"]\n"), 0o644)).To(Succeed())
		_, err = utils.Run(exec.Command("docker", "build", "-t", upgradeFastImage, fastCtx))
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.LoadImageToKindClusterWithName(upgradeFastImage)).To(Succeed())

		failCtx := filepath.Join(workDir, "fail-docker")
		Expect(os.MkdirAll(failCtx, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(failCtx, "Dockerfile"), []byte("FROM "+upgradeSlowImage+"\nENTRYPOINT [\"/fail.sh\"]\n"), 0o644)).To(Succeed())
		_, err = utils.Run(exec.Command("docker", "build", "-t", upgradeFailImage, failCtx))
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.LoadImageToKindClusterWithName(upgradeFailImage)).To(Succeed())

		By("creating manager namespace and installing " + previousVersion + " CRDs and controller")
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", namespace))
		Expect(err).NotTo(HaveOccurred())
		// Note: v1.6.0 predates the restricted-PSA migration pod securityContext
		// (added in this release), so the upgrade namespace starts unlabeled;
		// restricted-PSA admission for candidate pods is covered in e2e_test.go.

		kustomize := filepath.Join(projectRoot(), "bin", "kustomize")
		installCRDs := exec.Command("bash", "-c",
			fmt.Sprintf("%q build %q | kubectl apply -f -", kustomize, filepath.Join(srcDir, "config", "crd")))
		_, err = utils.Run(installCRDs)
		Expect(err).NotTo(HaveOccurred())

		setImage := exec.Command("bash", "-c",
			fmt.Sprintf("cd %q && %q edit set image controller=%s", filepath.Join(srcDir, "config", "manager"), kustomize, previousImage))
		_, err = utils.Run(setImage)
		Expect(err).NotTo(HaveOccurred())
		deployPrev := exec.Command("bash", "-c",
			fmt.Sprintf("%q build %q | kubectl apply -f -", kustomize, filepath.Join(srcDir, "config", "default")))
		_, err = utils.Run(deployPrev)
		Expect(err).NotTo(HaveOccurred())

		waitManagerReady(previousImage)

		By("creating DSN Secret and migration source ConfigMap")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", "upgrade-dsn",
			"-n", namespace, "--from-literal=dsn=postgres://user:pass@127.0.0.1:5432/db?sslmode=disable"))
		Expect(err).NotTo(HaveOccurred())
		archiveB64 := buildCatalogueTarB64(GinkgoT(), "version: v0.0.1\nrevisions: []\n")
		_, err = utils.Run(exec.Command("kubectl", "create", "configmap", "upgrade-migrations",
			"-n", namespace, "--from-literal=migrations.tar.b64="+archiveB64))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "create", "configmap", "upgrade-tags",
			"-n", namespace, "--from-literal=migration=v0.0.1", "--from-literal=deploy=pipeline-7"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		By("removing upgrade test releases while candidate controller is running")
		for _, name := range []string{"upgrade-alpha", "upgrade-beta", "upgrade-failed"} {
			for attempt := 0; attempt < 10; attempt++ {
				_, err := utils.Run(exec.Command("kubectl", "--request-timeout=10s", "patch", "migrainerelease", name,
					"-n", namespace, "--type=merge", "-p", `{"metadata":{"finalizers":[]}}`))
				if err == nil {
					break
				}
				time.Sleep(2 * time.Second)
			}
			_, _ = utils.Run(exec.Command("kubectl", "--request-timeout=10s", "delete", "migrainerelease", name,
				"-n", namespace, "--ignore-not-found", "--wait=false"))
		}
		_, _ = utils.Run(exec.Command("make", "undeploy"))
		_, _ = utils.Run(exec.Command("make", "uninstall"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", namespace,
			"--ignore-not-found", "--wait=true", "--timeout=120s"))
		if workDir != "" {
			_ = os.RemoveAll(workDir)
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "get", "migrainereleases,jobs,pods", "-n", namespace))
			_, _ = fmt.Fprintf(GinkgoWriter, "Upgrade resources on failure:\n%s\n", out)
			for _, name := range []string{"upgrade-alpha", "upgrade-beta", "upgrade-failed"} {
				yml, _ := utils.Run(exec.Command("kubectl", "get", "migrainerelease", name, "-n", namespace, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "Release %s:\n%s\n", name, yml)
			}
			logs, _ := utils.Run(exec.Command("kubectl", "logs", "-n", namespace,
				"-l", "control-plane=controller-manager", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "Candidate controller logs:\n%s\n", logs)
		}
	})

	It("upgrades v1alpha1/v1beta1 resources and an active migration to the v1 hub without state loss", func() {
		By("creating a failed-history v1alpha1 release and a Running v1beta1 release on " + previousVersion)
		manifest := fmt.Sprintf(`apiVersion: migraine.gorangers.dev/v1alpha1
kind: MigraineRelease
metadata:
  name: upgrade-alpha
  namespace: %s
  annotations:
    upgrade-test: alpha-preserved
spec:
  tag: v0.0.1
  migrationTagFrom:
    configMapKeyRef:
      name: upgrade-tags
      key: migration
  deployIdFrom:
    configMapKeyRef:
      name: upgrade-tags
      key: deploy
  source:
    configMapRef:
      name: upgrade-migrations
  migraineImage: %s
  dsn:
    secretRef:
      name: upgrade-dsn
      key: dsn
  historyLimit: 0
  jobTTLSecondsAfterFinished: 3600
---
apiVersion: migraine.gorangers.dev/v1beta1
kind: MigraineRelease
metadata:
  name: upgrade-beta
  namespace: %s
  annotations:
    upgrade-test: beta-preserved
spec:
  tag: v0.0.1
  source:
    configMapRef:
      name: upgrade-migrations
  migraineImage: %s
  dsn:
    secretRef:
      name: upgrade-dsn
      key: dsn
  historyLimit: 3
  jobTTLSecondsAfterFinished: 1800
  jobResources:
    requests:
      cpu: 10m
      memory: 32Mi
---
apiVersion: migraine.gorangers.dev/v1alpha1
kind: MigraineRelease
metadata:
  name: upgrade-failed
  namespace: %s
  annotations:
    upgrade-test: failed-preserved
spec:
  tag: v0.0.1
  source:
    configMapRef:
      name: upgrade-migrations
  migraineImage: %s
  dsn:
    secretRef:
      name: upgrade-dsn
      key: dsn
  historyLimit: 2
`, namespace, upgradeFastImage, namespace, upgradeSlowImage, namespace, upgradeFastImage)

		Eventually(func() error {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = bytes.NewBufferString(manifest)
			_, applyErr := utils.Run(cmd)
			return applyErr
		}, time.Minute, 3*time.Second).Should(Succeed())

		// Wait for the active beta Job to exist via the native Batch API (no
		// conversion webhook in the polling path), then snapshot the pre-upgrade
		// state; the fixture waits for an explicit signal across the rollout.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "jobs", "-n", namespace,
				"-l", "migraine.gorangers.dev/release=upgrade-beta",
				"-o", "jsonpath={.items[0].metadata.name}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		// Let upgrade-failed apply v0.0.1 first so CurrentTag is recorded, then
		// move to v0.0.2 with the failing image (v1.6.0 ignores image-only edits
		// in its Applied no-op check). The candidate will replace the terminal
		// legacy Job once, record Attempt for v0.0.2, and hold in Failed.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "jobs", "-n", namespace,
				"-l", "migraine.gorangers.dev/release=upgrade-failed",
				"-o", "jsonpath={.items[0].status.succeeded}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("1"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())
		initialFailedJob, err := utils.Run(exec.Command("kubectl", "get", "jobs", "-n", namespace,
			"-l", "migraine.gorangers.dev/release=upgrade-failed", "-o", "jsonpath={.items[0].metadata.name}"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			_, patchErr := utils.Run(exec.Command("kubectl", "patch", "migrainerelease", "upgrade-failed",
				"-n", namespace, "--type=merge", "-p",
				fmt.Sprintf(`{"spec":{"tag":"v0.0.2","migraineImage":%q}}`, upgradeFailImage)))
			return patchErr
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(jsonpath(g, "migrainerelease", "upgrade-failed", "{.status.phase}")).To(Equal("Failed"))
			g.Expect(jsonpath(g, "migrainerelease", "upgrade-failed",
				`{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("MigrationFailed"))
			g.Expect(jsonpath(g, "migrainerelease", "upgrade-failed", "{.status.jobName}")).NotTo(Equal(initialFailedJob))
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		alphaBefore = captureRelease(NewGomega(Fail), "upgrade-alpha", "v1alpha1")
		Eventually(func(g Gomega) {
			betaBefore = captureRelease(g, "upgrade-beta", "v1beta1")
			g.Expect(betaBefore.Status["phase"]).To(Equal("Running"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
		failedLegacy := captureRelease(NewGomega(Fail), "upgrade-failed", "v1alpha1")
		Expect(failedLegacy.UID).NotTo(BeEmpty())
		// v1.6.0 records the attempted tag in CurrentTag even on failure;
		// the v1 controller must preserve that stored status across the switch.
		Expect(failedLegacy.Status["currentTag"]).To(Equal("v0.0.2"))
		Expect(failedLegacy.JobOwnerGV).To(Equal("migraine.gorangers.dev/v1alpha1"))

		Expect(alphaBefore.UID).NotTo(BeEmpty())
		Expect(alphaBefore.Finalizers).To(ContainElement(migrationFinalizer))
		// v1.6.0's own alpha->beta storage conversion dropped historyLimit
		// (fixed in Task 1 of this branch), so assert a field v1.6.0 preserves.
		Expect(alphaBefore.Spec["jobTTLSecondsAfterFinished"]).To(BeEquivalentTo(3600))
		Expect(alphaBefore.Spec["tag"]).To(Equal("v0.0.1"))
		Expect(betaBefore.JobName).NotTo(BeEmpty())
		Expect(betaBefore.JobUID).NotTo(BeEmpty())
		Expect(betaBefore.JobOwnerGV).To(Equal("migraine.gorangers.dev/v1alpha1"),
			"v1.6.0 creates Jobs owned by the v1alpha1 APIVersion")

		By("installing candidate CRDs with v1 storage + conversion hub and deploying the v1 controller")
		_, err = utils.Run(exec.Command("make", "install"))
		Expect(err).NotTo(HaveOccurred())
		rotateKubectlDiscoveryCache(NewGomega(Fail))
		_, err = utils.Run(exec.Command("make", "deploy", "IMG="+managerImage))
		Expect(err).NotTo(HaveOccurred())
		waitManagerReady(managerImage)

		By("verifying the CRD serves v1 (storage), v1alpha1 and v1beta1")
		versionsOut, err := utils.Run(exec.Command("kubectl", "get", "crd",
			"migrainereleases.migraine.gorangers.dev",
			"-o", `jsonpath={range .spec.versions[*]}{.name}:{.served}:{.storage}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.GetNonEmptyLines(versionsOut)).To(ConsistOf(
			"v1:true:true", "v1alpha1:true:false", "v1beta1:true:false"))

		By("checking preserved UID, finalizers, spec and in-flight Job identity across served versions")
		for _, apiVersion := range []string{"v1", "v1alpha1", "v1beta1"} {
			Eventually(func(g Gomega) {
				after := captureRelease(g, "upgrade-beta", apiVersion)
				g.Expect(after.UID).To(Equal(betaBefore.UID), "UID changed via %s", apiVersion)
				g.Expect(after.Finalizers).To(ContainElement(migrationFinalizer))
				g.Expect(after.Spec).To(Equal(betaBefore.Spec), "spec lost or mutated via %s", apiVersion)
				g.Expect(after.JobName).To(Equal(betaBefore.JobName), "jobName lost via %s", apiVersion)
				g.Expect(after.JobUID).To(Equal(betaBefore.JobUID), "observedJobUID lost via %s", apiVersion)
			}, 90*time.Second, 2*time.Second).Should(Succeed(), "cross-version read via %s", apiVersion)
			Expect(jsonpath(NewGomega(Fail), "job", betaBefore.JobName, "{.metadata.uid}")).To(Equal(betaBefore.JobUID),
				"active migration Job was recreated during upgrade")
		}
		Eventually(func(g Gomega) {
			alphaAfter := captureRelease(g, "upgrade-alpha", "v1")
			g.Expect(alphaAfter.UID).To(Equal(alphaBefore.UID))
			g.Expect(alphaAfter.Spec).To(Equal(alphaBefore.Spec))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("verifying the candidate v1 controller finishes the in-flight v1beta1 Job")
		finishFixtureJob := func(name string) error {
			logs, err := utils.Run(exec.Command("kubectl", "logs", "job/"+name, "-n", namespace, "-c", "migraine"))
			if err != nil {
				return err
			}
			if !strings.Contains(logs, "waiting for upgrade test signal") {
				return fmt.Errorf("fixture Job %s is not ready for the completion signal", name)
			}
			_, err = utils.Run(exec.Command("kubectl", "exec", "job/"+name, "-n", namespace, "-c", "migraine", "--", "sh", "-c", "kill -USR1 1"))
			return err
		}
		Eventually(func() error { return finishFixtureJob(betaBefore.JobName) }, 30*time.Second, 2*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			phase := jsonpath(g, "migrainerelease", "upgrade-beta", "{.status.phase}")
			if phase == "Running" {
				name := jsonpath(g, "migrainerelease", "upgrade-beta", "{.status.jobName}")
				if name != betaBefore.JobName && name != "" {
					g.Expect(finishFixtureJob(name)).To(Succeed())
				}
			}
			g.Expect(phase).To(Equal("Applied"))
			g.Expect(jsonpath(g, "migrainerelease", "upgrade-beta", "{.status.currentTag}")).To(Equal("v0.0.1"))
			g.Expect(jsonpath(g, "migrainerelease", "upgrade-beta", "{.status.attempt.tag}")).To(Equal("v0.0.1"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		appliedBeta := captureRelease(NewGomega(Fail), "upgrade-beta", "v1")
		Expect(appliedBeta.UID).To(Equal(betaBefore.UID))
		if appliedBeta.JobName == betaBefore.JobName {
			Expect(jsonpath(NewGomega(Fail), "job", appliedBeta.JobName, "{.metadata.uid}")).To(Equal(betaBefore.JobUID),
				"in-flight Job must keep its UID across the upgrade")
		} else {
			// The legacy-attempt guard can replace the terminal Job once its
			// unknown inputs prevent attributing its outcome to current desired.
			Expect(appliedBeta.Status["attempt"]).NotTo(BeNil(), "replacement run must record status.attempt")
			Expect(jsonpath(NewGomega(Fail), "job", appliedBeta.JobName, "{.status.succeeded}")).To(Equal("1"))
		}

		By("verifying failed status and conditions survive the storage switch across served versions")
		var failedBefore releaseSnapshot
		Eventually(func(g Gomega) {
			settled := captureRelease(g, "upgrade-failed", "v1")
			g.Expect(settled.UID).To(Equal(failedLegacy.UID))
			g.Expect(settled.Generation).To(BeNumerically(">", 1), "tag patch must have bumped generation")
			g.Expect(settled.Spec["tag"]).To(Equal("v0.0.2"))
			g.Expect(settled.Status["phase"]).To(Equal("Failed"))
			g.Expect(settled.Status["currentTag"]).To(Equal("v0.0.2"), "candidate must preserve stored currentTag")
			g.Expect(settled.Status["attempt"]).NotTo(BeNil(), "candidate must record Attempt for the settled failed run")
			g.Expect(settled.JobName).NotTo(Equal(initialFailedJob))
			g.Expect(settled.Status["conditions"]).NotTo(BeEmpty())
			failedBefore = settled
		}, 90*time.Second, 2*time.Second).Should(Succeed())
		for _, apiVersion := range []string{"v1", "v1alpha1", "v1beta1"} {
			Eventually(func(g Gomega) {
				after := captureRelease(g, "upgrade-failed", apiVersion)
				g.Expect(after.UID).To(Equal(failedBefore.UID), "failed UID changed via %s", apiVersion)
				g.Expect(after.Finalizers).To(ContainElement(migrationFinalizer))
				g.Expect(after.Spec).To(Equal(failedBefore.Spec), "failed spec lost via %s", apiVersion)
				g.Expect(after.JobName).To(Equal(failedBefore.JobName), "jobName lost via %s", apiVersion)
				g.Expect(after.JobUID).To(Equal(failedBefore.JobUID), "observedJobUID lost via %s", apiVersion)
				// Compare full status and Conditions before deleting the failed
				// Job so the recovery retry below cannot mask a conversion loss.
				g.Expect(equality.Semantic.DeepEqual(failedBefore.Status["conditions"], after.Status["conditions"])).To(
					BeTrue(), "failed conditions lost or mutated via %s: before=%v after=%v",
					apiVersion, failedBefore.Status["conditions"], after.Status["conditions"])
				g.Expect(equality.Semantic.DeepEqual(failedBefore.Status, after.Status)).To(
					BeTrue(), "failed status lost or mutated via %s", apiVersion)
				assertReadyCondition(g, after.Status["conditions"], "MigrationFailed", failedBefore.Generation)
			}, 90*time.Second, 2*time.Second).Should(Succeed(), "failed cross-version read via %s", apiVersion)
		}

		By("deleting the failed Job and verifying the v1 controller retries the recovery")
		_, err = utils.Run(exec.Command("kubectl", "delete", "job", failedBefore.JobName,
			"-n", namespace, "--wait=true", "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			recovered := captureRelease(g, "upgrade-failed", "v1")
			g.Expect(recovered.UID).To(Equal(failedBefore.UID))
			g.Expect(recovered.JobName).NotTo(BeEmpty())
			g.Expect(recovered.JobUID).NotTo(Equal(failedBefore.JobUID), "expected a fresh Job after deleting the failed one")
			attempt, ok := recovered.Status["attempt"].(map[string]any)
			g.Expect(ok).To(BeTrue(), "recovered run must populate status.attempt")
			g.Expect(attempt["tag"]).To(Equal("v0.0.2"))
			g.Expect(attempt["migraineImage"]).To(Equal(upgradeFailImage))
			g.Expect(recovered.Status["currentTag"]).To(Equal("v0.0.2"))
			g.Expect(attempt["jobName"]).To(Equal(recovered.JobName))
			g.Expect(attempt["jobUID"]).To(Equal(recovered.JobUID))
			g.Expect(recovered.Status["phase"]).To(Equal("Failed"))
			g.Expect(jsonpath(g, "migrainerelease", "upgrade-failed",
				`{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("MigrationFailed"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying applied-history state survived and served v1alpha1/v1beta1 writes work post-upgrade")
		Eventually(func(g Gomega) {
			alphaApplied := captureRelease(g, "upgrade-alpha", "v1")
			g.Expect(alphaApplied.UID).To(Equal(alphaBefore.UID))
			g.Expect(alphaApplied.Spec).To(Equal(alphaBefore.Spec))
			g.Expect(alphaApplied.Status["currentTag"]).To(Equal("v0.0.1"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command("kubectl", "patch", "migrainerelease", "upgrade-beta",
			"-n", namespace, "--type=merge", "-p",
			`{"metadata":{"annotations":{"post-upgrade":"beta-write-ok"}}}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "patch", "migrainerelease", "upgrade-alpha",
			"-n", namespace, "--type=merge", "-p",
			`{"metadata":{"annotations":{"post-upgrade":"alpha-write-ok"}}}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(jsonpath(NewGomega(Fail), "migrainerelease", "upgrade-alpha", "{.metadata.annotations.post-upgrade}")).To(Equal("alpha-write-ok"))
		Expect(jsonpath(NewGomega(Fail), "migrainerelease", "upgrade-beta", "{.metadata.annotations.post-upgrade}")).To(Equal("beta-write-ok"))
	})
})

func projectRoot() string {
	dir, err := utils.GetProjectDir()
	Expect(err).NotTo(HaveOccurred())
	return dir
}

func waitManagerReady(image string) {
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
			"-l", "control-plane=controller-manager",
			"-o", `jsonpath={range .items[*]}{.spec.containers[0].image}{"|"}{.status.phase}{"|"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`))
		g.Expect(err).NotTo(HaveOccurred())
		found := false
		for _, line := range utils.GetNonEmptyLines(out) {
			if line == image+"|Running|True" {
				found = true
			}
		}
		g.Expect(found).To(BeTrue(), "manager pod for %s not Ready yet: %s", image, out)
	}, 2*time.Minute, 2*time.Second).Should(Succeed(), func() string {
		desc, _ := utils.Run(exec.Command("kubectl", "describe", "pods", "-n", namespace,
			"-l", "control-plane=controller-manager"))
		logs, _ := utils.Run(exec.Command("kubectl", "logs", "-n", namespace,
			"-l", "control-plane=controller-manager", "--tail=60"))
		return "describe:\n" + desc + "\nlogs:\n" + logs
	}())
}

func assertReadyCondition(g Gomega, rawConditions any, wantReason string, wantGeneration int64) {
	list, ok := rawConditions.([]any)
	g.Expect(ok).To(BeTrue(), "conditions must be a list")
	for _, item := range list {
		cond, ok := item.(map[string]any)
		if !ok || cond["type"] != "Ready" {
			continue
		}
		g.Expect(cond["status"]).To(Equal("False"))
		g.Expect(cond["reason"]).To(Equal(wantReason))
		g.Expect(cond["message"]).NotTo(BeEmpty())
		g.Expect(cond["observedGeneration"]).To(BeEquivalentTo(wantGeneration))
		g.Expect(cond["lastTransitionTime"]).NotTo(BeEmpty())
		return
	}
	g.Expect(false).To(BeTrue(), "expected a Ready condition")
}

func captureRelease(g Gomega, name, apiVersion string) releaseSnapshot {
	raw, err := utils.Run(exec.Command("kubectl", "get", "--raw",
		fmt.Sprintf("/apis/migraine.gorangers.dev/%s/namespaces/%s/migrainereleases/%s", apiVersion, namespace, name)))
	g.Expect(err).NotTo(HaveOccurred())
	var obj map[string]any
	g.Expect(json.Unmarshal([]byte(raw), &obj)).To(Succeed())
	meta := obj["metadata"].(map[string]any)
	spec := obj["spec"].(map[string]any)
	status := obj["status"].(map[string]any)

	snap := releaseSnapshot{
		UID:        meta["uid"].(string),
		Generation: int64(meta["generation"].(float64)),
		Spec:       spec,
		Status:     status,
		Finalizers: []string{},
	}
	if list, ok := meta["finalizers"].([]any); ok {
		for _, f := range list {
			snap.Finalizers = append(snap.Finalizers, f.(string))
		}
	}
	if jn, ok := status["jobName"].(string); ok {
		snap.JobName = jn
	}
	if uid, ok := status["observedJobUID"].(string); ok {
		snap.JobUID = uid
	}
	if snap.JobName != "" {
		jobRaw, jobErr := utils.Run(exec.Command("kubectl", "get", "job", snap.JobName, "-n", namespace, "-o", "json"))
		g.Expect(jobErr).NotTo(HaveOccurred())
		var job map[string]any
		g.Expect(json.Unmarshal([]byte(jobRaw), &job)).To(Succeed())
		owners := job["metadata"].(map[string]any)["ownerReferences"].([]any)
		for _, o := range owners {
			owner := o.(map[string]any)
			if owner["kind"] == "MigraineRelease" && owner["controller"] == true {
				snap.JobOwnerGV = owner["apiVersion"].(string)
			}
		}
	}
	return snap
}

const (
	previousCLIVersion = "v1.3.0"
	previousCLIImage   = "migraine-e2e-cli:v1.3.0"
)

type revisionSnapshot struct {
	ID       string `json:"id"`
	Tag      string `json:"tag"`
	Name     string `json:"name"`
	Checksum string `json:"checksum"`
	DownSQL  string `json:"down_sql"`
}

// TestUpgradePreviousCLITrackingSchema applies v1.0.0 with the previous CLI
// (v1.3.0, whose tracking schema predates migraine_repair_operations), then
// upgrades the release to the candidate CLI on the same live PostgreSQL
// database and verifies the existing revision history is preserved.
func TestUpgradePreviousCLITrackingSchema(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, currentCLI := setupWorkflowEnvironment(t, "upgrade-cli")
	const releaseName = "upgrade-cli"
	defer func() {
		if t.Failed() {
			t.Logf("CLI tracking-schema upgrade diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	cliRoot := os.Getenv("MIGRAINE_CLI_ROOT")
	g.Expect(cliRoot).NotTo(BeEmpty(),
		"MIGRAINE_CLI_ROOT must point to the migraine checkout to build the previous v1.3.0 CLI image")
	buildPreviousCLIImage(ctx, g, cliRoot)

	g.Expect(createLegacyCatalogueConfigMap(ctx, ns, "catalogue-v1", []fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-1", "v1.0.0")).To(Succeed())
	release := newWorkflowRelease(ns, releaseName, "catalogue-v1", dsnSecret, previousCLIImage, nil)
	release.Spec.MigrationTagFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef{
		Name: releaseName + "-deploy-id", Key: migrationTagConfigMapKey,
	}}
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	first := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "deploy-1")
	assertReleaseJobIdentity(ctx, g, first)

	// The v1.3.0 tracking schema has migraine_revisions but no repair journal.
	regclass, err := queryPostgres(ctx, ns,
		"SELECT COALESCE(to_regclass('public.migraine_repair_operations')::text, '');")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(strings.TrimSpace(regclass)).To(BeEmpty(), "v1.3.0 must not have created the repair journal yet")
	beforeRows := queryRevisionSnapshots(ctx, g, ns)
	g.Expect(beforeRows).To(HaveLen(1))
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})

	// Upgrade the release to the candidate CLI and apply v1.1.0 on the same DB.
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-2", "v1.1.0")).To(Succeed())
	patch := fmt.Sprintf(`{"spec":{"tag":"v1.1.0","migraineImage":%q,`+
		`"source":{"configMapRef":{"name":"catalogue-v2"}}}}`, currentCLI)
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName, patch)).To(Succeed())
	second := waitForFreshReleaseApplied(ctx, g, ns, releaseName, first.Status.Attempt.JobName, "deploy-2")
	g.Expect(second.UID).To(Equal(first.UID))
	g.Expect(second.Finalizers).To(ContainElement(migrationFinalizer))

	regclass, err = queryPostgres(ctx, ns,
		"SELECT COALESCE(to_regclass('public.migraine_repair_operations')::text, '');")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(strings.TrimSpace(regclass)).To(Equal("migraine_repair_operations"),
		"candidate CLI must create the repair journal table on the pre-existing DB")

	afterRows := queryRevisionSnapshots(ctx, g, ns)
	g.Expect(afterRows).To(HaveLen(2))
	for _, old := range beforeRows {
		var found *revisionSnapshot
		for i := range afterRows {
			if afterRows[i].Name == old.Name {
				found = &afterRows[i]
			}
		}
		g.Expect(found).NotTo(BeNil(), "pre-upgrade revision %s was lost", old.Name)
		g.Expect(*found).To(Equal(old), "pre-upgrade revision row must remain byte-for-byte intact")
	}
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets", "gadgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
		"0002_create_gadgets": "v1.1.0",
	})

	// The upgraded schema supports repair list and a normal rollback using the
	// preserved history/down_sql.
	out, err := runMigraineCLIJob(ctx, ns, "repair-list-post-upgrade", currentCLI, dsnSecret, "repair", "list")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(strings.TrimSpace(out)).To(Equal("No unresolved repair operations."))

	// Create a v1.0.0 rollback catalogue with the modern top-level version
	// field and drop migrationTagFrom atomically, so no intermediate Job runs
	// from mixed ConfigMap/spec inputs (deployId stays unchanged).
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1-rollback", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.0.0","migrationTagFrom":null,`+
			`"source":{"configMapRef":{"name":"catalogue-v1-rollback"}}}}`)).To(Succeed())
	rolledBack := waitForFreshReleaseApplied(ctx, g, ns, releaseName, second.Status.Attempt.JobName, "deploy-2")
	logs, err := jobContainerLogs(ctx, ns, rolledBack.Status.Attempt.JobName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRollbackSource(logs, "0002_create_gadgets", "history")).To(Succeed())
	assertTableMissing(ctx, g, ns, "gadgets")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

func buildPreviousCLIImage(ctx context.Context, g Gomega, cliRoot string) {
	sha, err := gitOutput(ctx, cliRoot, "rev-parse", "--verify", "refs/tags/"+previousCLIVersion+"^{commit}")
	g.Expect(err).NotTo(HaveOccurred())
	workDir, err := os.MkdirTemp("", "migraine-cli-prev-*")
	g.Expect(err).NotTo(HaveOccurred())
	defer func() { _ = os.RemoveAll(workDir) }()

	srcDir := filepath.Join(workDir, "src")
	g.Expect(os.MkdirAll(srcDir, 0o755)).To(Succeed())
	archiveCmd := exec.CommandContext(ctx, "git", "-C", cliRoot, "archive", previousCLIVersion)
	tarCmd := exec.CommandContext(ctx, "tar", "-xf", "-", "-C", srcDir)
	pipe, err := archiveCmd.StdoutPipe()
	g.Expect(err).NotTo(HaveOccurred())
	tarCmd.Stdin = pipe
	g.Expect(archiveCmd.Start()).To(Succeed())
	g.Expect(tarCmd.Start()).To(Succeed())
	g.Expect(archiveCmd.Wait()).To(Succeed())
	g.Expect(tarCmd.Wait()).To(Succeed())

	binPath := filepath.Join(workDir, "migraine")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", binPath, "./cmd/cli")
	build.Dir = srcDir
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	_, err = runCommand(build)
	g.Expect(err).NotTo(HaveOccurred())

	dockerCtx := filepath.Join(workDir, "docker")
	g.Expect(os.MkdirAll(dockerCtx, 0o755)).To(Succeed())
	g.Expect(os.Rename(binPath, filepath.Join(dockerCtx, "migraine"))).To(Succeed())
	dockerfile := "FROM alpine:3.21\nLABEL " + ociRevisionLabel + "=" + sha + "\n" +
		"COPY migraine /usr/local/bin/migraine\nUSER 65532:65532\nENTRYPOINT [\"/usr/local/bin/migraine\"]\n"
	g.Expect(os.WriteFile(filepath.Join(dockerCtx, "Dockerfile"), []byte(dockerfile), 0o644)).To(Succeed())
	_, err = runCommand(exec.CommandContext(ctx, "docker", "build", "-q", "-t", previousCLIImage, dockerCtx))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(utils.LoadImageToKindClusterWithName(previousCLIImage)).To(Succeed())
}

// createLegacyCatalogueConfigMap packs the pre-v1.0 changelog layout (only
// `revisions:`, no top-level `version:` field) produced by older CLI releases.
func createLegacyCatalogueConfigMap(ctx context.Context, ns, name string, revisions []fixtureRevision) error {
	var changelog strings.Builder
	changelog.WriteString("revisions:\n")
	files := map[string]string{}
	for _, rev := range revisions {
		upPath := rev.VersionDir + "/" + rev.Name + ".up.sql"
		downPath := rev.VersionDir + "/" + rev.Name + ".down.sql"
		files[upPath] = rev.UpSQL
		files[downPath] = rev.DownSQL
		fmt.Fprintf(&changelog, "  - name: %s\n    hash:\n      up: %s\n      down: %s\n",
			rev.Name, calcH2([]byte(rev.UpSQL)), calcH2([]byte(rev.DownSQL)))
	}
	files["changelog.yml"] = changelog.String()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for path, body := range files {
		gErr := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: path, Mode: 0o644, Size: int64(len(body)),
		})
		if gErr != nil {
			return gErr
		}
		if _, gErr := tw.Write([]byte(body)); gErr != nil {
			return gErr
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return applyK8sObject(ctx, ns, &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Data:       map[string]string{migrationsTarKey: base64.StdEncoding.EncodeToString(buf.Bytes())},
	})
}

func queryRevisionSnapshots(ctx context.Context, g Gomega, ns string) []revisionSnapshot {
	out, err := queryPostgres(ctx, ns, `SELECT COALESCE(json_agg(row_to_json(r) ORDER BY created_at), '[]'::json) FROM (
		SELECT id::text, tag, name, checksum, COALESCE(down_sql, '') AS down_sql, created_at
		FROM migraine_revisions WHERE deleted_at IS NULL
	) r;`)
	g.Expect(err).NotTo(HaveOccurred())
	var rows []revisionSnapshot
	g.Expect(json.Unmarshal([]byte(strings.TrimSpace(out)), &rows)).To(Succeed())
	return rows
}

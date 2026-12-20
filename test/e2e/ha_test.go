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
	"math/big"
	"os/exec"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

// TestHAAdmissionAndLeaderLossDuringMigration runs a live PostgreSQL migration
// across a two-replica operator while the webhook certificate rotates and the
// elected leader pod is deleted.
func TestHAAdmissionAndLeaderLossDuringMigration(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "ha")
	const releaseName = "ha-live"
	defer func() {
		if t.Failed() {
			t.Logf("HA migration diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()
	defer scaleManagerTo(ctx, g, 1)
	scaleManagerTo(ctx, g, 2)

	leaderPod := currentLeaderPodName(ctx, g)
	podsOut, err := runKubectl(ctx, kubectlGet, "pods", "-n", namespace,
		"-l", "control-plane=controller-manager", "-o", "jsonpath={.items[*].metadata.name}")
	g.Expect(err).NotTo(HaveOccurred())
	var nonLeaderPod string
	for _, pod := range strings.Fields(podsOut) {
		if pod != leaderPod {
			nonLeaderPod = pod
		}
	}
	g.Expect(nonLeaderPod).NotTo(BeEmpty())

	secretJSON, err := runKubectl(ctx, kubectlGet, "secret", certSecretName, "-n", namespace, "-o", "json")
	g.Expect(err).NotTo(HaveOccurred())
	var sec corev1.Secret
	g.Expect(json.Unmarshal([]byte(secretJSON), &sec)).To(Succeed())
	initialCA, initialCert, caKey := sec.Data["ca.crt"], sec.Data["tls.crt"], sec.Data["ca.key"]
	g.Expect(initialCA).NotTo(BeEmpty())
	survivingBefore := getPodLifecycle(nonLeaderPod)

	// Launch a real migration that stays Running across rotation + failover.
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-ha", "v1.0.0",
		[]fixtureRevision{slowWidgetRevision})).To(Succeed())
	g.Expect(applyMigraineRelease(ctx, NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.0.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-ha", MigraineImage: cliImage,
	}))).To(Succeed())
	running := waitForReleaseRunningWithJob(ctx, g, ns, releaseName)

	t.Log("triggering webhook certificate rotation while the migration runs")
	shortCert, shortKey := signE2EShortServingCert(t, initialCA, caKey)
	patch := fmt.Sprintf(`[{"op":"replace","path":"/data/tls.crt","value":%q},`+
		`{"op":"replace","path":"/data/tls.key","value":%q}]`,
		base64.StdEncoding.EncodeToString(shortCert), base64.StdEncoding.EncodeToString(shortKey))
	_, err = runKubectl(ctx, "patch", "secret", certSecretName, "-n", namespace, "--type=json", "-p", patch)
	g.Expect(err).NotTo(HaveOccurred())

	var rotatedCA []byte
	var rotatedSerial *big.Int
	Eventually(func(g Gomega) {
		out, getErr := runKubectl(ctx, kubectlGet, "secret", certSecretName, "-n", namespace, "-o", "json")
		g.Expect(getErr).NotTo(HaveOccurred())
		var cur corev1.Secret
		g.Expect(json.Unmarshal([]byte(out), &cur)).To(Succeed())
		g.Expect(cur.Data["tls.crt"]).NotTo(Equal(shortCert))
		g.Expect(cur.Data["tls.crt"]).NotTo(Equal(initialCert))
		rotatedCA = cur.Data["ca.crt"]
		rotatedSerial = e2eCertSerial(cur.Data["tls.crt"])
	}, time.Minute, time.Second).Should(Succeed())

	survPort := freeLocalPort()
	pfOut, stopPF := startPodPortForward(nonLeaderPod, survPort)
	defer stopPF()
	waitForRotatedTLS(survPort, rotatedCA, rotatedSerial, pfOut)
	assertConversionAndAdmission(survPort, rotatedCA)

	t.Log("deleting the leader pod during the live migration")
	_, err = runKubectl(ctx, "delete", "pod", leaderPod, "-n", namespace, "--wait=false")
	g.Expect(err).NotTo(HaveOccurred())

	// The surviving non-leader must keep serving rotated TLS and admission,
	// including through the kube-apiserver's conversion + validating webhooks.
	waitForRotatedTLS(survPort, rotatedCA, rotatedSerial, pfOut)
	assertConversionAndAdmission(survPort, rotatedCA)
	assertServerSideDryRunAdmission(ctx, g, ns, cliImage)

	Eventually(func(g Gomega) {
		holderOut, leaseErr := runKubectl(ctx, kubectlGet, "lease", "migraine-operator.gorangers.dev",
			"-n", namespace, "-o", "jsonpath={.spec.holderIdentity}")
		g.Expect(leaseErr).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(holderOut)).NotTo(BeEmpty())
		g.Expect(strings.TrimSpace(holderOut)).NotTo(HavePrefix(leaderPod + "_"))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
	assertPodLifecycleUnchanged(nonLeaderPod, survivingBefore)

	applied := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "")
	g.Expect(applied.Status.Attempt.JobUID).To(Equal(running.Status.Attempt.JobUID),
		"in-flight Job must be adopted without duplication across leader loss")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})
	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jobs).To(HaveLen(1))
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

func assertServerSideDryRunAdmission(ctx context.Context, g Gomega, ns, cliImage string) {
	manifest := fmt.Sprintf(`apiVersion: migraine.gorangers.dev/v1alpha1
kind: MigraineRelease
metadata:
  name: ha-dryrun
  namespace: %s
spec:
  tag: v1.0.0
  source:
    image: example.com/unused:v1
  migraineImage: %s
  dsn:
    secretRef:
      name: unused
      key: dsn
`, ns, cliImage)
	var lastErr error
	for range 20 {
		cmd := exec.CommandContext(ctx, "kubectl", "apply", "--dry-run=server", "-f", "-")
		cmd.Stdin = bytes.NewBufferString(manifest)
		if _, lastErr = runCommand(cmd); lastErr == nil {
			return
		}
		time.Sleep(1 * time.Second)
	}
	g.Expect(lastErr).NotTo(HaveOccurred(), "apiserver admission/conversion failed during leader loss")
}

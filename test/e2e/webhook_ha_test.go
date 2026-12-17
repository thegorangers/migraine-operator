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
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/thegorangers/migraine-operator/test/utils"
)

const (
	webhookServiceFQDN = "migraine-operator-webhook-service." + namespace + ".svc"
	operatorSA         = "system:serviceaccount:" + namespace + ":" + serviceAccountName
	certSecretName     = "migraine-operator-webhook-server-cert"
)

// registerWebhookHARotationIt registers the HA certificate-rotation scenario
// inside the shared Manager Ordered container so it reuses the deployed
// namespace, CRDs, and teardown from e2e_test.go.
func registerWebhookHARotationIt() {
	It("should rotate webhook certificates on both replicas and survive leader loss without restart", func() {
		var podNames []string
		By("scaling the controller-manager to 2 replicas")
		_, err := utils.Run(exec.Command("kubectl", "scale", "deployment",
			"migraine-operator-controller-manager", "-n", namespace, "--replicas=2"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, listErr := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
				"-l", "control-plane=controller-manager",
				"-o", `jsonpath={range .items[?(@.status.phase=="Running")]}{.metadata.name}{"\n"}{end}`))
			g.Expect(listErr).NotTo(HaveOccurred())
			podNames = utils.GetNonEmptyLines(out)
			g.Expect(podNames).To(HaveLen(2), "expected 2 running controller-manager pods")
			for _, pod := range podNames {
				ready, readyErr := utils.Run(exec.Command("kubectl", "get", "pod", pod, "-n", namespace,
					"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
				g.Expect(readyErr).NotTo(HaveOccurred())
				g.Expect(ready).To(Equal("True"), "pod %s not Ready", pod)
			}
		}).Should(Succeed())

		By("identifying the leader replica from cert-rotator startup logs")
		var leaderPod, nonLeaderPod string
		Eventually(func(g Gomega) {
			leaderPod, nonLeaderPod = "", ""
			for _, pod := range podNames {
				logs, logErr := utils.Run(exec.Command("kubectl", "logs", pod, "-n", namespace))
				g.Expect(logErr).NotTo(HaveOccurred())
				if bytes.Contains([]byte(logs), []byte("starting cert rotator controller")) {
					leaderPod = pod
				} else {
					nonLeaderPod = pod
				}
			}
			g.Expect(leaderPod).NotTo(BeEmpty(), "no pod logged cert-rotator startup")
			g.Expect(nonLeaderPod).NotTo(BeEmpty(), "no non-leader pod found")
		}).Should(Succeed())

		By("reading the webhook Secret using the operator ServiceAccount")
		secretJSON, err := utils.Run(exec.Command("kubectl", "--as="+operatorSA,
			"get", "secret", certSecretName, "-n", namespace, "-o", "json"))
		Expect(err).NotTo(HaveOccurred(), "operator ServiceAccount must be able to read the cert Secret")
		var sec corev1.Secret
		Expect(json.Unmarshal([]byte(secretJSON), &sec)).To(Succeed())
		initialCA, initialCert, caKey := sec.Data["ca.crt"], sec.Data["tls.crt"], sec.Data["ca.key"]
		Expect(initialCA).NotTo(BeEmpty())
		Expect(initialCert).NotTo(BeEmpty())

		By("recording pod UIDs and container restart counts before rotation")
		beforeRotation := map[string]podLifecycle{
			leaderPod:    getPodLifecycle(leaderPod),
			nonLeaderPod: getPodLifecycle(nonLeaderPod),
		}

		By("injecting a near-expiry serving cert to trigger rotation on the leader")
		shortCert, shortKey := signE2EShortServingCert(GinkgoT(), initialCA, caKey)
		patch := fmt.Sprintf(`[{"op":"replace","path":"/data/tls.crt","value":%q},`+
			`{"op":"replace","path":"/data/tls.key","value":%q}]`,
			base64.StdEncoding.EncodeToString(shortCert), base64.StdEncoding.EncodeToString(shortKey))
		_, err = utils.Run(exec.Command("kubectl", "patch", "secret", certSecretName,
			"-n", namespace, "--type=json", "-p", patch))
		Expect(err).NotTo(HaveOccurred())

		var rotatedCA []byte
		var rotatedSerial *big.Int
		Eventually(func(g Gomega) {
			out, getErr := utils.Run(exec.Command("kubectl", "--as="+operatorSA,
				"get", "secret", certSecretName, "-n", namespace, "-o", "json"))
			g.Expect(getErr).NotTo(HaveOccurred())
			var cur corev1.Secret
			g.Expect(json.Unmarshal([]byte(out), &cur)).To(Succeed())
			g.Expect(cur.Data["tls.crt"]).NotTo(Equal(shortCert), "leader has not rotated the serving cert yet")
			g.Expect(cur.Data["tls.crt"]).NotTo(Equal(initialCert), "cert did not change")
			rotatedCA = cur.Data["ca.crt"]
			rotatedSerial = e2eCertSerial(cur.Data["tls.crt"])
		}).Should(Succeed())

		By("verifying each replica serves the rotated cert and answers conversion + admission directly")
		for _, pod := range []string{leaderPod, nonLeaderPod} {
			port := freeLocalPort()
			pfOut, stopPF := startPodPortForward(pod, port)
			defer stopPF()
			waitForRotatedTLS(port, rotatedCA, rotatedSerial, pfOut)
			assertConversionAndAdmission(port, rotatedCA)
		}
		assertPodLifecycleUnchanged(leaderPod, beforeRotation[leaderPod])
		assertPodLifecycleUnchanged(nonLeaderPod, beforeRotation[nonLeaderPod])

		By("deleting the leader pod and verifying the surviving non-leader keeps serving")
		survivingPort := freeLocalPort()
		survivingOut, stopSurviving := startPodPortForward(nonLeaderPod, survivingPort)
		defer stopSurviving()
		waitForRotatedTLS(survivingPort, rotatedCA, rotatedSerial, survivingOut)

		_, err = utils.Run(exec.Command("kubectl", "delete", "pod", leaderPod, "-n", namespace))
		Expect(err).NotTo(HaveOccurred())
		// The surviving pod's listener must keep serving the rotated cert while
		// a replacement leader pod starts and acquires the lease.
		waitForRotatedTLS(survivingPort, rotatedCA, rotatedSerial, survivingOut)
		assertConversionAndAdmission(survivingPort, rotatedCA)
		assertPodLifecycleUnchanged(nonLeaderPod, beforeRotation[nonLeaderPod])

		By("verifying replacement pod readiness and new leader Lease acquisition")
		Eventually(func(g Gomega) {
			out, listErr := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
				"-l", "control-plane=controller-manager",
				"-o", `jsonpath={range .items[?(@.status.phase=="Running")]}{.metadata.name}{"\n"}{end}`))
			g.Expect(listErr).NotTo(HaveOccurred())
			currentPods := utils.GetNonEmptyLines(out)
			g.Expect(currentPods).To(HaveLen(2), "expected 2 running pods after leader deletion")
			for _, pod := range currentPods {
				ready, readyErr := utils.Run(exec.Command("kubectl", "get", "pod", pod, "-n", namespace,
					"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
				g.Expect(readyErr).NotTo(HaveOccurred())
				g.Expect(ready).To(Equal("True"), "pod %s is Running but not Ready", pod)
			}

			holder, leaseErr := utils.Run(exec.Command("kubectl", "--as="+operatorSA,
				"get", "lease", "migraine-operator.gorangers.dev", "-n", namespace,
				"-o", "jsonpath={.spec.holderIdentity}"))
			g.Expect(leaseErr).NotTo(HaveOccurred())
			g.Expect(holder).NotTo(BeEmpty(), "leader Lease has no holderIdentity")
			g.Expect(holder).NotTo(HavePrefix(leaderPod+"_"), "deleted leader pod still holds the Lease")
			var holderPod string
			for _, pod := range currentPods {
				if strings.HasPrefix(holder, pod+"_") {
					holderPod = pod
				}
			}
			g.Expect(holderPod).NotTo(BeEmpty(), "Lease holder %q does not belong to a live pod", holder)
			logs, logsErr := utils.Run(exec.Command("kubectl", "logs", holderPod, "-n", namespace))
			g.Expect(logsErr).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("starting cert rotator controller"),
				"new leader %s has not started the cert rotator", holderPod)
		}).Should(Succeed())
	})
}

type podLifecycle struct {
	uid      string
	restarts map[string]int
}

func getPodLifecycle(pod string) podLifecycle {
	out, err := utils.Run(exec.Command("kubectl", "--as="+operatorSA,
		"get", "pod", pod, "-n", namespace, "-o", "json"))
	Expect(err).NotTo(HaveOccurred())
	var p struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
		Status struct {
			ContainerStatuses []struct {
				Name         string `json:"name"`
				RestartCount int    `json:"restartCount"`
			} `json:"containerStatuses"`
		} `json:"status"`
	}
	Expect(json.Unmarshal([]byte(out), &p)).To(Succeed())
	Expect(p.Metadata.UID).NotTo(BeEmpty())
	Expect(p.Status.ContainerStatuses).NotTo(BeEmpty())
	state := podLifecycle{uid: p.Metadata.UID, restarts: map[string]int{}}
	for _, cs := range p.Status.ContainerStatuses {
		state.restarts[cs.Name] = cs.RestartCount
	}
	return state
}

func assertPodLifecycleUnchanged(pod string, want podLifecycle) {
	got := getPodLifecycle(pod)
	Expect(got.uid).To(Equal(want.uid), "pod %s was recreated during rotation", pod)
	Expect(got.restarts).To(Equal(want.restarts), "pod %s restarted a container during rotation", pod)
}

func freeLocalPort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	port := l.Addr().(*net.TCPAddr).Port
	Expect(l.Close()).To(Succeed())
	return port
}

func startPodPortForward(pod string, port int) (out *bytes.Buffer, stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "port-forward", "pod/"+pod,
		"-n", namespace, "--address=127.0.0.1", fmt.Sprintf("%d:9443", port))
	out = &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	Expect(cmd.Start()).To(Succeed())
	return out, func() {
		cancel()
		_ = cmd.Wait()
	}
}

func e2eTLSConfig(caPEM []byte) *tls.Config {
	pool := x509.NewCertPool()
	ExpectWithOffset(1, pool.AppendCertsFromPEM(caPEM)).To(BeTrue())
	return &tls.Config{
		RootCAs:    pool,
		ServerName: webhookServiceFQDN,
		MinVersion: tls.VersionTLS12,
	}
}

func waitForRotatedTLS(port int, caPEM []byte, wantSerial *big.Int, pfOut *bytes.Buffer) {
	Eventually(func() error {
		dialer := &net.Dialer{Timeout: time.Second}
		conn, err := tls.DialWithDialer(dialer, "tcp", fmt.Sprintf("127.0.0.1:%d", port), e2eTLSConfig(caPEM))
		if err != nil {
			return fmt.Errorf("dial port %d (port-forward output: %s): %w", port, pfOut.String(), err)
		}
		defer func() { _ = conn.Close() }()
		peers := conn.ConnectionState().PeerCertificates
		if len(peers) == 0 || peers[0].SerialNumber.Cmp(wantSerial) != 0 {
			return fmt.Errorf("replica on port %d has not loaded rotated serial %v (port-forward output: %s)",
				port, wantSerial, pfOut.String())
		}
		return nil
	}, 30*time.Second, 500*time.Millisecond).Should(Succeed())
}

func assertConversionAndAdmission(port int, caPEM []byte) {
	// Exercise the CRD conversion webhook directly against this replica.
	alphaObj := map[string]any{
		"apiVersion": "migraine.gorangers.dev/v1alpha1",
		"kind":       "MigraineRelease",
		"metadata":   map[string]any{"name": "ha-convert", "namespace": namespace},
		"spec": map[string]any{
			"tag":    "v1.0.0",
			"source": map[string]any{"image": "example:v1"},
			"dsn":    map[string]any{"secretRef": map[string]any{"name": "db", "key": "dsn"}},
		},
	}
	objRaw, err := json.Marshal(alphaObj)
	Expect(err).NotTo(HaveOccurred())
	convReq := map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "ConversionReview",
		"request": map[string]any{
			"uid":               "e2e-convert-uid",
			"desiredAPIVersion": "migraine.gorangers.dev/v1beta1",
			"objects":           []json.RawMessage{objRaw},
		},
	}
	convResp := postWebhook(port, "/convert", convReq, caPEM)
	var convReview struct {
		Response struct {
			Result struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"result"`
			ConvertedObjects []json.RawMessage `json:"convertedObjects"`
		} `json:"response"`
	}
	Expect(json.Unmarshal(convResp, &convReview)).To(Succeed())
	Expect(convReview.Response.Result.Status).To(Equal("Success"), convReview.Response.Result.Message)
	Expect(convReview.Response.ConvertedObjects).To(HaveLen(1))

	// Exercise the validating admission webhook directly against this replica.
	betaObj := map[string]any{
		"apiVersion": "migraine.gorangers.dev/v1beta1",
		"kind":       "MigraineRelease",
		"metadata":   alphaObj["metadata"],
		"spec":       alphaObj["spec"],
	}
	mrRaw, err := json.Marshal(betaObj)
	Expect(err).NotTo(HaveOccurred())
	admReq := map[string]any{
		"apiVersion": "admission.k8s.io/v1",
		"kind":       "AdmissionReview",
		"request": map[string]any{
			"uid":       "e2e-adm-uid",
			"kind":      map[string]string{"group": "migraine.gorangers.dev", "version": "v1beta1", "kind": "MigraineRelease"},
			"operation": "CREATE",
			"object":    json.RawMessage(mrRaw),
		},
	}
	admResp := postWebhook(port, "/validate-migraine-gorangers-dev-v1beta1-migrainerelease", admReq, caPEM)
	var admReview struct {
		Response struct {
			Allowed bool `json:"allowed"`
		} `json:"response"`
	}
	Expect(json.Unmarshal(admResp, &admReview)).To(Succeed())
	Expect(admReview.Response.Allowed).To(BeTrue())
}

func postWebhook(port int, path string, payload any, caPEM []byte) []byte {
	body, err := json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred())
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("https://127.0.0.1:%d%s", port, path), bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: e2eTLSConfig(caPEM)}, Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "webhook %s returned %d: %s", path, resp.StatusCode, respBody)
	return respBody
}

func e2eCertSerial(certPEM []byte) *big.Int {
	block, _ := pem.Decode(certPEM)
	Expect(block).NotTo(BeNil())
	crt, err := x509.ParseCertificate(block.Bytes)
	Expect(err).NotTo(HaveOccurred())
	return crt.SerialNumber
}

func signE2EShortServingCert(t GinkgoTInterface, caPEM, caKeyPEM []byte) (certPEM, keyPEM []byte) {
	t.Helper()
	caCert, err := x509.ParseCertificate(e2ePEMBlock(caPEM).Bytes)
	Expect(err).NotTo(HaveOccurred())
	caKey, err := x509.ParsePKCS1PrivateKey(e2ePEMBlock(caKeyPEM).Bytes)
	Expect(err).NotTo(HaveOccurred())
	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())
	now := time.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		DNSNames:     []string{webhookServiceFQDN, webhookServiceFQDN + ".cluster.local"},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(10 * time.Minute),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, caCert, &srvKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(srvKey)})
}

func e2ePEMBlock(data []byte) *pem.Block {
	b, _ := pem.Decode(data)
	Expect(b).NotTo(BeNil())
	return b
}

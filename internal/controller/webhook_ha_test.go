/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/thegorangers/migraine-operator/internal/webhookcert"
)

// TestWebhookServesOnNonLeader spins up two managers sharing a leader-election
// lease, each with a webhook server on its own free port and a no-op
// validating handler. Posts a synthetic AdmissionReview to the non-leader's
// webhook port and asserts the non-leader still answers — proving the webhook
// is not leader-gated. Regression guard against accidentally marking the
// webhook server NeedLeaderElection: true in the future.
func TestWebhookServesOnNonLeader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping envtest-backed HA webhook test in -short mode")
	}

	cfg := startEnvtestLocal(t)

	port1, port2 := freePort(t), freePort(t)
	certDir1 := genCertDir(t)
	certDir2 := genCertDir(t)

	var leader1, leader2 atomic.Bool
	mgr1 := mkWebhookMgr(t, cfg, port1, certDir1, &leader1)
	mgr2 := mkWebhookMgr(t, cfg, port2, certDir2, &leader2)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() { _ = mgr1.Start(ctx) }()
	go func() { _ = mgr2.Start(ctx) }()

	require.Eventually(t, func() bool {
		return leader1.Load() || leader2.Load()
	}, 30*time.Second, 500*time.Millisecond, "no leader elected within 30s")

	nonLeaderPort := port2
	if leader2.Load() {
		nonLeaderPort = port1
	}

	// Webhook listener binds during mgr.Start. Allow extra time after lease
	// acquisition for the non-leader's server to fully bind.
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", nonLeaderPort), 200*time.Millisecond)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 10*time.Second, 200*time.Millisecond, "non-leader webhook port did not bind")

	resp, body := postAdmission(t, nonLeaderPort)
	assert.Equal(t, http.StatusOK, resp.StatusCode,
		"non-leader webhook must respond; got %d body=%s", resp.StatusCode, body)
}

// TestNonLeaderWebhookCertRotation spins up two leader-elected managers, each
// running a leader-gated cert-controller rotator, a non-leader-gated
// webhookcert.Syncer, and a webhook server on its own CertDir. Rotating the
// Secret must propagate to BOTH replicas' disk and live TLS listeners without
// restarting either manager, and the surviving replica must keep serving after
// the leader stops.
func TestNonLeaderWebhookCertRotation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping envtest-backed HA rotation test in -short mode")
	}

	cfg := startEnvtestLocal(t)
	cl, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)

	const dnsName = "127.0.0.1.test.svc"
	extraDNS := []string{"localhost", "127.0.0.1"}
	secretKey := types.NamespacedName{Namespace: "default", Name: "webhook-ha-rotation-cert"}

	caPEM, caKeyPEM, certPEM, keyPEM, err := webhookcert.GenerateChain(dnsName, extraDNS)
	require.NoError(t, err)
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: secretKey.Namespace, Name: secretKey.Name},
		Data: map[string][]byte{
			"ca.crt":  caPEM,
			"ca.key":  caKeyPEM,
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}
	require.NoError(t, cl.Create(context.Background(), sec))
	initialSerial := certSerial(t, certPEM)

	port1, port2 := freePort(t), freePort(t)
	certDir1, certDir2 := t.TempDir(), t.TempDir()
	require.NoError(t, webhookcert.WriteCertFiles(certDir1, certPEM, keyPEM, caPEM))
	require.NoError(t, webhookcert.WriteCertFiles(certDir2, certPEM, keyPEM, caPEM))

	var leader1, leader2 atomic.Bool
	mgr1 := mkRotatingWebhookMgr(t, cfg, secretKey, dnsName, extraDNS, port1, certDir1, &leader1)
	mgr2 := mkRotatingWebhookMgr(t, cfg, secretKey, dnsName, extraDNS, port2, certDir2, &leader2)

	rootCtx, cancelAll := context.WithCancel(context.Background())
	t.Cleanup(cancelAll)
	ctx1, cancel1 := context.WithCancel(rootCtx)
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(rootCtx)
	defer cancel2()

	go func() { _ = mgr1.Start(ctx1) }()
	go func() { _ = mgr2.Start(ctx2) }()

	require.Eventually(t, func() bool {
		return leader1.Load() != leader2.Load()
	}, 30*time.Second, 200*time.Millisecond, "expected exactly one leader within 30s")

	// Replace the serving cert with one expiring in 10 minutes. The leader's
	// rotator (90-day lookahead) must rotate tls.crt/tls.key in the Secret.
	shortCert, shortKey := signShortLivedServingCert(t, caPEM, caKeyPEM, dnsName, extraDNS, 10*time.Minute)
	require.Eventually(t, func() bool {
		var cur corev1.Secret
		if getErr := cl.Get(context.Background(), secretKey, &cur); getErr != nil {
			return false
		}
		cur.Data["tls.crt"] = shortCert
		cur.Data["tls.key"] = shortKey
		return cl.Update(context.Background(), &cur) == nil
	}, 5*time.Second, 200*time.Millisecond)

	var rotatedCA, rotatedCert, rotatedKey []byte
	var rotatedSerial *big.Int
	require.Eventually(t, func() bool {
		var cur corev1.Secret
		if getErr := cl.Get(context.Background(), secretKey, &cur); getErr != nil {
			return false
		}
		// cert-controller hardcodes SerialNumber=1 on rotation, so compare the
		// PEM bytes against the short-lived cert we injected rather than the
		// serial number.
		if bytes.Equal(cur.Data["tls.crt"], shortCert) || certSerial(t, cur.Data["tls.crt"]).Cmp(initialSerial) == 0 {
			return false
		}
		rotatedCA, rotatedCert, rotatedKey = cur.Data["ca.crt"], cur.Data["tls.crt"], cur.Data["tls.key"]
		rotatedSerial = certSerial(t, rotatedCert)
		return true
	}, 20*time.Second, 200*time.Millisecond, "leader did not rotate the near-expiry serving cert")

	// Both replicas — leader and non-leader — must serve the rotated cert over
	// verified TLS and answer admissions without a pod restart.
	for _, tc := range []struct {
		port    int
		certDir string
	}{{port1, certDir1}, {port2, certDir2}} {
		require.Eventually(t, func() bool {
			got, dialErr := servedSerial(tc.port, rotatedCA)
			if dialErr != nil || got == nil || got.Cmp(rotatedSerial) != 0 {
				diskSerial := certSerial(t, readFileBytes(t, filepath.Join(tc.certDir, "tls.crt")))
				t.Logf("port %d waiting for rotated cert: dialErr=%v served=%v want=%v disk=%v",
					tc.port, dialErr, got, rotatedSerial, diskSerial)
				return false
			}
			return true
		}, 15*time.Second, 200*time.Millisecond, "replica on port %d did not reload rotated cert", tc.port)
		assert.Equal(t, rotatedCert, readFileBytes(t, filepath.Join(tc.certDir, "tls.crt")))
		assert.Equal(t, rotatedKey, readFileBytes(t, filepath.Join(tc.certDir, "tls.key")))
		assert.Equal(t, rotatedCA, readFileBytes(t, filepath.Join(tc.certDir, "ca.crt")))
		assert.Equal(t, http.StatusOK, postAdmissionVerified(t, tc.port, rotatedCA).StatusCode)
	}

	// Lose the leader: the surviving non-leader must keep serving the rotated
	// certificate and answering verified admissions without a restart.
	if leader1.Load() {
		cancel1()
	} else {
		cancel2()
	}
	survivingPort := port1
	if leader1.Load() {
		survivingPort = port2
	}
	time.Sleep(500 * time.Millisecond)
	survivingSerial, err := servedSerial(survivingPort, rotatedCA)
	require.NoError(t, err)
	assert.Equal(t, rotatedSerial, survivingSerial)
	assert.Equal(t, http.StatusOK, postAdmissionVerified(t, survivingPort, rotatedCA).StatusCode)
}

func mkRotatingWebhookMgr(
	t *testing.T,
	cfg *rest.Config,
	secretKey types.NamespacedName,
	dnsName string,
	extraDNS []string,
	port int,
	certDir string,
	leader *atomic.Bool,
) manager.Manager {
	t.Helper()
	certStore := &webhookcert.Store{}
	require.NoError(t, certStore.LoadFromDir(certDir))
	mgr, err := ctrl.NewManager(cfg, manager.Options{
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		LeaderElection:          true,
		LeaderElectionID:        "migraine-operator-webhook-rotation-test.gorangers.dev",
		LeaderElectionNamespace: "default",
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    port,
			CertDir: certDir,
			TLSOpts: []func(*tls.Config){certStore.ConfigureTLS},
		}),
	})
	require.NoError(t, err)

	require.NoError(t, rotator.AddRotator(mgr, &rotator.CertRotator{
		// Two managers share this test process, so each needs a distinct
		// controller name for controller-runtime's metrics registry.
		ControllerName:         fmt.Sprintf("cert-rotator-%d", port),
		SecretKey:              secretKey,
		CertDir:                certDir,
		CAName:                 "migraine-operator-ca",
		DNSName:                dnsName,
		ExtraDNSNames:          extraDNS,
		IsReady:                make(chan struct{}),
		RequireLeaderElection:  true,
		RotationCheckFrequency: 500 * time.Millisecond,
	}))
	require.NoError(t, mgr.Add(&webhookcert.Syncer{
		Client:    mgr.GetAPIReader(),
		SecretKey: secretKey,
		DNSName:   dnsName,
		CertDir:   certDir,
		Store:     certStore,
		Interval:  100 * time.Millisecond,
	}))

	mgr.GetWebhookServer().Register("/validate-noop", &webhook.Admission{
		Handler: admission.HandlerFunc(func(_ context.Context, _ admission.Request) admission.Response {
			return admission.Allowed("ok")
		}),
	})
	go func() {
		<-mgr.Elected()
		leader.Store(true)
	}()
	return mgr
}

func signShortLivedServingCert(
	t *testing.T,
	caPEM, caKeyPEM []byte,
	dnsName string,
	extraDNS []string,
	ttl time.Duration,
) (certPEM, keyPEM []byte) {
	t.Helper()
	caCert, err := x509.ParseCertificate(mustPEMBlock(t, caPEM).Bytes)
	require.NoError(t, err)
	caKey, err := x509.ParsePKCS1PrivateKey(mustPEMBlock(t, caKeyPEM).Bytes)
	require.NoError(t, err)
	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		DNSNames:     append([]string{dnsName}, extraDNS...),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(ttl),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, caCert, &srvKey.PublicKey, caKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(srvKey)})
}

func mustPEMBlock(t *testing.T, data []byte) *pem.Block {
	t.Helper()
	b, _ := pem.Decode(data)
	require.NotNil(t, b)
	return b
}

func certSerial(t *testing.T, certPEM []byte) *big.Int {
	t.Helper()
	crt, err := x509.ParseCertificate(mustPEMBlock(t, certPEM).Bytes)
	require.NoError(t, err)
	return crt.SerialNumber
}

func servedSerial(port int, caPEM []byte) (*big.Int, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse CA PEM")
	}
	dialer := &net.Dialer{Timeout: time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", fmt.Sprintf("127.0.0.1:%d", port), &tls.Config{
		RootCAs:    pool,
		ServerName: "127.0.0.1.test.svc",
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	peers := conn.ConnectionState().PeerCertificates
	if len(peers) == 0 {
		return nil, fmt.Errorf("no peer certificates")
	}
	return peers[0].SerialNumber, nil
}

func postAdmissionVerified(t *testing.T, port int, caPEM []byte) *http.Response {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))
	rev := &admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID:       "rotation-uid",
			Kind:      metav1.GroupVersionKind{Group: "migraine.gorangers.dev", Version: "v1beta1", Kind: "MigraineRelease"},
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte(`{}`)},
		},
	}
	body, err := json.Marshal(rev)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("https://127.0.0.1:%d/validate-noop", port), bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	clientHTTP := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:    pool,
			ServerName: "127.0.0.1.test.svc",
			MinVersion: tls.VersionTLS12,
		}},
		Timeout: 5 * time.Second,
	}
	resp, err := clientHTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	return resp
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

// mkWebhookMgr builds an envtest manager with leader election + webhook server.
// Mirrors leader_test.go::mkMgr (per-test closure), plus webhook wiring.
func mkWebhookMgr(t *testing.T, cfg *rest.Config, port int, certDir string, leader *atomic.Bool) manager.Manager {
	t.Helper()
	mgr, err := ctrl.NewManager(cfg, manager.Options{
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		LeaderElection:          true,
		LeaderElectionID:        "migraine-operator-webhook-ha-test.gorangers.dev",
		LeaderElectionNamespace: "default",
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    port,
			CertDir: certDir,
		}),
	})
	require.NoError(t, err)

	mgr.GetWebhookServer().Register("/validate-noop", &webhook.Admission{
		Handler: admission.HandlerFunc(func(_ context.Context, _ admission.Request) admission.Response {
			return admission.Allowed("ok")
		}),
	})

	go func() {
		<-mgr.Elected()
		leader.Store(true)
	}()
	return mgr
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

// genCertDir produces a self-signed cert chain via webhookcert.GenerateChain
// and writes tls.crt + tls.key to a t.TempDir suitable for webhook.Options{CertDir}.
func genCertDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	_, _, certPEM, keyPEM, err := webhookcert.GenerateChain("127.0.0.1.test.svc",
		[]string{"localhost", "127.0.0.1"})
	require.NoError(t, err)
	require.NoError(t, webhookcert.WriteCertFiles(dir, certPEM, keyPEM, nil))
	return dir
}

func postAdmission(t *testing.T, port int) (*http.Response, string) {
	t.Helper()
	rev := &admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "admission.k8s.io/v1",
			Kind:       "AdmissionReview",
		},
		Request: &admissionv1.AdmissionRequest{
			UID: "test-uid",
			Kind: metav1.GroupVersionKind{
				Group:   "migraine.gorangers.dev",
				Version: "v1beta1",
				Kind:    "MigraineRelease",
			},
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte(`{}`)},
		},
	}
	body, err := json.Marshal(rev)
	require.NoError(t, err)

	url := fmt.Sprintf("https://127.0.0.1:%d/validate-noop", port)
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   5 * time.Second,
	}
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

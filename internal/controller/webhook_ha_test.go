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
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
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

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

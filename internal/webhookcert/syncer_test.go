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

package webhookcert

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const testDNSName = "migraine-operator-webhook-service.migraine-operator-system.svc"

var secretKey = types.NamespacedName{Namespace: "migraine-operator-system", Name: "webhook-cert"}

func TestSyncerRotationUpdatesCertFiles(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	caPEM, caKey, cert1, key1, err := GenerateChain(testDNSName, nil)
	require.NoError(t, err)
	sec := &corev1.Secret{}
	sec.Namespace = secretKey.Namespace
	sec.Name = secretKey.Name
	sec.Data = map[string][]byte{
		"ca.crt":  caPEM,
		"ca.key":  caKey,
		"tls.crt": cert1,
		"tls.key": key1,
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sec).Build()
	certDir := t.TempDir()
	s := &Syncer{
		Client:    cl,
		SecretKey: secretKey,
		DNSName:   testDNSName,
		CertDir:   certDir,
	}

	require.NoError(t, s.SyncOnce(context.Background()))
	assertCertFiles(t, certDir, cert1, key1, caPEM)

	// Rotate the serving certificate (same CA, fresh key + serial).
	cert2, key2 := signServingCert(t, caPEM, caKey, testDNSName)
	sec.Data["tls.crt"] = cert2
	sec.Data["tls.key"] = key2
	require.NoError(t, cl.Update(context.Background(), sec))

	require.NoError(t, s.SyncOnce(context.Background()))
	assertCertFiles(t, certDir, cert2, key2, caPEM)
}

func TestSyncerPreservesLastValidCertOnErrors(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	caPEM, caKey, cert1, key1, err := GenerateChain(testDNSName, nil)
	require.NoError(t, err)
	sec := &corev1.Secret{}
	sec.Namespace = secretKey.Namespace
	sec.Name = secretKey.Name
	sec.Data = map[string][]byte{
		"ca.crt":  caPEM,
		"ca.key":  caKey,
		"tls.crt": cert1,
		"tls.key": key1,
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sec).Build()
	certDir := t.TempDir()
	s := &Syncer{
		Client:    cl,
		SecretKey: secretKey,
		DNSName:   testDNSName,
		CertDir:   certDir,
	}
	require.NoError(t, s.SyncOnce(context.Background()))

	_, _, cert2, _, err := GenerateChain(testDNSName, nil)
	require.NoError(t, err)

	t.Run("transient API read error", func(t *testing.T) {
		s.Client = errReader{err: apierrors.NewServiceUnavailable("apiserver restarting")}
		err := s.SyncOnce(context.Background())
		require.Error(t, err)
		assertCertFiles(t, certDir, cert1, key1, caPEM)
	})
	s.Client = cl

	t.Run("deleted secret", func(t *testing.T) {
		require.NoError(t, cl.Delete(context.Background(), sec))
		err := s.SyncOnce(context.Background())
		require.Error(t, err)
		assertCertFiles(t, certDir, cert1, key1, caPEM)
		restored := &corev1.Secret{}
		restored.Namespace = secretKey.Namespace
		restored.Name = secretKey.Name
		restored.Data = sec.Data
		require.NoError(t, cl.Create(context.Background(), restored))
		sec.ResourceVersion = restored.ResourceVersion
	})

	for _, tc := range []struct {
		name   string
		mutate func(data map[string][]byte)
	}{
		{"missing key", func(d map[string][]byte) { delete(d, "tls.key") }},
		{"garbage cert", func(d map[string][]byte) { d["tls.crt"] = []byte("not-pem") }},
		{"mismatched key", func(d map[string][]byte) { d["tls.crt"], d["tls.key"] = cert2, key1 }},
		{"wrong DNS SAN", func(d map[string][]byte) {
			otherCA, otherKey, otherCert, otherSrvKey, genErr := GenerateChain("other.svc", nil)
			require.NoError(t, genErr)
			d["ca.crt"], d["ca.key"] = otherCA, otherKey
			d["tls.crt"], d["tls.key"] = otherCert, otherSrvKey
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := sec.DeepCopy()
			tc.mutate(broken.Data)
			require.NoError(t, cl.Update(context.Background(), broken))
			require.Error(t, s.SyncOnce(context.Background()))
			assertCertFiles(t, certDir, cert1, key1, caPEM)

			sec.ResourceVersion = broken.ResourceVersion
			require.NoError(t, cl.Update(context.Background(), sec))
		})
	}

	// Leave no temporary files behind after failed or successful syncs.
	entries, err := os.ReadDir(certDir)
	require.NoError(t, err)
	assert.Len(t, entries, 3)
}

func TestSyncerRunsOnEveryReplicaWithoutLeaderElection(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	caPEM, caKey, cert1, key1, err := GenerateChain(testDNSName, nil)
	require.NoError(t, err)
	sec := &corev1.Secret{}
	sec.Namespace = secretKey.Namespace
	sec.Name = secretKey.Name
	sec.Data = map[string][]byte{
		"ca.crt":  caPEM,
		"ca.key":  caKey,
		"tls.crt": cert1,
		"tls.key": key1,
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sec).Build()
	certDir := t.TempDir()

	var r manager.Runnable = &Syncer{
		Client:    cl,
		SecretKey: secretKey,
		DNSName:   testDNSName,
		CertDir:   certDir,
		Interval:  10 * time.Millisecond,
	}
	leaderGated, ok := r.(interface{ NeedLeaderElection() bool })
	require.True(t, ok, "Syncer must report NeedLeaderElection explicitly")
	assert.False(t, leaderGated.NeedLeaderElection())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()

	require.Eventually(t, func() bool {
		got, readErr := os.ReadFile(filepath.Join(certDir, "tls.crt"))
		return readErr == nil && string(got) == string(cert1)
	}, 2*time.Second, 10*time.Millisecond)

	cert2, key2 := signServingCert(t, caPEM, caKey, testDNSName)
	sec.Data["tls.crt"] = cert2
	sec.Data["tls.key"] = key2
	require.NoError(t, cl.Update(context.Background(), sec))

	require.Eventually(t, func() bool {
		got, readErr := os.ReadFile(filepath.Join(certDir, "tls.key"))
		return readErr == nil && string(got) == string(key2)
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Syncer.Start did not stop after context cancellation")
	}
}

func TestSyncerRejectsMissingConfiguration(t *testing.T) {
	s := &Syncer{}
	require.Error(t, s.Start(context.Background()))
}

type errReader struct {
	err error
}

func (e errReader) Get(_ context.Context, _ types.NamespacedName, _ client.Object, _ ...client.GetOption) error {
	return e.err
}

func (e errReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return e.err
}

func assertCertFiles(t *testing.T, dir string, cert, key, ca []byte) {
	t.Helper()
	for name, want := range map[string][]byte{
		"tls.crt": cert,
		"tls.key": key,
		"ca.crt":  ca,
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err, "read %s", name)
		assert.Truef(t, string(got) == string(want), "%s content mismatch", name)
	}
}

func signServingCert(t *testing.T, caPEM, caKeyPEM []byte, dnsName string) (certPEM, keyPEM []byte) {
	t.Helper()
	caBlock, _ := pem.Decode(caPEM)
	require.NotNil(t, caBlock)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	require.NoError(t, err)
	keyBlock, _ := pem.Decode(caKeyPEM)
	require.NotNil(t, keyBlock)
	caKey, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes)
	require.NoError(t, err)

	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		DNSNames:     []string{dnsName},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &srvKey.PublicKey, caKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(srvKey)})
}

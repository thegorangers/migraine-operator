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

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"time"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	migrainev1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
	"github.com/thegorangers/migraine-operator/internal/controller"
	webhookv1beta1 "github.com/thegorangers/migraine-operator/internal/webhook/v1beta1"
	// +kubebuilder:scaffold:imports
)

// Bundle-resolved names: defaults match the default kustomize render of
// config/default (namespace=migraine-operator-system, namePrefix=
// migraine-operator-). Each can be overridden via env so downstream
// consumers who change kustomize namePrefix/namespace don't need to
// patch the binary.
const (
	webhookCertDir           = "/tmp/k8s-webhook-server/serving-certs"
	conversionWebhookCRDName = "migrainereleases.migraine.gorangers.dev"

	defaultSecretName     = "migraine-operator-webhook-server-cert"
	defaultServiceName    = "migraine-operator-webhook-service"
	defaultMutatingName   = "migraine-operator-mutating-webhook-configuration"
	defaultValidatingName = "migraine-operator-validating-webhook-configuration"
)

//nolint:lll // kubebuilder markers must be on single lines
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;update;patch

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(migrainev1alpha1.AddToScheme(scheme))
	utilruntime.Must(migrainev1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool

	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"The address the metrics endpoint binds to. Use :8080 for HTTP, or leave as 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager.")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "migraine-operator.gorangers.dev",
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// Embedded webhook cert lifecycle. Generates a self-signed CA + serving
	// cert on first start, persists them in a Secret for cross-replica /
	// cross-restart reuse, writes serving cert+key to CertDir for the
	// webhook server, and patches the resulting caBundle into the two
	// AdmissionWebhookConfigurations and the CRD conversion stanza.
	//
	// Replaces the cert-manager dependency that v1.0 required. The operator
	// now boots out-of-the-box on any cluster: no Issuer, no Certificate,
	// no kustomize replacements for namespace/namePrefix.
	ns, err := getPodNamespace()
	if err != nil {
		setupLog.Error(err, "Failed to resolve operator namespace")
		os.Exit(1)
	}
	secretName := envOr("WEBHOOK_SECRET_NAME", defaultSecretName)
	serviceName := envOr("WEBHOOK_SERVICE_NAME", defaultServiceName)
	mutatingName := envOr("MUTATING_WEBHOOK_NAME", defaultMutatingName)
	validatingName := envOr("VALIDATING_WEBHOOK_NAME", defaultValidatingName)
	// Provision (or reload) the webhook serving cert BEFORE mgr.Start.
	// controller-runtime's webhook server reads tls.crt/tls.key at startup
	// and errors out if they're missing — cert-controller's rotator only
	// runs as a Runnable inside mgr.Start, too late to satisfy that read.
	// This bootstrap reads the persistent Secret if it has a valid cert
	// matching the current DNS; otherwise it generates a fresh CA + serving
	// cert with the correct SANs and writes both to the Secret and CertDir.
	// cert-controller's ReconcileWH (started inside mgr.Start) then injects
	// the resulting CA bundle into the webhook configs + CRD conversion.
	if err := ensureWebhookCert(context.Background(), ns, secretName, serviceName, webhookCertDir); err != nil {
		setupLog.Error(err, "Failed to provision webhook serving cert")
		os.Exit(1)
	}
	if err := rotator.AddRotator(mgr, &rotator.CertRotator{
		SecretKey: types.NamespacedName{
			Namespace: ns,
			Name:      secretName,
		},
		CertDir:        webhookCertDir,
		CAName:         "migraine-operator-ca",
		CAOrganization: "thegorangers",
		DNSName:        fmt.Sprintf("%s.%s.svc", serviceName, ns),
		ExtraDNSNames: []string{
			fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, ns),
		},
		IsReady: make(chan struct{}),
		Webhooks: []rotator.WebhookInfo{
			{Name: mutatingName, Type: rotator.Mutating},
			{Name: validatingName, Type: rotator.Validating},
			{Name: conversionWebhookCRDName, Type: rotator.CRDConversion},
		},
		RequireLeaderElection: true,
	}); err != nil {
		setupLog.Error(err, "Failed to set up webhook cert rotation")
		os.Exit(1)
	}

	if err := (&controller.MigraineReleaseReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("migrainerelease-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "MigraineRelease")
		os.Exit(1)
	}
	if err := (&webhookv1beta1.MigraineReleaseValidator{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create validating webhook")
		os.Exit(1)
	}
	if err := (&webhookv1beta1.MigraineReleaseDefaulter{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create defaulting webhook")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// envOr returns os.Getenv(key) if non-empty, else fallback.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ensureWebhookCert provisions (or reloads) the webhook serving cert before
// the manager starts. If the Secret already holds a valid CA + serving cert
// matching the current DNS, those are written to disk. Otherwise a fresh
// self-signed CA + serving cert are generated, stored in the Secret, and
// written to disk.
func ensureWebhookCert(ctx context.Context, ns, secretName, serviceName, certDir string) error {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("get rest config: %w", err)
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("build client: %w", err)
	}

	dnsName := fmt.Sprintf("%s.%s.svc", serviceName, ns)
	extraDNS := dnsName + ".cluster.local"

	var sec corev1.Secret
	secretMissing := false
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: secretName}, &sec); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get webhook cert secret %s/%s: %w", ns, secretName, err)
		}
		// First start: the Secret does not exist yet. We'll fall through
		// to generate a fresh CA + serving cert and Create the Secret
		// below. Without this branch the operator wedges in CrashLoop on
		// any fresh deploy until an operator manually pre-creates the
		// Secret.
		secretMissing = true
		sec.Namespace = ns
		sec.Name = secretName
	}

	if !secretMissing {
		if certPEM, keyPEM, caPEM, ok := readValidCertFromSecret(sec, dnsName); ok {
			return writeCertFiles(certDir, certPEM, keyPEM, caPEM)
		}
	}

	caPEM, caKeyPEM, certPEM, keyPEM, err := generateCertChain(dnsName, []string{extraDNS})
	if err != nil {
		return fmt.Errorf("generate cert chain: %w", err)
	}
	if sec.Data == nil {
		sec.Data = map[string][]byte{}
	}
	sec.Data["ca.crt"] = caPEM
	sec.Data["ca.key"] = caKeyPEM
	sec.Data["tls.crt"] = certPEM
	sec.Data["tls.key"] = keyPEM
	if secretMissing {
		if err := cl.Create(ctx, &sec); err != nil {
			return fmt.Errorf("create cert secret %s/%s: %w", ns, secretName, err)
		}
	} else {
		if err := cl.Update(ctx, &sec); err != nil {
			return fmt.Errorf("write cert to secret: %w", err)
		}
	}
	return writeCertFiles(certDir, certPEM, keyPEM, caPEM)
}

func readValidCertFromSecret(sec corev1.Secret, dnsName string) (cert, key, ca []byte, ok bool) {
	cert = sec.Data["tls.crt"]
	key = sec.Data["tls.key"]
	ca = sec.Data["ca.crt"]
	if len(cert) == 0 || len(key) == 0 || len(ca) == 0 {
		return nil, nil, nil, false
	}
	block, _ := pem.Decode(cert)
	if block == nil {
		return nil, nil, nil, false
	}
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, nil, false
	}
	now := time.Now()
	if now.Before(parsed.NotBefore) || now.After(parsed.NotAfter.Add(-7*24*time.Hour)) {
		return nil, nil, nil, false
	}
	if slices.Contains(parsed.DNSNames, dnsName) {
		return cert, key, ca, true
	}
	return nil, nil, nil, false
}

func generateCertChain(dnsName string, extraDNS []string) (caPEM, caKeyPEM, certPEM, keyPEM []byte, err error) {
	now := time.Now()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "migraine-operator-ca", Organization: []string{"thegorangers"}},
		// DNSNames must include the CA name: cert-controller's validCACert
		// verifies the CA cert with VerifyOptions.DNSName = CAName. Without
		// this SAN the rotator treats our bootstrap CA as invalid, generates
		// its own, and injects a CA bundle that doesn't match the serving
		// cert the webhook server already loaded — TLS verification fails.
		DNSNames:              []string{"migraine-operator-ca"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     append([]string{dnsName}, extraDNS...),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(caKey)})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(srvKey)})
	return caPEM, caKeyPEM, certPEM, keyPEM, nil
}

func writeCertFiles(certDir string, cert, key, ca []byte) error {
	if err := os.MkdirAll(certDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(certDir, "tls.crt"), cert, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(certDir, "tls.key"), key, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(certDir, "ca.crt"), ca, 0o600)
}

// getPodNamespace resolves the namespace the operator is running in. The pod
// must mount the downward API value into POD_NAMESPACE (manager.yaml does this
// from v1.1 onward). The k8s service-account namespace file is the historical
// fallback but is unreliable on minimal images.
func getPodNamespace() (string, error) {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns, nil
	}
	data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "", fmt.Errorf("POD_NAMESPACE env unset and serviceaccount/namespace unreadable: %w", err)
	}
	ns := string(data)
	if ns == "" {
		return "", fmt.Errorf("serviceaccount/namespace file empty")
	}
	return ns, nil
}

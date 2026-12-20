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
	"crypto/tls"
	"flag"
	"fmt"
	"os"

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
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	migrainev1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
	"github.com/thegorangers/migraine-operator/internal/controller"
	webhookv1 "github.com/thegorangers/migraine-operator/internal/webhook/v1"
	"github.com/thegorangers/migraine-operator/internal/webhookcert"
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
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch,namespace=system
// cert-controller watches all webhook configurations via an informer (list/watch),
// then updates only the two CA-injected configurations by name. Keep list/watch
// unscoped and restrict write verbs to the rendered resourceNames (custom
// namePrefix or MUTATING_WEBHOOK_NAME / VALIDATING_WEBHOOK_NAME overrides must
// update these resourceNames to match).
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations,verbs=get;list;watch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations,verbs=update;patch,resourceNames=migraine-operator-mutating-webhook-configuration;migraine-operator-validating-webhook-configuration
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;update;patch

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(migrainev1alpha1.AddToScheme(scheme))
	utilruntime.Must(migrainev1beta1.AddToScheme(scheme))
	utilruntime.Must(migrainev1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var watchNamespacesRaw string

	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"The address the metrics endpoint binds to. Use :8080 for HTTP, or leave as 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager.")
	flag.StringVar(&watchNamespacesRaw, "watch-namespaces", "",
		"Comma-separated namespaces to watch. Leave empty to watch all namespaces (cluster-wide).")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	watchNamespaces, err := parseWatchNamespaces(watchNamespacesRaw)
	if err != nil {
		setupLog.Error(err, "Invalid watch namespaces")
		os.Exit(1)
	}

	// certStore serves webhook TLS from an atomic certificate+key snapshot.
	// Syncer publishes each rotated pair after the CertDir commit, so TLS
	// handshakes never observe a half-updated pair from sequential file renames.
	certStore := &webhookcert.Store{}
	mgrOpts := managerOptions(watchNamespaces)
	mgrOpts.Metrics.BindAddress = metricsAddr
	mgrOpts.HealthProbeBindAddress = probeAddr
	mgrOpts.LeaderElection = enableLeaderElection
	mgrOpts.WebhookServer = webhook.NewServer(webhook.Options{
		TLSOpts: []func(*tls.Config){certStore.ConfigureTLS},
	})

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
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
	if err := certStore.LoadFromDir(webhookCertDir); err != nil {
		setupLog.Error(err, "Failed to load webhook serving cert")
		os.Exit(1)
	}
	// Webhook server is NOT gated on leader election: controller-runtime's
	// webhook.Server implements manager.Runnable WITHOUT NeedLeaderElection()=true,
	// so it starts on every replica. This is critical for HA — kube-apiserver's
	// admission timeout (~10s) is shorter than a typical leader failover window
	// (15-30s), so non-leader replicas MUST keep serving admissions to avoid
	// blocking apply during a leader switch.
	//
	// cert-controller's rotator IS leader-gated (RequireLeaderElection: true
	// below) — only the leader rotates the cert stored in the Secret. Every
	// replica (leader and non-leader) runs webhookcert.Syncer, which stages all
	// three PEMs into the writable emptyDir CertDir (rolling back on partial
	// failure) and atomically publishes the new keypair into certStore, which
	// the webhook server's GetCertificate serves without a pod restart.
	//
	// Regression test: internal/controller/webhook_ha_test.go.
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
	if err := mgr.Add(&webhookcert.Syncer{
		// Uncached reader: in namespaced mode the operator namespace may not
		// be part of the manager cache's WATCH_NAMESPACES.
		Client: mgr.GetAPIReader(),
		SecretKey: types.NamespacedName{
			Namespace: ns,
			Name:      secretName,
		},
		DNSName: fmt.Sprintf("%s.%s.svc", serviceName, ns),
		CertDir: webhookCertDir,
		Store:   certStore,
	}); err != nil {
		setupLog.Error(err, "Failed to set up webhook cert syncer")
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
	if err := webhookv1.SetupMigraineReleaseWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create webhook", "webhook", "MigraineRelease")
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
	if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		setupLog.Error(err, "unable to set up webhook readiness check")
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
		if certPEM, keyPEM, caPEM, ok := webhookcert.ReadValidCertFromSecret(sec, dnsName); ok {
			return webhookcert.WriteCertFiles(certDir, certPEM, keyPEM, caPEM)
		}
	}

	caPEM, caKeyPEM, certPEM, keyPEM, err := webhookcert.GenerateChain(dnsName, []string{extraDNS})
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
	return webhookcert.WriteCertFiles(certDir, certPEM, keyPEM, caPEM)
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

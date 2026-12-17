package controller_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	"github.com/thegorangers/migraine-operator/internal/controller"
)

// TestNamespacedWatchScope verifies against a real API server that a manager
// with cache.Options.DefaultNamespaces reconciles releases only inside the
// configured namespaces, and that cache-backed reads cannot observe releases
// or Secrets in unwatched namespaces. The webhook certificate lifecycle uses
// its own operator-namespace client/cache, so it keeps working independently
// of the watched release namespaces.
func TestNamespacedWatchScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping envtest-backed namespaced watch test in -short mode")
	}

	cfg := startEnvtestLocal(t)

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, migrainev1alpha1.AddToScheme(scheme))

	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := context.Background()

	for _, ns := range []string{"watched-ns", "unwatched-ns", "operator-ns"} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}))
	}

	for _, tc := range []struct{ name, ns string }{
		{name: "inside", ns: "watched-ns"},
		{name: "outside", ns: "unwatched-ns"},
	} {
		require.NoError(t, admin.Create(ctx, &migrainev1alpha1.MigraineRelease{
			ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: tc.ns},
			Spec: migrainev1alpha1.MigraineReleaseSpec{
				Tag: "v1.0.0",
				Source: migrainev1alpha1.SourceSpec{
					Image: "registry.example.com/svc",
					Path:  "/migrations",
				},
				DSN: migrainev1alpha1.DSNSpec{
					SecretRef: migrainev1alpha1.SecretKeyRef{Name: "db", Key: "dsn"},
				},
			},
		}))
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{"watched-ns": {}},
		},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)
	require.NoError(t, (&controller.MigraineReleaseReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("namespaced-test"),
	}).SetupWithManager(mgr))

	mgrCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() {
		if err := mgr.Start(mgrCtx); err != nil {
			t.Errorf("manager exited with error: %v", err)
		}
	}()
	require.True(t, mgr.GetCache().WaitForCacheSync(mgrCtx), "manager cache did not sync")

	key := func(name, ns string) types.NamespacedName { return types.NamespacedName{Name: name, Namespace: ns} }

	require.Eventually(t, func() bool {
		var rel migrainev1alpha1.MigraineRelease
		if err := admin.Get(ctx, key("inside", "watched-ns"), &rel); err != nil {
			return false
		}
		return slices.Contains(rel.Finalizers, "migraine.gorangers.dev/migration-protection")
	}, 15*time.Second, 250*time.Millisecond, "release in watched namespace was not reconciled")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var rel migrainev1alpha1.MigraineRelease
		require.NoError(t, admin.Get(ctx, key("outside", "unwatched-ns"), &rel))
		require.Empty(t, rel.Finalizers, "release outside watch list must not be reconciled")
		require.Empty(t, rel.Status.Phase, "release outside watch list must not get status updates")
		time.Sleep(250 * time.Millisecond)
	}

	var cachedList migrainev1alpha1.MigraineReleaseList
	require.NoError(t, mgr.GetClient().List(ctx, &cachedList))
	require.Len(t, cachedList.Items, 1)
	assert.Equal(t, "watched-ns", cachedList.Items[0].Namespace)

	err = mgr.GetClient().Get(ctx, key("outside", "unwatched-ns"), &migrainev1alpha1.MigraineRelease{})
	require.Error(t, err, "cache-backed Get must not read releases in unwatched namespaces")
	assert.Contains(t, err.Error(), "unknown namespace")

	var cachedSecrets corev1.SecretList
	err = mgr.GetClient().List(ctx, &cachedSecrets, client.InNamespace("unwatched-ns"))
	require.Error(t, err, "cache-backed Secret List must not read unwatched namespaces")

	// The operator namespace is not a watched release namespace; the embedded
	// certificate bootstrap (cmd/main.go ensureWebhookCert) talks to the API
	// server directly so cert Secret access still succeeds there.
	certSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "migraine-operator-webhook-server-cert", Namespace: "operator-ns"},
		Data:       map[string][]byte{"ca.crt": []byte("test-ca")},
	}
	require.NoError(t, admin.Create(ctx, certSecret))
	gotCert := &corev1.Secret{}
	require.NoError(t, admin.Get(ctx, key("migraine-operator-webhook-server-cert", "operator-ns"), gotCert))
	assert.Equal(t, []byte("test-ca"), gotCert.Data["ca.crt"])

	err = mgr.GetClient().Get(ctx, key("migraine-operator-webhook-server-cert", "operator-ns"), &corev1.Secret{})
	require.Error(t, err, "unwatched operator namespace is not exposed through the release cache")
}

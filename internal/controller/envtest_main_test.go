package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// TestMain runs the package's tests against a real API server.
//
// It exists because the fake client accepts objects a cluster refuses. Asked
// to create a ConfigMap named "svc-migrations-sha256:ebe26" it returns no
// error at all — verified — while every such create failed in the cluster on
// name validation. Tests that build object names, labels or selectors have to
// be told no by something that actually says no.
func TestMain(m *testing.M) {
	if err := migrainev1alpha1.AddToScheme(scheme.Scheme); err != nil {
		fmt.Fprintln(os.Stderr, "add scheme:", err)
		os.Exit(1)
	}

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	if dir := getFirstFoundEnvTestBinaryDir(); dir != "" {
		env.BinaryAssetsDirectory = dir
	}

	restCfg, err := env.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start envtest:", err)
		os.Exit(1)
	}

	cfg = restCfg

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme}) //nolint:exhaustruct
	if err != nil {
		fmt.Fprintln(os.Stderr, "build client:", err)
		_ = env.Stop()
		os.Exit(1)
	}

	testEnv = env

	code := m.Run()

	_ = env.Stop()

	os.Exit(code)
}

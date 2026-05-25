package helmstoragecmd

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/spf13/cobra"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

// withFakeClient swaps newKubeClientFn for the duration of a test.
func withFakeClient(t *testing.T, kc kubernetes.Interface) func() {
	t.Helper()
	prev := newKubeClientFn
	newKubeClientFn = func(_ *cobra.Command) (kubernetes.Interface, error) { return kc, nil }
	return func() { newKubeClientFn = prev }
}

// newRootForTest produces a cobra root mirroring real `migrainectl` enough for
// subcommands to find their persistent flags.
func newRootForTest() *cobra.Command {
	c := &cobra.Command{Use: "migrainectl"}
	c.PersistentFlags().String("kubeconfig", "", "")
	c.PersistentFlags().String("context", "", "")
	c.PersistentFlags().BoolP("verbose", "v", false, "")
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.AddCommand(New())
	return c
}

// realisticHelmSecret encodes a payload via the public hs.Encode so the in-memory
// Release fixture's manifest round-trips cleanly. We only assert on `manifest`
// in cmd-level tests; richer field preservation is covered in internal/helmstorage tests.
func realisticHelmSecret(t *testing.T, name, ns, release, status, version, manifest string) *corev1.Secret {
	t.Helper()
	r := &hs.Release{Manifest: manifest}
	raw, err := hs.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{
				"owner": "helm", "name": release, "status": status, "version": version,
			},
		},
		Type: "helm.sh/release.v1",
		Data: map[string][]byte{"release": raw},
	}
}

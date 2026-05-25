package helmstoragecmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPatchCmdDryRunPrintsDiffNoWrite(t *testing.T) {
	manifest := "apiVersion: old/v1\n"
	sec := realisticHelmSecret(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1", manifest)
	origPayload := sec.Data["release"]
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"helm-storage", "patch", "foo", "-n", "ns", "--replace", "old/=new/", "--dry-run"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "-apiVersion: old/v1") {
		t.Errorf("missing old line in diff: %q", out.String())
	}
	if !strings.Contains(out.String(), "+apiVersion: new/v1") {
		t.Errorf("missing new line in diff: %q", out.String())
	}
	got, _ := kc.CoreV1().Secrets("ns").Get(context.Background(), sec.Name, metav1.GetOptions{})
	if !bytes.Equal(got.Data["release"], origPayload) {
		t.Error("dry-run mutated secret")
	}
}

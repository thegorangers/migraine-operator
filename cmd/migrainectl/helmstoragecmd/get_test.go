package helmstoragecmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
)

func TestGetOutputsManifest(t *testing.T) {
	manifest := "apiVersion: foo.example.com/v1\nkind: Bar\n"
	sec := realisticHelmSecret(t, "sh.helm.release.v1.foo.v7", "ns", "foo", "deployed", "7", manifest)
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"helm-storage", "get", "foo", "-n", "ns", "-o", "manifest"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), manifest) {
		t.Errorf("manifest missing from output: %q", out.String())
	}
}

func TestGetOutputJSON(t *testing.T) {
	sec := realisticHelmSecret(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1", "x: y\n")
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"helm-storage", "get", "foo", "-n", "ns", "-o", "json"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"manifest"`) {
		t.Errorf("expected JSON object with manifest key, got %q", out.String())
	}
}

func TestGetOutputYAML(t *testing.T) {
	sec := realisticHelmSecret(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1", "x: y\n")
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"helm-storage", "get", "foo", "-n", "ns", "-o", "yaml"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "manifest:") {
		t.Errorf("expected YAML with manifest: key, got %q", out.String())
	}
}

func TestGetWithRevisionPicksThatRevision(t *testing.T) {
	v1 := realisticHelmSecret(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "superseded", "1", "old-manifest\n")
	v2 := realisticHelmSecret(t, "sh.helm.release.v1.foo.v2", "ns", "foo", "deployed", "2", "new-manifest\n")
	kc := fake.NewSimpleClientset(v1, v2)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"helm-storage", "get", "foo", "-n", "ns", "-o", "manifest", "--revision", "1"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "old-manifest") {
		t.Errorf("expected v1 manifest, got %q", out.String())
	}
}

func TestGetNotFoundReturnsExitCode2(t *testing.T) {
	kc := fake.NewSimpleClientset()
	defer withFakeClient(t, kc)()
	root := newRootForTest()
	root.SetArgs([]string{"helm-storage", "get", "missing", "-n", "ns", "-o", "manifest"})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	var x *exiterr.Err
	if !errors.As(err, &x) || x.Code != 2 {
		t.Fatalf("expected exiterr.Err with Code=2, got %T %v", err, err)
	}
}

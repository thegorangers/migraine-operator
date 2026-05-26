package helmstoragecmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func readManifest(t *testing.T, kc *fake.Clientset, ns, name string) string {
	t.Helper()
	s, err := kc.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := hs.Decode(s.Data["release"])
	if err != nil {
		t.Fatal(err)
	}
	return r.Manifest
}

func TestFixAPIVersionSingleRelease(t *testing.T) {
	sec := realisticHelmSecret(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		"apiVersion: old.example.com/v1\n")
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	root.SetArgs([]string{"helm-storage", "fix-apiversion",
		"--release", "foo", "-n", "ns",
		"--from", "old.example.com", "--to", "new.example.com"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readManifest(t, kc, "ns", sec.Name); !strings.Contains(got, "new.example.com") {
		t.Errorf("not updated: %q", got)
	}
}

func TestFixAPIVersionAllNamespaces(t *testing.T) {
	kc := fake.NewSimpleClientset(
		realisticHelmSecret(t, "sh.helm.release.v1.a.v1", "ns1", "a", "deployed", "1", "apiVersion: old.x/v1\n"),
		realisticHelmSecret(t, "sh.helm.release.v1.b.v1", "ns2", "b", "deployed", "1", "apiVersion: old.x/v1\n"),
	)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	root.SetArgs([]string{"helm-storage", "fix-apiversion", "--all-namespaces",
		"--from", "old.x", "--to", "new.x"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readManifest(t, kc, "ns1", "sh.helm.release.v1.a.v1"), "new.x") {
		t.Error("ns1 not patched")
	}
	if !strings.Contains(readManifest(t, kc, "ns2", "sh.helm.release.v1.b.v1"), "new.x") {
		t.Error("ns2 not patched")
	}
}

func TestFixAPIVersionAllNamespacesPartialFailure(t *testing.T) {
	kc := fake.NewSimpleClientset(
		realisticHelmSecret(t, "sh.helm.release.v1.a.v1", "ns1", "a", "deployed", "1", "apiVersion: old.x/v1\n"),
		realisticHelmSecret(t, "sh.helm.release.v1.b.v1", "ns2", "b", "deployed", "1", "apiVersion: old.x/v1\n"),
	)
	kc.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "ns2" {
			return true, nil, errors.New("admission webhook denied")
		}
		return false, nil, nil
	})
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetArgs([]string{"helm-storage", "fix-apiversion", "--all-namespaces",
		"--from", "old.x", "--to", "new.x"})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("expected error on partial failure")
	}
	if !strings.Contains(stderr.String(), "FAIL ns2") {
		t.Errorf("missing FAIL line in stderr: %q", stderr.String())
	}
	if !strings.Contains(readManifest(t, kc, "ns1", "sh.helm.release.v1.a.v1"), "new.x") {
		t.Error("ns1 should have been patched despite ns2 failure")
	}
}

func TestFixAPIVersionRejectsMutuallyExclusiveFlags(t *testing.T) {
	defer withFakeClient(t, fake.NewSimpleClientset())()
	root := newRootForTest()
	root.SetArgs([]string{"helm-storage", "fix-apiversion",
		"--all-namespaces", "--release", "foo", "-n", "ns",
		"--from", "a", "--to", "b"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("expected error when --all-namespaces combined with --release")
	}
}

func TestFixAPIVersionRequiresOneOfReleaseOrAll(t *testing.T) {
	defer withFakeClient(t, fake.NewSimpleClientset())()
	root := newRootForTest()
	root.SetArgs([]string{"helm-storage", "fix-apiversion", "--from", "a", "--to", "b"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("expected error when neither --release nor --all-namespaces given")
	}
}

func TestFixAPIVersionRequiresBothReleaseAndNamespace(t *testing.T) {
	defer withFakeClient(t, fake.NewSimpleClientset())()
	cases := [][]string{
		{"helm-storage", "fix-apiversion", "--release", "foo", "--from", "a", "--to", "b"}, // no -n
		{"helm-storage", "fix-apiversion", "-n", "ns", "--from", "a", "--to", "b"},         // no --release
	}
	for _, args := range cases {
		root := newRootForTest()
		root.SetArgs(args)
		if err := root.ExecuteContext(context.Background()); err == nil {
			t.Errorf("expected error for args %v", args)
		}
	}
}

func TestFixAPIVersionQuotedAndUnquotedBothRewritten(t *testing.T) {
	sec := realisticHelmSecret(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		"apiVersion: old.x/v1\n---\napiVersion: \"old.x/v1\"\n")
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	root := newRootForTest()
	root.SetArgs([]string{"helm-storage", "fix-apiversion",
		"--release", "foo", "-n", "ns", "--from", "old.x", "--to", "new.x"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := readManifest(t, kc, "ns", sec.Name)
	if strings.Contains(got, "old.x") {
		t.Errorf("old.x still present after rewrite: %q", got)
	}
	if !strings.Contains(got, "new.x") || !strings.Contains(got, "\"new.x") {
		t.Errorf("expected both unquoted and quoted forms updated: %q", got)
	}
}

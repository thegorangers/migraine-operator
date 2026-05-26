package helmstorage

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestPatchWritesUpdatedManifest(t *testing.T) {
	ctx := context.Background()
	manifest := "apiVersion: old.example.com/v1\nkind: Foo\n"
	raw := helmEncode(t, map[string]any{
		"name": "foo", "namespace": "ns", "manifest": manifest,
		"info": map[string]any{"status": "deployed"},
	})
	sec := newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		map[string][]byte{"release": raw})
	kc := fake.NewSimpleClientset(sec)

	target := Target{Namespace: "ns", Release: "foo", Revision: 1, SecretName: sec.Name}
	res := Patch(ctx, kc, target, []Replacement{{Old: "old.example.com/", New: "new.example.com/"}}, false)
	if res.Err != nil {
		t.Fatalf("Patch: %v", res.Err)
	}
	if !res.Changed {
		t.Fatalf("expected Changed=true")
	}

	got, err := kc.CoreV1().Secrets("ns").Get(ctx, sec.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := Decode(got.Data["release"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Manifest, "new.example.com/v1") {
		t.Errorf("manifest not updated: %q", r.Manifest)
	}
	// Round-trip preserved info field
	if v, _ := r.raw["info"].(map[string]any); v["status"] != "deployed" {
		t.Errorf("info.status lost: %+v", r.raw["info"])
	}
}

func TestPatchDryRunDoesNotWriteAndDiffIsMeaningful(t *testing.T) {
	ctx := context.Background()
	manifest := "apiVersion: old/v1\n"
	raw := helmEncode(t, map[string]any{"name": "foo", "manifest": manifest})
	sec := newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		map[string][]byte{"release": raw})
	kc := fake.NewSimpleClientset(sec)

	target := Target{Namespace: "ns", Release: "foo", SecretName: sec.Name}
	res := Patch(ctx, kc, target, []Replacement{{Old: "old/", New: "new/"}}, true)
	if res.Err != nil || !res.Changed {
		t.Fatalf("res=%+v", res)
	}
	if !strings.Contains(res.Diff, "-apiVersion: old/v1") {
		t.Errorf("diff missing old line: %q", res.Diff)
	}
	if !strings.Contains(res.Diff, "+apiVersion: new/v1") {
		t.Errorf("diff missing new line: %q", res.Diff)
	}

	got, _ := kc.CoreV1().Secrets("ns").Get(ctx, sec.Name, metav1.GetOptions{})
	r, _ := Decode(got.Data["release"])
	if r.Manifest != manifest {
		t.Errorf("dry-run mutated secret: %q", r.Manifest)
	}
}

func TestPatchIdempotentNoop(t *testing.T) {
	ctx := context.Background()
	raw := helmEncode(t, map[string]any{"name": "foo", "manifest": "apiVersion: new/v1\n"})
	sec := newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		map[string][]byte{"release": raw})
	kc := fake.NewSimpleClientset(sec)

	target := Target{Namespace: "ns", Release: "foo", SecretName: sec.Name}
	res := Patch(ctx, kc, target, []Replacement{{Old: "old/", New: "new/"}}, false)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if res.Changed {
		t.Errorf("expected no-op, got Changed=true")
	}
}

func TestPatchPropagatesUpdateError(t *testing.T) {
	ctx := context.Background()
	raw := helmEncode(t, map[string]any{"manifest": "apiVersion: old/v1\n"})
	sec := newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		map[string][]byte{"release": raw})
	kc := fake.NewSimpleClientset(sec)
	kc.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom from admission webhook")
	})

	target := Target{Namespace: "ns", Release: "foo", SecretName: sec.Name}
	res := Patch(ctx, kc, target, []Replacement{{Old: "old/", New: "new/"}}, false)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "boom") {
		t.Errorf("expected wrapped boom error, got %v", res.Err)
	}
}

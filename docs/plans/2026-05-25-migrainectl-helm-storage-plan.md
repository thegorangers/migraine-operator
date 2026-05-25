# migrainectl helm-storage Implementation Plan

> **For Claude:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Ship `migrainectl` CLI in the migraine-operator repo with a `helm-storage` toolkit (`get`/`patch`/`fix-apiversion`) that automates the Helm release-Secret rewrite required after a CRD API-group rename.

**Architecture:** Separate cobra binary `cmd/migrainectl/`. Pure-logic core in `internal/helmstorage/` (decoder, patcher, diff, finder) tested without a cluster. Cmd layer wires it to `client-go` (already a dependency) and is exercised via `fake.Clientset`. No new heavy deps beyond `github.com/spf13/cobra`.

**Tech Stack:** Go 1.25, `k8s.io/client-go` v0.35.2 (already present), `github.com/spf13/cobra` (new), `github.com/pmezard/go-difflib/difflib` (new, tiny). Standard library for base64/gzip/json.

**Design doc:** [2026-05-25-migrainectl-helm-storage-design.md](2026-05-25-migrainectl-helm-storage-design.md) — read before starting.

---

## Conventions for every task

- Branch: `feature/migrainectl-helm-storage` (already created by the design commit).
- TDD: failing test → minimal implementation → green → commit. One concept per commit.
- After each green test run, commit. Don't batch commits across tasks.
- Run `go vet ./...` + `gofmt -w` before each commit. Run `make lint` once per group of related tasks.
- Module root: `/home/nik/go/src/github.com/thegorangers/migraine-operator`. All paths below are relative to it.

---

## Task 0: Add cobra dependency, scaffold cmd skeleton

**Files:**
- Modify: `go.mod`, `go.sum`
- Create: `cmd/migrainectl/main.go`
- Create: `cmd/migrainectl/root/root.go`
- Modify: `Makefile`

**Step 1: Add cobra**

```bash
go get github.com/spf13/cobra@latest
go get github.com/pmezard/go-difflib/difflib@latest
go mod tidy
```

**Step 2: Skeleton root command**

`cmd/migrainectl/root/root.go`:
```go
package root

import (
	"github.com/spf13/cobra"
)

func New() *cobra.Command {
	c := &cobra.Command{
		Use:   "migrainectl",
		Short: "Operational CLI for migraine-operator clusters",
		Long:  "migrainectl is an out-of-band administrative CLI for clusters running migraine-operator. Today it ships a helm-storage toolkit used to patch Helm release secrets after a CRD API-group rename.",
	}
	c.PersistentFlags().String("kubeconfig", "", "path to kubeconfig (default: $KUBECONFIG or ~/.kube/config)")
	c.PersistentFlags().String("context", "", "kubeconfig context to use")
	c.PersistentFlags().BoolP("verbose", "v", false, "verbose logging")
	return c
}
```

`cmd/migrainectl/main.go`:
```go
package main

import (
	"fmt"
	"os"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/root"
)

func main() {
	if err := root.New().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
```

**Step 3: Makefile target**

Append to `Makefile` (after the existing `build:` target):
```makefile
.PHONY: build-migrainectl
build-migrainectl: ## Build migrainectl CLI binary.
	go build -o bin/migrainectl ./cmd/migrainectl
```

**Step 4: Verify it builds and runs**

```bash
make build-migrainectl
./bin/migrainectl --help
```
Expected: usage banner showing `Use: migrainectl`, persistent flags listed, no subcommands yet.

**Step 5: Commit**

```bash
git add go.mod go.sum cmd/migrainectl Makefile
git commit -m "feat(migrainectl): scaffold cobra CLI skeleton"
```

---

## Task 1: `internal/helmstorage/decoder.go` — Release decode/encode round-trip

**Files:**
- Create: `internal/helmstorage/decoder.go`
- Create: `internal/helmstorage/decoder_test.go`

**Step 1: Failing test**

`internal/helmstorage/decoder_test.go`:
```go
package helmstorage

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// helmEncode reproduces what Helm writes into Secret.data.release, so we can
// build fixtures programmatically without needing a real cluster.
func helmEncode(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(jsonBytes); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	inner := base64.StdEncoding.EncodeToString(gz.Bytes())
	outer := base64.StdEncoding.EncodeToString([]byte(inner))
	return []byte(outer)
}

func TestDecodeEncodeRoundTrip(t *testing.T) {
	manifest := "apiVersion: migraine.thegorangers.com/v1alpha1\nkind: MigraineRelease\n"
	raw := helmEncode(t, map[string]any{
		"name":      "wallet-service",
		"namespace": "wallet-service",
		"version":   42,
		"manifest":  manifest,
	})

	r, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if r.Manifest != manifest {
		t.Errorf("Manifest mismatch: got %q want %q", r.Manifest, manifest)
	}

	re, err := Encode(r)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r2, err := Decode(re)
	if err != nil {
		t.Fatalf("Decode after Encode: %v", err)
	}
	if r2.Manifest != manifest {
		t.Errorf("round-trip manifest mismatch: got %q want %q", r2.Manifest, manifest)
	}
}

func TestDecodePreservesUnknownFields(t *testing.T) {
	raw := helmEncode(t, map[string]any{
		"name":     "x",
		"manifest": "m",
		"info":     map[string]any{"status": "deployed"},
		"chart":    map[string]any{"metadata": map[string]any{"name": "foo"}},
	})
	r, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	re, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	// After re-encode, decode back into a generic map and verify info/chart survived.
	r2, err := decodeRaw(re)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r2["info"]; !ok {
		t.Error("info dropped during round-trip")
	}
	if _, ok := r2["chart"]; !ok {
		t.Error("chart dropped during round-trip")
	}
}
```

**Step 2: Run, expect FAIL**

```bash
go test ./internal/helmstorage/...
```
Expected: undefined `Decode`, `Encode`, `decodeRaw`.

**Step 3: Implement**

`internal/helmstorage/decoder.go`:
```go
// Package helmstorage decodes and rewrites Helm v3 release storage Secrets.
//
// Secret.data.release is base64(base64(gzip(json))). We treat the JSON as a
// generic map so unknown Helm fields (info, chart, hooks, …) survive round-trip
// untouched; only the `manifest` field needs typed access.
package helmstorage

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
)

type Release struct {
	Manifest string
	raw      map[string]any
}

func Decode(b []byte) (*Release, error) {
	m, err := decodeRaw(b)
	if err != nil {
		return nil, err
	}
	manifest, _ := m["manifest"].(string)
	return &Release{Manifest: manifest, raw: m}, nil
}

func Encode(r *Release) ([]byte, error) {
	if r.raw == nil {
		r.raw = map[string]any{}
	}
	r.raw["manifest"] = r.Manifest

	jsonBytes, err := json.Marshal(r.raw)
	if err != nil {
		return nil, fmt.Errorf("marshal release json: %w", err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(jsonBytes); err != nil {
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	inner := base64.StdEncoding.EncodeToString(gz.Bytes())
	outer := base64.StdEncoding.EncodeToString([]byte(inner))
	return []byte(outer), nil
}

func decodeRaw(b []byte) (map[string]any, error) {
	innerB64, err := base64.StdEncoding.DecodeString(string(b))
	if err != nil {
		return nil, fmt.Errorf("outer base64: %w", err)
	}
	gzBytes, err := base64.StdEncoding.DecodeString(string(innerB64))
	if err != nil {
		return nil, fmt.Errorf("inner base64: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer gz.Close()
	jsonBytes, err := io.ReadAll(gz)
	if err != nil {
		return nil, fmt.Errorf("gunzip: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(jsonBytes, &m); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	return m, nil
}
```

**Step 4: Verify green**

```bash
go test ./internal/helmstorage/... -v
```
Expected: both tests PASS.

**Step 5: Commit**

```bash
git add internal/helmstorage/decoder.go internal/helmstorage/decoder_test.go
git commit -m "feat(helmstorage): decode/encode round-trip for Helm release secrets"
```

---

## Task 2: `patcher.go` — `ApplyReplacements` (pure string ops)

**Files:**
- Create: `internal/helmstorage/patcher.go`
- Create: `internal/helmstorage/patcher_test.go`

**Step 1: Failing tests**

`internal/helmstorage/patcher_test.go`:
```go
package helmstorage

import "testing"

func TestApplyReplacements(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		reps     []Replacement
		want     string
		changed  bool
	}{
		{
			name:    "single match",
			in:      "apiVersion: old.example.com/v1\nkind: Foo\n",
			reps:    []Replacement{{Old: "apiVersion: old.example.com/", New: "apiVersion: new.example.com/"}},
			want:    "apiVersion: new.example.com/v1\nkind: Foo\n",
			changed: true,
		},
		{
			name:    "no match is idempotent no-op",
			in:      "apiVersion: new.example.com/v1\n",
			reps:    []Replacement{{Old: "apiVersion: old.example.com/", New: "apiVersion: new.example.com/"}},
			want:    "apiVersion: new.example.com/v1\n",
			changed: false,
		},
		{
			name:    "multiple replacements applied in input order",
			in:      "a-b-c",
			reps:    []Replacement{{Old: "a", New: "X"}, {Old: "X-b", New: "Y"}},
			want:    "Y-c",
			changed: true,
		},
		{
			name:    "multiple occurrences all replaced",
			in:      "apiVersion: old/v1\n---\napiVersion: old/v1\n",
			reps:    []Replacement{{Old: "apiVersion: old/", New: "apiVersion: new/"}},
			want:    "apiVersion: new/v1\n---\napiVersion: new/v1\n",
			changed: true,
		},
		{
			name:    "empty input",
			in:      "",
			reps:    []Replacement{{Old: "x", New: "y"}},
			want:    "",
			changed: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := ApplyReplacements(tc.in, tc.reps)
			if got != tc.want {
				t.Errorf("output: got %q want %q", got, tc.want)
			}
			if changed != tc.changed {
				t.Errorf("changed: got %v want %v", changed, tc.changed)
			}
		})
	}
}
```

**Step 2: Run, expect FAIL** (`ApplyReplacements` undefined).

**Step 3: Implement**

`internal/helmstorage/patcher.go`:
```go
package helmstorage

import "strings"

type Replacement struct{ Old, New string }

// ApplyReplacements runs each Replacement.Old → Replacement.New as a literal
// string substitution over s, in the order given. Returns (result, changed)
// where changed=false signals an idempotent no-op (caller should skip the
// Secret update entirely).
func ApplyReplacements(s string, reps []Replacement) (string, bool) {
	out := s
	for _, r := range reps {
		if r.Old == "" {
			continue
		}
		if !strings.Contains(out, r.Old) {
			continue
		}
		out = strings.ReplaceAll(out, r.Old, r.New)
	}
	return out, out != s
}
```

**Step 4: Verify green** — `go test ./internal/helmstorage/... -run ApplyReplacements -v`

**Step 5: Commit**

```bash
git add internal/helmstorage/patcher.go internal/helmstorage/patcher_test.go
git commit -m "feat(helmstorage): ApplyReplacements with idempotency signal"
```

---

## Task 3: `diff.go` — unified diff for `--dry-run`

**Files:**
- Create: `internal/helmstorage/diff.go`
- Create: `internal/helmstorage/diff_test.go`

**Step 1: Failing test**

`internal/helmstorage/diff_test.go`:
```go
package helmstorage

import (
	"strings"
	"testing"
)

func TestUnifiedDiffShowsChangedLineOnly(t *testing.T) {
	old := "line1\napiVersion: old/v1\nline3\n"
	new := "line1\napiVersion: new/v1\nline3\n"
	d := UnifiedDiff(old, new, "old", "new")
	if !strings.Contains(d, "-apiVersion: old/v1") {
		t.Errorf("expected -apiVersion: old/v1 in diff, got:\n%s", d)
	}
	if !strings.Contains(d, "+apiVersion: new/v1") {
		t.Errorf("expected +apiVersion: new/v1 in diff, got:\n%s", d)
	}
}

func TestUnifiedDiffEmptyWhenIdentical(t *testing.T) {
	if d := UnifiedDiff("abc", "abc", "a", "b"); d != "" {
		t.Errorf("expected empty diff, got %q", d)
	}
}
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement**

`internal/helmstorage/diff.go`:
```go
package helmstorage

import (
	"strings"

	"github.com/pmezard/go-difflib/difflib"
)

// UnifiedDiff returns a unified-diff string between old and new with 3 lines of
// context. Returns "" when the inputs are identical.
func UnifiedDiff(oldS, newS, fromFile, toFile string) string {
	if oldS == newS {
		return ""
	}
	d := difflib.UnifiedDiff{
		A:        difflib.SplitLines(oldS),
		B:        difflib.SplitLines(newS),
		FromFile: fromFile,
		ToFile:   toFile,
		Context:  3,
	}
	out, err := difflib.GetUnifiedDiffString(d)
	if err != nil {
		return strings.Join([]string{"<diff error: " + err.Error() + ">"}, "")
	}
	return out
}
```

**Step 4: Verify green.**

**Step 5: Commit**

```bash
git add internal/helmstorage/diff.go internal/helmstorage/diff_test.go
git commit -m "feat(helmstorage): unified diff helper for dry-run output"
```

---

## Task 4: `finder.go` — `FindLatestDeployed` (single release lookup)

**Files:**
- Create: `internal/helmstorage/finder.go`
- Create: `internal/helmstorage/finder_test.go`

**Step 1: Failing test**

`internal/helmstorage/finder_test.go`:
```go
package helmstorage

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func newHelmSecret(name, ns, release, status, version string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels: map[string]string{
				"owner":   "helm",
				"name":    release,
				"status":  status,
				"version": version,
			},
		},
		Type: "helm.sh/release.v1",
		Data: data,
	}
}

func TestFindLatestDeployedReturnsHighestVersion(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "superseded", "1", nil),
		newHelmSecret("sh.helm.release.v1.foo.v2", "ns", "foo", "deployed", "2", nil),
		newHelmSecret("sh.helm.release.v1.foo.v3", "ns", "foo", "failed", "3", nil),
	)
	got, err := FindLatestDeployed(ctx, kc, "ns", "foo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || got.SecretName != "sh.helm.release.v1.foo.v2" {
		t.Errorf("got %+v", got)
	}
}

func TestFindLatestDeployedNotFound(t *testing.T) {
	kc := fake.NewSimpleClientset()
	_, err := FindLatestDeployed(context.Background(), kc, "ns", "missing")
	if err == nil {
		t.Fatal("expected error")
	}
}
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement**

`internal/helmstorage/finder.go`:
```go
package helmstorage

import (
	"context"
	"fmt"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Target struct {
	Namespace  string
	Release    string
	Revision   int32
	SecretName string
}

func FindLatestDeployed(ctx context.Context, kc kubernetes.Interface, ns, release string) (*Target, error) {
	sel := fmt.Sprintf("owner=helm,status=deployed,name=%s", release)
	secrets, err := kc.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", ns, err)
	}
	if len(secrets.Items) == 0 {
		return nil, fmt.Errorf("release %q not found in namespace %q", release, ns)
	}
	var best *Target
	for _, s := range secrets.Items {
		v, err := strconv.Atoi(s.Labels["version"])
		if err != nil {
			continue
		}
		if best == nil || int32(v) > best.Revision {
			best = &Target{
				Namespace:  s.Namespace,
				Release:    release,
				Revision:   int32(v),
				SecretName: s.Name,
			}
		}
	}
	if best == nil {
		return nil, fmt.Errorf("release %q has deployed secrets but none with a valid version label", release)
	}
	return best, nil
}
```

**Step 4: Verify green.**

**Step 5: Commit**

```bash
git add internal/helmstorage/finder.go internal/helmstorage/finder_test.go
git commit -m "feat(helmstorage): FindLatestDeployed via owner/status/name labels"
```

---

## Task 5: `finder.go` — `ListAllDeployed` (cluster-wide walk)

**Files:**
- Modify: `internal/helmstorage/finder.go`
- Modify: `internal/helmstorage/finder_test.go`

**Step 1: Add failing test**

Append to `finder_test.go`:
```go
func TestListAllDeployedAcrossNamespaces(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.a.v1", "ns1", "a", "deployed", "1", nil),
		newHelmSecret("sh.helm.release.v1.b.v3", "ns2", "b", "deployed", "3", nil),
		newHelmSecret("sh.helm.release.v1.c.v2", "ns3", "c", "superseded", "2", nil), // excluded
	)
	got, err := ListAllDeployed(ctx, kc, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d targets, want 2: %+v", len(got), got)
	}
}

func TestListAllDeployedWithExtraSelector(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.a.v1", "ns1", "a", "deployed", "1", nil),
		newHelmSecret("sh.helm.release.v1.b.v1", "ns2", "b", "deployed", "1", nil),
	)
	// Add a custom label to one secret then filter on it
	s, _ := kc.CoreV1().Secrets("ns1").Get(ctx, "sh.helm.release.v1.a.v1", metav1.GetOptions{})
	s.Labels["team"] = "fuud"
	if _, err := kc.CoreV1().Secrets("ns1").Update(ctx, s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := ListAllDeployed(ctx, kc, "team=fuud")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Release != "a" {
		t.Errorf("got %+v", got)
	}
}
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement** — append to `finder.go`:

```go
func ListAllDeployed(ctx context.Context, kc kubernetes.Interface, extraSelector string) ([]Target, error) {
	sel := "owner=helm,status=deployed"
	if extraSelector != "" {
		sel += "," + extraSelector
	}
	secrets, err := kc.CoreV1().Secrets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets cluster-wide: %w", err)
	}
	out := make([]Target, 0, len(secrets.Items))
	for _, s := range secrets.Items {
		v, err := strconv.Atoi(s.Labels["version"])
		if err != nil {
			continue
		}
		out = append(out, Target{
			Namespace:  s.Namespace,
			Release:    s.Labels["name"],
			Revision:   int32(v),
			SecretName: s.Name,
		})
	}
	return out, nil
}
```

**Step 4: Verify green.**

**Step 5: Commit**

```bash
git add internal/helmstorage/finder.go internal/helmstorage/finder_test.go
git commit -m "feat(helmstorage): ListAllDeployed for --all-namespaces mode"
```

---

## Task 6: `patcher.go` — `Patch` (end-to-end: get → decode → apply → encode → update)

**Files:**
- Modify: `internal/helmstorage/patcher.go`
- Create: `internal/helmstorage/patch_integration_test.go`

**Step 1: Failing test**

`internal/helmstorage/patch_integration_test.go`:
```go
package helmstorage

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPatchWritesUpdatedManifest(t *testing.T) {
	ctx := context.Background()
	manifest := "apiVersion: old.example.com/v1\nkind: Foo\n"
	raw := helmEncode(t, map[string]any{"name": "foo", "manifest": manifest})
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
}

func TestPatchDryRunDoesNotWrite(t *testing.T) {
	ctx := context.Background()
	manifest := "apiVersion: old/v1\n"
	raw := helmEncode(t, map[string]any{"name": "foo", "manifest": manifest})
	sec := newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
		map[string][]byte{"release": raw})
	kc := fake.NewSimpleClientset(sec)

	target := Target{Namespace: "ns", Release: "foo", SecretName: sec.Name}
	res := Patch(ctx, kc, target, []Replacement{{Old: "old/", New: "new/"}}, true)
	if res.Err != nil || !res.Changed || res.Diff == "" {
		t.Fatalf("res=%+v", res)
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
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement** — append to `patcher.go`:

```go
import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Result struct {
	Target  Target
	Changed bool
	Diff    string
	Err     error
}

// Patch fetches the target Secret, applies replacements in-memory, and writes
// back unless dryRun. Idempotent: if no replacement matches, returns Changed=false
// without touching the API.
func Patch(ctx context.Context, kc kubernetes.Interface, t Target, reps []Replacement, dryRun bool) Result {
	res := Result{Target: t}
	sec, err := kc.CoreV1().Secrets(t.Namespace).Get(ctx, t.SecretName, metav1.GetOptions{})
	if err != nil {
		res.Err = fmt.Errorf("get secret %s/%s: %w", t.Namespace, t.SecretName, err)
		return res
	}
	raw, ok := sec.Data["release"]
	if !ok {
		res.Err = fmt.Errorf("secret %s/%s has no release payload", t.Namespace, t.SecretName)
		return res
	}
	rel, err := Decode(raw)
	if err != nil {
		res.Err = fmt.Errorf("decode %s/%s: %w", t.Namespace, t.SecretName, err)
		return res
	}
	newManifest, changed := ApplyReplacements(rel.Manifest, reps)
	if !changed {
		return res
	}
	res.Changed = true
	if dryRun {
		res.Diff = UnifiedDiff(rel.Manifest, newManifest, t.SecretName+":manifest (old)", t.SecretName+":manifest (new)")
		return res
	}
	rel.Manifest = newManifest
	encoded, err := Encode(rel)
	if err != nil {
		res.Err = fmt.Errorf("encode: %w", err)
		return res
	}
	sec.Data["release"] = encoded
	if _, err := kc.CoreV1().Secrets(t.Namespace).Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
		res.Err = fmt.Errorf("update secret %s/%s: %w", t.Namespace, t.SecretName, err)
		return res
	}
	return res
}
```

(Add the import block to the existing `patcher.go` — if its current file is import-less, this becomes the first import.)

**Step 4: Verify green** — `go test ./internal/helmstorage/... -v`. All tests (Task 1-6) green.

**Step 5: Commit**

```bash
git add internal/helmstorage/patcher.go internal/helmstorage/patch_integration_test.go
git commit -m "feat(helmstorage): Patch end-to-end with dry-run + idempotency"
```

---

## Task 7: `cmd/migrainectl/helmstorage/cmd.go` — parent subcommand wire-up

**Files:**
- Create: `cmd/migrainectl/helmstorage/cmd.go`
- Modify: `cmd/migrainectl/root/root.go`

**Step 1: Wire group**

`cmd/migrainectl/helmstorage/cmd.go`:
```go
package helmstorage

import "github.com/spf13/cobra"

func New() *cobra.Command {
	c := &cobra.Command{
		Use:   "helm-storage",
		Short: "Inspect and patch Helm v3 release storage Secrets",
		Long: `Helm stores each release's last-applied manifest in a Secret of name
sh.helm.release.v1.<release>.v<rev>. After a CRD API-group rename the stored
manifest still references the old group, breaking subsequent helm upgrades.
These subcommands let you inspect and rewrite that storage.`,
	}
	c.AddCommand(newGetCmd(), newPatchCmd(), newFixAPIVersionCmd())
	return c
}
```

Add stubs for the three subcommands (will be implemented in Tasks 8-10):
```go
func newGetCmd() *cobra.Command  { return &cobra.Command{Use: "get", Hidden: true} }
func newPatchCmd() *cobra.Command { return &cobra.Command{Use: "patch", Hidden: true} }
func newFixAPIVersionCmd() *cobra.Command {
	return &cobra.Command{Use: "fix-apiversion", Hidden: true}
}
```

Modify `cmd/migrainectl/root/root.go` — add to `New()`:
```go
import "github.com/thegorangers/migraine-operator/cmd/migrainectl/helmstorage"
// ...
c.AddCommand(helmstorage.New())
```

**Step 2: Build + smoke**

```bash
make build-migrainectl
./bin/migrainectl helm-storage --help
```
Expected: lists hidden subcommands (use `--help` shows them anyway when run on parent).

**Step 3: Commit**

```bash
git add cmd/migrainectl/helmstorage/cmd.go cmd/migrainectl/root/root.go
git commit -m "feat(migrainectl): wire helm-storage parent subcommand"
```

---

## Task 8: `helm-storage get`

**Files:**
- Modify: `cmd/migrainectl/helmstorage/cmd.go` (replace stub)
- Create: `cmd/migrainectl/helmstorage/get.go`
- Create: `cmd/migrainectl/helmstorage/kube.go` (shared kubeconfig helper)
- Create: `cmd/migrainectl/helmstorage/get_test.go`

**Step 1: Shared kube client builder**

`cmd/migrainectl/helmstorage/kube.go`:
```go
package helmstorage

import (
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// kubeClient builds a kubernetes.Interface from --kubeconfig / --context (or env).
// Overridable in tests via the package-level newKubeClient hook.
var newKubeClient = func(cmd *cobra.Command) (kubernetes.Interface, error) {
	kubeconfig, _ := cmd.Flags().GetString("kubeconfig")
	context, _ := cmd.Flags().GetString("context")

	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		loading.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if context != "" {
		overrides.CurrentContext = context
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	return kubernetes.NewForConfig(cfg)
}
```

**Step 2: Failing test**

`cmd/migrainectl/helmstorage/get_test.go`:
```go
package helmstorage

import (
	"bytes"
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func withFakeClient(t *testing.T, kc kubernetes.Interface) func() {
	t.Helper()
	prev := newKubeClient
	newKubeClient = func(cmd *cobra.Command) (kubernetes.Interface, error) { return kc, nil }
	return func() { newKubeClient = prev }
}

// (import cobra at top of file)

func TestGetOutputsManifest(t *testing.T) {
	manifest := "apiVersion: foo.example.com/v1\nkind: Bar\n"
	raw := helmEncodeForTest(t, manifest)
	kc := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sh.helm.release.v1.foo.v7",
			Namespace: "ns",
			Labels:    map[string]string{"owner": "helm", "name": "foo", "status": "deployed", "version": "7"},
		},
		Data: map[string][]byte{"release": raw},
	})
	defer withFakeClient(t, kc)()

	cmd := New()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"get", "foo", "-n", "ns", "-o", "manifest"})
	cmd.PersistentFlags().String("kubeconfig", "", "")
	cmd.PersistentFlags().String("context", "", "")
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), manifest) {
		t.Errorf("manifest not in output: %q", out.String())
	}
	_ = hs.Replacement{} // ensure import used
}

func helmEncodeForTest(t *testing.T, manifest string) []byte {
	t.Helper()
	r := &hs.Release{Manifest: manifest}
	b, err := hs.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
```

**Step 3: Run, expect FAIL.**

**Step 4: Implement**

Replace `newGetCmd` stub in `cmd.go` and create `get.go`:
```go
package helmstorage

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func newGetCmd() *cobra.Command {
	var namespace, output string
	c := &cobra.Command{
		Use:   "get <release>",
		Short: "Decode a Helm release storage Secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kc, err := newKubeClient(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			target, err := hs.FindLatestDeployed(ctx, kc, namespace, args[0])
			if err != nil {
				return err
			}
			sec, err := kc.CoreV1().Secrets(target.Namespace).Get(ctx, target.SecretName, metav1Get())
			if err != nil {
				return err
			}
			rel, err := hs.Decode(sec.Data["release"])
			if err != nil {
				return err
			}
			switch output {
			case "manifest":
				fmt.Fprint(cmd.OutOrStdout(), rel.Manifest)
			case "yaml":
				b, _ := yaml.Marshal(map[string]any{"manifest": rel.Manifest})
				cmd.OutOrStdout().Write(b)
			default:
				b, _ := json.MarshalIndent(map[string]any{"manifest": rel.Manifest}, "", "  ")
				fmt.Fprintln(cmd.OutOrStdout(), string(b))
			}
			return nil
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace (required)")
	c.Flags().StringVarP(&output, "output", "o", "json", "output: json|yaml|manifest")
	c.MarkFlagRequired("namespace")
	return c
}
```

Add helper `metav1Get()` in `kube.go`:
```go
import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

func metav1Get() metav1.GetOptions { return metav1.GetOptions{} }
```

**Step 5: Verify green** — `go test ./cmd/migrainectl/...`.

**Step 6: Commit**

```bash
git add cmd/migrainectl/helmstorage/{get.go,get_test.go,kube.go,cmd.go}
git commit -m "feat(migrainectl): helm-storage get subcommand"
```

---

## Task 9: `helm-storage patch`

**Files:**
- Create: `cmd/migrainectl/helmstorage/patch.go`
- Create: `cmd/migrainectl/helmstorage/patch_test.go`

**Step 1: Failing test**

`cmd/migrainectl/helmstorage/patch_test.go`:
```go
package helmstorage

import (
	"bytes"
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPatchCmdDryRunPrintsDiffNoWrite(t *testing.T) {
	manifest := "apiVersion: old/v1\n"
	raw := helmEncodeForTest(t, manifest)
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sh.helm.release.v1.foo.v1", Namespace: "ns",
			Labels: map[string]string{"owner": "helm", "name": "foo", "status": "deployed", "version": "1"},
		},
		Data: map[string][]byte{"release": raw},
	}
	kc := fake.NewSimpleClientset(sec)
	defer withFakeClient(t, kc)()

	cmd := New()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.PersistentFlags().String("kubeconfig", "", "")
	cmd.PersistentFlags().String("context", "", "")
	cmd.SetArgs([]string{"patch", "foo", "-n", "ns", "--replace", "old/=new/", "--dry-run"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "-apiVersion: old/v1") {
		t.Errorf("expected diff in output: %q", out.String())
	}
	// Confirm not written
	got, _ := kc.CoreV1().Secrets("ns").Get(context.Background(), sec.Name, metav1.GetOptions{})
	if !bytes.Equal(got.Data["release"], raw) {
		t.Error("dry-run mutated secret")
	}
}
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement**

`cmd/migrainectl/helmstorage/patch.go`:
```go
package helmstorage

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func newPatchCmd() *cobra.Command {
	var namespace string
	var replaces []string
	var dryRun bool
	c := &cobra.Command{
		Use:   "patch <release>",
		Short: "Apply literal string substitutions to a release's stored manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			reps, err := parseReplacements(replaces)
			if err != nil {
				return err
			}
			kc, err := newKubeClient(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			target, err := hs.FindLatestDeployed(ctx, kc, namespace, args[0])
			if err != nil {
				return err
			}
			res := hs.Patch(ctx, kc, *target, reps, dryRun)
			if res.Err != nil {
				return res.Err
			}
			if !res.Changed {
				fmt.Fprintln(cmd.ErrOrStderr(), "skip: already matches desired state")
				return nil
			}
			if dryRun {
				fmt.Fprint(cmd.OutOrStdout(), res.Diff)
				return nil
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "patched %s/%s\n", target.Namespace, target.SecretName)
			return nil
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace (required)")
	c.Flags().StringArrayVar(&replaces, "replace", nil, "OLD=NEW literal substitution (repeatable)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print diff without writing")
	c.MarkFlagRequired("namespace")
	c.MarkFlagRequired("replace")
	return c
}

func parseReplacements(raw []string) ([]hs.Replacement, error) {
	out := make([]hs.Replacement, 0, len(raw))
	for _, r := range raw {
		i := strings.Index(r, "=")
		if i <= 0 {
			return nil, fmt.Errorf("--replace %q: expected OLD=NEW", r)
		}
		out = append(out, hs.Replacement{Old: r[:i], New: r[i+1:]})
	}
	return out, nil
}
```

**Step 4: Verify green.**

**Step 5: Commit**

```bash
git add cmd/migrainectl/helmstorage/patch.go cmd/migrainectl/helmstorage/patch_test.go
git commit -m "feat(migrainectl): helm-storage patch with --replace + --dry-run"
```

---

## Task 10: `helm-storage fix-apiversion` (single + mass mode)

**Files:**
- Create: `cmd/migrainectl/helmstorage/fix_apiversion.go`
- Create: `cmd/migrainectl/helmstorage/fix_apiversion_test.go`

**Step 1: Failing tests**

`cmd/migrainectl/helmstorage/fix_apiversion_test.go`:
```go
package helmstorage

import (
	"bytes"
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func mkSec(t *testing.T, name, ns, release, status, version, manifest string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{"owner": "helm", "name": release, "status": status, "version": version},
		},
		Data: map[string][]byte{"release": helmEncodeForTest(t, manifest)},
	}
}

func TestFixAPIVersionSingleRelease(t *testing.T) {
	kc := fake.NewSimpleClientset(
		mkSec(t, "sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1",
			"apiVersion: old.example.com/v1\n"),
	)
	defer withFakeClient(t, kc)()

	cmd := New()
	cmd.PersistentFlags().String("kubeconfig", "", "")
	cmd.PersistentFlags().String("context", "", "")
	cmd.SetArgs([]string{"fix-apiversion", "--release", "foo", "-n", "ns",
		"--from", "old.example.com", "--to", "new.example.com"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := kc.CoreV1().Secrets("ns").Get(context.Background(), "sh.helm.release.v1.foo.v1", metav1.GetOptions{})
	// Decode and check
	dec, _ := hsDecode(got.Data["release"])
	if !strings.Contains(dec, "new.example.com") {
		t.Errorf("not updated: %q", dec)
	}
}

func TestFixAPIVersionAllNamespaces(t *testing.T) {
	kc := fake.NewSimpleClientset(
		mkSec(t, "sh.helm.release.v1.a.v1", "ns1", "a", "deployed", "1", "apiVersion: old.x/v1\n"),
		mkSec(t, "sh.helm.release.v1.b.v1", "ns2", "b", "deployed", "1", "apiVersion: old.x/v1\n"),
	)
	defer withFakeClient(t, kc)()
	cmd := New()
	cmd.PersistentFlags().String("kubeconfig", "", "")
	cmd.PersistentFlags().String("context", "", "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"fix-apiversion", "--all-namespaces", "--from", "old.x", "--to", "new.x"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"ns1", "ns2"} {
		secs, _ := kc.CoreV1().Secrets(ns).List(context.Background(), metav1.ListOptions{})
		dec, _ := hsDecode(secs.Items[0].Data["release"])
		if !strings.Contains(dec, "new.x") {
			t.Errorf("ns %s not patched: %q", ns, dec)
		}
	}
}

func TestFixAPIVersionRequiresEitherReleaseOrAll(t *testing.T) {
	cmd := New()
	cmd.PersistentFlags().String("kubeconfig", "", "")
	cmd.PersistentFlags().String("context", "", "")
	cmd.SetArgs([]string{"fix-apiversion", "--from", "a", "--to", "b"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("expected error when neither --release nor --all-namespaces given")
	}
}

// helper: decode a release secret payload to its manifest string
func hsDecode(b []byte) (string, error) {
	r, err := hsDec(b)
	if err != nil {
		return "", err
	}
	return r.Manifest, nil
}
// re-export to avoid import cycle when test lives in same pkg
var hsDec = func(b []byte) (*hsRelease, error) { return decodeForTest(b) }
type hsRelease = struct{ Manifest string }
```

(Above test file uses some helpers from earlier tests — adjust imports to match what's actually exported from `internal/helmstorage`. If the test pattern is awkward, simplify by calling `hs.Decode` directly and reading `.Manifest`.)

> NB to engineer: prefer to import `hs "github.com/thegorangers/migraine-operator/internal/helmstorage"` and call `hs.Decode(...)` directly — the `hsDec` indirection above is just a sketch. Replace with the direct call.

**Step 2: Run, expect FAIL.**

**Step 3: Implement**

`cmd/migrainectl/helmstorage/fix_apiversion.go`:
```go
package helmstorage

import (
	"fmt"

	"github.com/spf13/cobra"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func newFixAPIVersionCmd() *cobra.Command {
	var from, to, release, namespace, labelSelector string
	var allNamespaces, dryRun bool
	c := &cobra.Command{
		Use:   "fix-apiversion",
		Short: "Rewrite apiVersion: OLD/ → NEW/ in Helm release manifests (CRD group rename recovery)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" || to == "" {
				return fmt.Errorf("--from and --to are required")
			}
			if allNamespaces == (release != "" || namespace != "") {
				return fmt.Errorf("specify either --all-namespaces or (--release + -n), not both")
			}
			rep := hs.Replacement{
				Old: "apiVersion: " + from + "/",
				New: "apiVersion: " + to + "/",
			}
			kc, err := newKubeClient(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var targets []hs.Target
			if allNamespaces {
				targets, err = hs.ListAllDeployed(ctx, kc, labelSelector)
				if err != nil {
					return err
				}
			} else {
				t, err := hs.FindLatestDeployed(ctx, kc, namespace, release)
				if err != nil {
					return err
				}
				targets = []hs.Target{*t}
			}
			return runFix(cmd, ctx, kc, targets, []hs.Replacement{rep}, dryRun)
		},
	}
	c.Flags().StringVar(&from, "from", "", "old API group (e.g. migraine.thegorangers.com)")
	c.Flags().StringVar(&to, "to", "", "new API group (e.g. migraine.gorangers.dev)")
	c.Flags().StringVar(&release, "release", "", "single release name (use with -n)")
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace for --release mode")
	c.Flags().BoolVar(&allNamespaces, "all-namespaces", false, "scan all namespaces for deployed Helm releases")
	c.Flags().StringVar(&labelSelector, "label-selector", "", "extra label selector for --all-namespaces (AND'd with owner=helm,status=deployed)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print diffs, do not write")
	return c
}

func runFix(cmd *cobra.Command, ctx context.Context, kc kubernetes.Interface,
	targets []hs.Target, reps []hs.Replacement, dryRun bool) error {
	var failed, patched, skipped int
	for _, t := range targets {
		res := hs.Patch(ctx, kc, t, reps, dryRun)
		switch {
		case res.Err != nil:
			fmt.Fprintf(cmd.ErrOrStderr(), "FAIL %s/%s: %v\n", t.Namespace, t.SecretName, res.Err)
			failed++
		case !res.Changed:
			fmt.Fprintf(cmd.ErrOrStderr(), "skip %s/%s: already migrated\n", t.Namespace, t.SecretName)
			skipped++
		case dryRun:
			fmt.Fprintf(cmd.OutOrStdout(), "--- %s/%s ---\n%s", t.Namespace, t.SecretName, res.Diff)
			patched++
		default:
			fmt.Fprintf(cmd.ErrOrStderr(), "OK   %s/%s (rev %d)\n", t.Namespace, t.SecretName, t.Revision)
			patched++
		}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "summary: %d patched, %d skipped, %d failed\n", patched, skipped, failed)
	if failed > 0 {
		return fmt.Errorf("%d release(s) failed", failed)
	}
	return nil
}
```

Add to imports of `fix_apiversion.go`:
```go
import (
	"context"
	"k8s.io/client-go/kubernetes"
)
```

**Step 4: Verify green** — `go test ./cmd/migrainectl/... -v`.

**Step 5: Commit**

```bash
git add cmd/migrainectl/helmstorage/fix_apiversion.go cmd/migrainectl/helmstorage/fix_apiversion_test.go
git commit -m "feat(migrainectl): helm-storage fix-apiversion (single + mass mode)"
```

---

## Task 11: Release pipeline — build & publish `migrainectl`

**Files:**
- Modify: `.github/workflows/release.yml`
- Modify: `Makefile`

**Step 1: Add a `ko build` for migrainectl**

In `.github/workflows/release.yml`, after the existing `ko build ./cmd/`, add a parallel step:

```yaml
      - name: Build and push migrainectl image
        env:
          KO_DOCKER_REPO: ghcr.io/thegorangers/migrainectl
        run: |
          VERSION=${GITHUB_REF_NAME#v}
          ko build ./cmd/migrainectl \
            --bare \
            --platform=linux/amd64,linux/arm64 \
            --tags="${VERSION},latest" \
            --sbom=spdx \
            --image-label="org.opencontainers.image.source=https://github.com/thegorangers/migraine-operator"
```

**Step 2: Add GoReleaser-like binary artifacts** (option A — manual matrix; option B — adopt goreleaser). For v0.1.0 take option A — a single workflow step using `gox` or matrix `go build`:

Add to `release.yml` (new job, runs alongside `release`):
```yaml
  release-binaries:
    needs: test
    runs-on: ubuntu-latest
    strategy:
      matrix:
        target:
          - { os: linux, arch: amd64 }
          - { os: linux, arch: arm64 }
          - { os: darwin, arch: amd64 }
          - { os: darwin, arch: arm64 }
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - name: Build migrainectl
        env:
          GOOS: ${{ matrix.target.os }}
          GOARCH: ${{ matrix.target.arch }}
        run: |
          VERSION=${GITHUB_REF_NAME#v}
          OUT=migrainectl_${VERSION}_${GOOS}_${GOARCH}
          go build -ldflags "-s -w" -o $OUT ./cmd/migrainectl
          tar czf $OUT.tar.gz $OUT
      - uses: softprops/action-gh-release@v2
        with:
          files: migrainectl_*.tar.gz
```

**Step 3: Verify locally** — `make build-migrainectl` still works.

**Step 4: Commit**

```bash
git add .github/workflows/release.yml Makefile
git commit -m "ci: publish migrainectl binaries + image on tag"
```

---

## Task 12: Documentation

**Files:**
- Create: `docs/migrainectl/README.md`
- Modify: `docs/runbooks/crd-group-rename.md` (if exists; otherwise create)
- Modify: `CHANGELOG.md`

**Step 1: Write `docs/migrainectl/README.md`**

Use cobra's built-in help text plus a short narrative; reference the design doc. Include the smoke recipe from §5 of the design doc.

**Step 2: Update runbook**

Replace any reference to the Python script with:
```bash
migrainectl helm-storage fix-apiversion \
  --all-namespaces \
  --from migraine.thegorangers.com \
  --to   migraine.gorangers.dev \
  --dry-run     # inspect first
```

**Step 3: CHANGELOG entry**

Add section under "Unreleased" → on tag, promote to `migrainectl v0.1.0`.

**Step 4: Commit**

```bash
git add docs/migrainectl CHANGELOG.md docs/runbooks/crd-group-rename.md
git commit -m "docs: migrainectl v0.1.0 docs + runbook update"
```

---

## Task 13: Roadmap + memory updates

**Files:**
- Modify: `/home/nik/go/src/github.com/thegorangers/migraine/docs/plans/2026-05-25-post-v1-roadmap-design.md`
- Create: `~/.claude/projects/-home-nik-go-src-gitlab-com-fuud/memory/migrainectl_released.md`
- Modify: `~/.claude/projects/-home-nik-go-src-gitlab-com-fuud/memory/feedback_helm_storage_apiversion_cache.md`
- Modify: `~/.claude/projects/-home-nik-go-src-gitlab-com-fuud/memory/MEMORY.md`

**Step 1: Cross out roadmap line**

Edit the `migraine k8s helm-fix-apiversion` bullet to say "(moved to migrainectl in migraine-operator; design 2026-05-25-migrainectl-helm-storage-design.md)".

**Step 2: New memory `migrainectl_released.md`**

Note tag, what it does, where it lives, link design + plan.

**Step 3: Deprecate Python snippet**

Prepend in `feedback_helm_storage_apiversion_cache.md`:
```
> **DEPRECATED 2026-XX-XX**: use `migrainectl helm-storage fix-apiversion` instead.
> Python snippet kept for reference only.
```

**Step 4: Add to `MEMORY.md` index**

One-liner pointing at `migrainectl_released.md`.

**Step 5: Commit (in migraine repo + memory dir separately)**

```bash
# migraine repo
cd /home/nik/go/src/github.com/thegorangers/migraine
git checkout -b chore/migrainectl-roadmap-update
git add docs/plans/2026-05-25-post-v1-roadmap-design.md
git commit -m "docs: roadmap — helm-fix-apiversion moved to migrainectl"
```

Memory files just need writes (no commit).

---

## Task 14: Manual smoke validation (no commit; runbook execution)

Follow §5 "Smoke validation" of the design doc in dev cluster. Take notes; if any step fails, file an issue, do NOT promote pre-release.

If all green: tag `migrainectl/v0.1.0` from `feature/migrainectl-helm-storage` after merge to master.

---

## Final verification before merge

- [ ] `make lint` clean
- [ ] `go test ./...` green (operator suite + migrainectl + internal/helmstorage)
- [ ] `./bin/migrainectl helm-storage --help` lists all 3 subcommands with help text
- [ ] Manual smoke (Task 14) green
- [ ] All docs updated (Task 12, 13)

---

Plan complete and saved to `docs/plans/2026-05-25-migrainectl-helm-storage-plan.md`. Two execution options:

**1. Subagent-Driven (this session)** — I dispatch a fresh subagent per task, review between tasks, fast iteration.

**2. Parallel Session (separate)** — Open a new session with executing-plans, batch execution with checkpoints.

Which approach?

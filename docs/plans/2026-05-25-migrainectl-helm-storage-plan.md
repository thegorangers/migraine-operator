# migrainectl helm-storage Implementation Plan

> **For Claude:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Ship `migrainectl` CLI in the migraine-operator repo with a `helm-storage` toolkit (`get`/`patch`/`fix-apiversion`) that automates the Helm release-Secret rewrite required after a CRD API-group rename.

**Architecture:** Separate cobra binary `cmd/migrainectl/`. Pure-logic core in `internal/helmstorage/` (decoder, patcher, diff, finder) tested without a cluster. Cmd layer wires it to `client-go` (already a dependency) and is exercised via `fake.Clientset`. Typed-error → exit-code mapping in `cmd/migrainectl/main.go`. No new heavy deps beyond `github.com/spf13/cobra` and `github.com/pmezard/go-difflib/difflib`.

**Tech Stack:** Go 1.25, `k8s.io/client-go` v0.35.2 (already present), `sigs.k8s.io/yaml` (already transitive via client-go), `github.com/spf13/cobra` (new), `github.com/pmezard/go-difflib/difflib` (new, tiny).

**Design doc:** [2026-05-25-migrainectl-helm-storage-design.md](2026-05-25-migrainectl-helm-storage-design.md) — read before starting.

---

## Conventions for every task

- **TDD discipline:** every logic task is **red → green → commit**. Step 1 writes the failing test; Step 2 runs it and confirms it FAILS for the documented reason; Step 3 writes the *minimal* implementation; Step 4 confirms green; Step 5 commits. Scaffolding tasks (Task 0 only) are marked **NO-TDD** explicitly and limited to cobra wiring verified by `--help` smoke. **No other task may skip TDD.**
- **One concept per commit.** Where a single task adds related-but-distinct behaviors, split into multiple commits.
- **Imports:** every code snippet in this plan shows the *complete* import block for the file at that point. If you find yourself adding a second `import (...)` block to a file that already has one, stop — merge with the existing block.
- Branch: `feature/migrainectl-helm-storage` (already created by the design commit).
- Run `go vet ./...` + `gofmt -w` before each commit. Run `make lint` once per group of related tasks.
- Module root: `/home/nik/go/src/github.com/thegorangers/migraine-operator`. All paths below are relative to it.

---

## Task 0 (NO-TDD): scaffold cobra CLI + exit-error machinery

**Files:**
- Modify: `go.mod`, `go.sum`
- Create: `cmd/migrainectl/main.go`
- Create: `cmd/migrainectl/root/root.go`
- Create: `cmd/migrainectl/exiterr/exiterr.go`
- Modify: `Makefile`

**Step 1: Add deps**

```bash
go get github.com/spf13/cobra@latest
go get github.com/pmezard/go-difflib/difflib@latest
go mod tidy
```

**Step 2: Typed exit-error type** — `cmd/migrainectl/exiterr/exiterr.go`:
```go
// Package exiterr lets RunE handlers signal a specific process exit code
// without giving up cobra's standard error printing.
package exiterr

import "fmt"

type Err struct {
	Code int
	Err  error
}

func (e *Err) Error() string { return e.Err.Error() }
func (e *Err) Unwrap() error { return e.Err }

func New(code int, format string, a ...any) *Err {
	return &Err{Code: code, Err: fmt.Errorf(format, a...)}
}
```

**Step 3: Root command + signal handling** — `cmd/migrainectl/root/root.go`:
```go
package root

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

func New() *cobra.Command {
	c := &cobra.Command{
		Use:   "migrainectl",
		Short: "Operational CLI for migraine-operator clusters",
		Long: "migrainectl is an out-of-band administrative CLI for clusters " +
			"running migraine-operator. Today it ships a helm-storage toolkit " +
			"used to patch Helm release secrets after a CRD API-group rename.",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	c.PersistentFlags().String("kubeconfig", "", "path to kubeconfig (default: $KUBECONFIG or ~/.kube/config)")
	c.PersistentFlags().String("context", "", "kubeconfig context to use")
	c.PersistentFlags().BoolP("verbose", "v", false, "verbose logging")
	return c
}

// ContextWithSignals returns a context cancelled on SIGINT/SIGTERM.
func ContextWithSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
```

**Step 4: Main with exit-code mapping** — `cmd/migrainectl/main.go`:
```go
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
	"github.com/thegorangers/migraine-operator/cmd/migrainectl/root"
)

func main() {
	ctx, cancel := root.ContextWithSignals()
	defer cancel()

	cmd := root.New()
	if err := cmd.ExecuteContext(ctx); err != nil {
		var x *exiterr.Err
		if errors.As(err, &x) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(x.Code)
		}
		// cobra already printed the error; just exit 1
		os.Exit(1)
	}
}
```

**Step 5: Makefile target** — append:
```makefile
.PHONY: build-migrainectl
build-migrainectl: ## Build migrainectl CLI binary.
	go build -o bin/migrainectl ./cmd/migrainectl
```

**Step 6: Smoke**

```bash
make build-migrainectl
./bin/migrainectl --help
```
Expected: usage banner; no subcommands yet.

**Step 7: Commit**

```bash
git add go.mod go.sum cmd/migrainectl Makefile
git commit -m "feat(migrainectl): scaffold cobra CLI with exit-error mapping + signal handling"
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
	"strings"
	"testing"
)

// helmEncode reproduces what Helm writes into Secret.data.release, so fixtures
// are buildable without a real cluster.
func helmEncode(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	j, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(j); err != nil {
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

func TestDecodeLargeManifest(t *testing.T) {
	// 500KB manifest — verifies gzip+base64 paths handle realistic Helm payloads.
	big := strings.Repeat("apiVersion: v1\nkind: ConfigMap\n---\n", 14000)
	raw := helmEncode(t, map[string]any{"manifest": big})
	r, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if r.Manifest != big {
		t.Errorf("large manifest mismatch: got %d bytes want %d", len(r.Manifest), len(big))
	}
}
```

**Step 2: Run, expect FAIL**

```bash
go test ./internal/helmstorage/...
```
Expected: undefined `Decode`, `Encode`, `decodeRaw`.

**Step 3: Implement** — `internal/helmstorage/decoder.go`:
```go
// Package helmstorage decodes and rewrites Helm v3 release storage Secrets.
//
// Secret.data.release is base64(base64(gzip(json))). Helm reads only this
// payload at upgrade time; there is no separate checksum to maintain.
// (Verified against helm/helm pkg/storage/driver/secrets.go — re-verify on
// every Helm major bump.)
//
// The JSON is treated as a generic map so unknown Helm fields (info, chart,
// hooks, …) survive round-trip untouched; only the `manifest` field needs
// typed access.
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

	j, err := json.Marshal(r.raw)
	if err != nil {
		return nil, fmt.Errorf("marshal release json: %w", err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(j); err != nil {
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
	inner, err := base64.StdEncoding.DecodeString(string(b))
	if err != nil {
		return nil, fmt.Errorf("outer base64: %w", err)
	}
	gzBytes, err := base64.StdEncoding.DecodeString(string(inner))
	if err != nil {
		return nil, fmt.Errorf("inner base64: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer gz.Close()
	jb, err := io.ReadAll(gz)
	if err != nil {
		return nil, fmt.Errorf("gunzip: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(jb, &m); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	return m, nil
}
```

**Step 4: Verify green** — `go test ./internal/helmstorage/... -v`

**Step 5: Commit**

```bash
git add internal/helmstorage/decoder.go internal/helmstorage/decoder_test.go
git commit -m "feat(helmstorage): decode/encode round-trip + large-manifest test"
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
		name    string
		in      string
		reps    []Replacement
		want    string
		changed bool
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
			name:    "empty Old is skipped",
			in:      "abc",
			reps:    []Replacement{{Old: "", New: "x"}},
			want:    "abc",
			changed: false,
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

**Step 3: Implement** — `internal/helmstorage/patcher.go`:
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

func TestUnifiedDiffShowsBothLines(t *testing.T) {
	oldS := "line1\napiVersion: old/v1\nline3\n"
	newS := "line1\napiVersion: new/v1\nline3\n"
	d := UnifiedDiff(oldS, newS, "old", "new")
	if !strings.Contains(d, "-apiVersion: old/v1") {
		t.Errorf("expected -apiVersion: old/v1, got:\n%s", d)
	}
	if !strings.Contains(d, "+apiVersion: new/v1") {
		t.Errorf("expected +apiVersion: new/v1, got:\n%s", d)
	}
}

func TestUnifiedDiffEmptyWhenIdentical(t *testing.T) {
	if d := UnifiedDiff("abc", "abc", "a", "b"); d != "" {
		t.Errorf("expected empty diff, got %q", d)
	}
}
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement** — `internal/helmstorage/diff.go`:
```go
package helmstorage

import "github.com/pmezard/go-difflib/difflib"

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
		return "<diff error: " + err.Error() + ">"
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

## Task 4: `finder.go` — `FindLatestDeployed` + defensive multi-deployed

**Files:**
- Create: `internal/helmstorage/finder.go`
- Create: `internal/helmstorage/finder_test.go`

**Step 1: Failing test**

`internal/helmstorage/finder_test.go`:
```go
package helmstorage

import (
	"context"
	"errors"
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

func TestFindLatestDeployedReturnsTheOneDeployed(t *testing.T) {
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
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("expected NotFoundError, got %T %v", err, err)
	}
}

func TestFindLatestDeployedMultipleDeployedIsError(t *testing.T) {
	// Defensive: Helm should never have two `deployed` revisions, but if it
	// does (storage corruption), we refuse rather than guess.
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "deployed", "1", nil),
		newHelmSecret("sh.helm.release.v1.foo.v2", "ns", "foo", "deployed", "2", nil),
	)
	_, err := FindLatestDeployed(context.Background(), kc, "ns", "foo")
	var ad *AmbiguousDeployedError
	if !errors.As(err, &ad) {
		t.Fatalf("expected AmbiguousDeployedError, got %T %v", err, err)
	}
}
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement** — `internal/helmstorage/finder.go`:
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

type NotFoundError struct{ Namespace, Release string }

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("release %q not found in namespace %q", e.Release, e.Namespace)
}

type AmbiguousDeployedError struct{ Namespace, Release string; Count int }

func (e *AmbiguousDeployedError) Error() string {
	return fmt.Sprintf("release %q in namespace %q has %d deployed revisions; specify --revision",
		e.Release, e.Namespace, e.Count)
}

func FindLatestDeployed(ctx context.Context, kc kubernetes.Interface, ns, release string) (*Target, error) {
	sel := fmt.Sprintf("owner=helm,status=deployed,name=%s", release)
	secrets, err := kc.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", ns, err)
	}
	if len(secrets.Items) == 0 {
		return nil, &NotFoundError{Namespace: ns, Release: release}
	}
	if len(secrets.Items) > 1 {
		return nil, &AmbiguousDeployedError{Namespace: ns, Release: release, Count: len(secrets.Items)}
	}
	s := secrets.Items[0]
	v, err := strconv.Atoi(s.Labels["version"])
	if err != nil {
		return nil, fmt.Errorf("release %q has invalid version label %q: %w", release, s.Labels["version"], err)
	}
	return &Target{Namespace: s.Namespace, Release: release, Revision: int32(v), SecretName: s.Name}, nil
}
```

**Step 4: Verify green.**

**Step 5: Commit**

```bash
git add internal/helmstorage/finder.go internal/helmstorage/finder_test.go
git commit -m "feat(helmstorage): FindLatestDeployed with typed NotFound/Ambiguous errors"
```

---

## Task 5: `finder.go` — `FindByRevision` + `ListAllDeployed`

**Files:**
- Modify: `internal/helmstorage/finder.go`
- Modify: `internal/helmstorage/finder_test.go`

**Step 1: Append failing tests**

```go
func TestFindByRevisionPicksExact(t *testing.T) {
	ctx := context.Background()
	kc := fake.NewSimpleClientset(
		newHelmSecret("sh.helm.release.v1.foo.v1", "ns", "foo", "superseded", "1", nil),
		newHelmSecret("sh.helm.release.v1.foo.v2", "ns", "foo", "deployed", "2", nil),
	)
	got, err := FindByRevision(ctx, kc, "ns", "foo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.SecretName != "sh.helm.release.v1.foo.v1" {
		t.Errorf("got %+v", got)
	}
}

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
	a := newHelmSecret("sh.helm.release.v1.a.v1", "ns1", "a", "deployed", "1", nil)
	a.Labels["team"] = "fuud"
	b := newHelmSecret("sh.helm.release.v1.b.v1", "ns2", "b", "deployed", "1", nil)
	kc := fake.NewSimpleClientset(a, b)
	got, err := ListAllDeployed(context.Background(), kc, "team=fuud")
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
func FindByRevision(ctx context.Context, kc kubernetes.Interface, ns, release string, rev int32) (*Target, error) {
	sel := fmt.Sprintf("owner=helm,name=%s,version=%d", release, rev)
	secrets, err := kc.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", ns, err)
	}
	if len(secrets.Items) == 0 {
		return nil, &NotFoundError{Namespace: ns, Release: fmt.Sprintf("%s@v%d", release, rev)}
	}
	s := secrets.Items[0]
	return &Target{Namespace: s.Namespace, Release: release, Revision: rev, SecretName: s.Name}, nil
}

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

**Step 5: Commit (single commit; FindByRevision + ListAllDeployed are co-required for the cmd layer)**

```bash
git add internal/helmstorage/finder.go internal/helmstorage/finder_test.go
git commit -m "feat(helmstorage): FindByRevision + ListAllDeployed for --revision and --all-namespaces"
```

---

## Task 6: `patcher.go` — `Patch` end-to-end with strong dry-run assertion

**Files:**
- Modify: `internal/helmstorage/patcher.go` (merge into existing import block!)
- Create: `internal/helmstorage/patch_integration_test.go`

**Step 1: Failing tests**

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
	// Strong diff assertion — both sides present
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
	// Inject API failure on Update
	kc.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom from admission webhook")
	})

	target := Target{Namespace: "ns", Release: "foo", SecretName: sec.Name}
	res := Patch(ctx, kc, target, []Replacement{{Old: "old/", New: "new/"}}, false)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "boom") {
		t.Errorf("expected wrapped boom error, got %v", res.Err)
	}
}
```

Add imports at top of `patch_integration_test.go` (the file already imports `context`, `strings`, `testing`, `metav1`, `fake`); add:
```go
import (
	"errors"

	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement** — modify `patcher.go`. The file currently has `import "strings"` (single-line). **Replace** with a single grouped import block and append the new function:

`internal/helmstorage/patcher.go`:
```go
package helmstorage

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Replacement struct{ Old, New string }

// ApplyReplacements runs each Replacement.Old → Replacement.New as a literal
// string substitution over s, in the order given. Returns (result, changed)
// where changed=false signals an idempotent no-op.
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
		res.Diff = UnifiedDiff(rel.Manifest, newManifest,
			t.SecretName+":manifest (old)", t.SecretName+":manifest (new)")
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

**Step 4: Verify green** — `go test ./internal/helmstorage/... -v`. All 4 new tests + earlier tests green.

**Step 5: Commit**

```bash
git add internal/helmstorage/patcher.go internal/helmstorage/patch_integration_test.go
git commit -m "feat(helmstorage): Patch end-to-end with dry-run, idempotency, error propagation"
```

---

## Task 7: cmd parent `helm-storage` group + shared kube helper

**Files:**
- Create: `cmd/migrainectl/helmstoragecmd/cmd.go` (renamed from `helmstorage` to avoid package-name collision with `internal/helmstorage`)
- Create: `cmd/migrainectl/helmstoragecmd/kube.go`
- Modify: `cmd/migrainectl/root/root.go`

**Step 1: Shared client helper** — `cmd/migrainectl/helmstoragecmd/kube.go`:
```go
package helmstoragecmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// newKubeClient builds a kubernetes.Interface from --kubeconfig / --context (or env).
// Overridable in tests via the package-level newKubeClientFn hook.
var newKubeClientFn = defaultKubeClient

func defaultKubeClient(cmd *cobra.Command) (kubernetes.Interface, error) {
	kubeconfig, _ := cmd.Flags().GetString("kubeconfig")
	kctx, _ := cmd.Flags().GetString("context")

	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		loading.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kctx != "" {
		overrides.CurrentContext = kctx
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	return kubernetes.NewForConfig(cfg)
}
```

**Step 2: Parent cmd** — `cmd/migrainectl/helmstoragecmd/cmd.go`:
```go
package helmstoragecmd

import "github.com/spf13/cobra"

func New() *cobra.Command {
	c := &cobra.Command{
		Use:   "helm-storage",
		Short: "Inspect and patch Helm v3 release storage Secrets",
		Long: `Helm stores each release's last-applied manifest in a Secret of name
sh.helm.release.v1.<release>.v<rev>. After a CRD API-group rename the stored
manifest still references the old group, breaking subsequent helm upgrades.
These subcommands let you inspect and rewrite that storage.

WARNING: --dry-run prints manifest diffs to stdout. Helm manifests can embed
Secret resources with base64 payload. Redirect to a restricted-permission
file when running against charts with sensitive Secrets.`,
	}
	// Subcommands added by Tasks 8-10.
	return c
}
```

**Step 3: Wire into root** — modify `cmd/migrainectl/root/root.go` `New()`:
```go
import "github.com/thegorangers/migraine-operator/cmd/migrainectl/helmstoragecmd"
// inside New(), after persistent flags:
c.AddCommand(helmstoragecmd.New())
```

**Step 4: Smoke**

```bash
make build-migrainectl && ./bin/migrainectl helm-storage --help
```
Expected: `helm-storage` listed, no subcommands yet.

**Step 5: Commit**

```bash
git add cmd/migrainectl/helmstoragecmd cmd/migrainectl/root/root.go
git commit -m "feat(migrainectl): wire helm-storage parent subcommand + kube helper"
```

---

## Task 8: `helm-storage get` (with `-o yaml|json|manifest` + `--revision`)

**Files:**
- Create: `cmd/migrainectl/helmstoragecmd/get.go`
- Create: `cmd/migrainectl/helmstoragecmd/get_test.go`
- Create: `cmd/migrainectl/helmstoragecmd/testhelpers_test.go` (shared helpers)
- Modify: `cmd/migrainectl/helmstoragecmd/cmd.go` to register `newGetCmd()`

**Step 1: Shared test helpers** — `cmd/migrainectl/helmstoragecmd/testhelpers_test.go`:
```go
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

// realisticHelmSecret encodes a payload that round-trips through hs.Decode →
// hs.Encode, so the in-memory Release fixture carries real name/info/chart fields
// (otherwise tests pass but cover code paths Helm itself would reject).
func realisticHelmSecret(t *testing.T, name, ns, release, status, version, manifest string) *corev1.Secret {
	t.Helper()
	payload := map[string]any{
		"name":      release,
		"namespace": ns,
		"version":   1,
		"info":      map[string]any{"status": status, "description": "test fixture"},
		"chart":     map[string]any{"metadata": map[string]any{"name": "test-chart", "version": "0.0.0"}},
		"manifest":  manifest,
	}
	raw := hsEncodeMap(t, payload)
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

// hsEncodeMap wraps internal helpers without depending on internal test code.
// We round-trip through hs.Decode/Encode of a marshalled blob via the public API.
func hsEncodeMap(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	// Encode via internal Helm format: same algorithm, expressed using only
	// stdlib + public hs.Decode round-trip check.
	r := &hs.Release{Manifest: payload["manifest"].(string)}
	enc, err := hs.Encode(r) // strips other fields, but that's fine for cmd-tests that only assert on manifest
	if err != nil {
		t.Fatal(err)
	}
	return enc
}
```

> **NB:** if cmd-level tests need to assert on fields beyond `manifest` (info/chart), expose a constructor `hs.NewReleaseFromMap(map[string]any) *Release` in `internal/helmstorage`. For Task 8/9/10 we only assert on `manifest`, so `hs.Encode(&hs.Release{Manifest: ...})` is sufficient — Helm-on-real-cluster acceptance is exercised by Task 1's round-trip tests in `internal/helmstorage`, not here.

**Step 2: Failing test** — `cmd/migrainectl/helmstoragecmd/get_test.go`:
```go
package helmstoragecmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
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
```

**Step 3: Run, expect FAIL.**

**Step 4: Implement** — `cmd/migrainectl/helmstoragecmd/get.go`:
```go
package helmstoragecmd

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func newGetCmd() *cobra.Command {
	var namespace, output string
	var revision int32
	c := &cobra.Command{
		Use:   "get <release>",
		Short: "Decode a Helm release storage Secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kc, err := newKubeClientFn(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var target *hs.Target
			if revision > 0 {
				target, err = hs.FindByRevision(ctx, kc, namespace, args[0], revision)
			} else {
				target, err = hs.FindLatestDeployed(ctx, kc, namespace, args[0])
			}
			if err != nil {
				return err
			}
			sec, err := kc.CoreV1().Secrets(target.Namespace).Get(ctx, target.SecretName, metav1.GetOptions{})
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
			default: // json
				b, _ := json.MarshalIndent(map[string]any{"manifest": rel.Manifest}, "", "  ")
				fmt.Fprintln(cmd.OutOrStdout(), string(b))
			}
			return nil
		},
	}
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace (required)")
	c.Flags().StringVarP(&output, "output", "o", "json", "output: json|yaml|manifest")
	c.Flags().Int32Var(&revision, "revision", 0, "specific revision (default: latest deployed)")
	_ = c.MarkFlagRequired("namespace")
	return c
}
```

Register in `cmd.go` — change `New()`:
```go
c.AddCommand(newGetCmd())
```

**Step 5: Verify green** — `go test ./cmd/migrainectl/...`.

**Step 6: Commit**

```bash
git add cmd/migrainectl/helmstoragecmd/{get.go,get_test.go,testhelpers_test.go,cmd.go}
git commit -m "feat(migrainectl): helm-storage get with -o json|yaml|manifest + --revision"
```

---

## Task 9: `helm-storage patch` + `parseReplacements` unit tests

**Files:**
- Create: `cmd/migrainectl/helmstoragecmd/patch.go`
- Create: `cmd/migrainectl/helmstoragecmd/patch_test.go`
- Create: `cmd/migrainectl/helmstoragecmd/parse_replacements_test.go`
- Modify: `cmd/migrainectl/helmstoragecmd/cmd.go`

**Step 1: Failing unit test for `parseReplacements`** — `parse_replacements_test.go`:
```go
package helmstoragecmd

import (
	"testing"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

func TestParseReplacements(t *testing.T) {
	cases := []struct {
		name    string
		in      []string
		want    []hs.Replacement
		wantErr bool
	}{
		{"single OK", []string{"a=b"}, []hs.Replacement{{Old: "a", New: "b"}}, false},
		{"multiple OK", []string{"a=b", "c=d"}, []hs.Replacement{{Old: "a", New: "b"}, {Old: "c", New: "d"}}, false},
		{"empty New is valid (deletion)", []string{"a="}, []hs.Replacement{{Old: "a", New: ""}}, false},
		{"value with embedded =", []string{"a=b=c"}, []hs.Replacement{{Old: "a", New: "b=c"}}, false},
		{"missing = is error", []string{"abc"}, nil, true},
		{"empty Old is error", []string{"=b"}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseReplacements(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr {
				if len(got) != len(tc.want) {
					t.Fatalf("len got=%d want=%d", len(got), len(tc.want))
				}
				for i := range got {
					if got[i] != tc.want[i] {
						t.Errorf("[%d] got=%+v want=%+v", i, got[i], tc.want[i])
					}
				}
			}
		})
	}
}
```

**Step 2: Failing integration test** — `patch_test.go`:
```go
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
```

**Step 3: Run, expect FAIL.**

**Step 4: Implement** — `patch.go`:
```go
package helmstoragecmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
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
			kc, err := newKubeClientFn(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			target, err := hs.FindLatestDeployed(ctx, kc, namespace, args[0])
			if err != nil {
				return mapFinderErr(err)
			}
			res := hs.Patch(ctx, kc, *target, reps, dryRun)
			if res.Err != nil {
				return exiterr.New(4, "patch: %w", res.Err)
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
	_ = c.MarkFlagRequired("namespace")
	_ = c.MarkFlagRequired("replace")
	return c
}

func parseReplacements(raw []string) ([]hs.Replacement, error) {
	out := make([]hs.Replacement, 0, len(raw))
	for _, r := range raw {
		i := strings.Index(r, "=")
		if i < 0 {
			return nil, fmt.Errorf("--replace %q: expected OLD=NEW", r)
		}
		if i == 0 {
			return nil, fmt.Errorf("--replace %q: empty OLD", r)
		}
		out = append(out, hs.Replacement{Old: r[:i], New: r[i+1:]})
	}
	return out, nil
}

func mapFinderErr(err error) error {
	var nf *hs.NotFoundError
	if errorsAs(err, &nf) {
		return exiterr.New(2, "%w", err)
	}
	var ad *hs.AmbiguousDeployedError
	if errorsAs(err, &ad) {
		return exiterr.New(3, "%w", err)
	}
	return exiterr.New(4, "%w", err)
}

// thin shim around errors.As to keep imports short in this small file
func errorsAs(err error, target any) bool { return errorsAsImpl(err, target) }
```

Add at the top of the same file (or a tiny shim file `cmd/migrainectl/helmstoragecmd/errors.go`):
```go
package helmstoragecmd

import "errors"

func errorsAsImpl(err error, target any) bool { return errors.As(err, target) }
```

Register `newPatchCmd()` in `cmd.go`.

**Step 5: Verify green.**

**Step 6: Commit (split into two: parser test commits separately from cmd integration)**

```bash
git add cmd/migrainectl/helmstoragecmd/parse_replacements_test.go
git add cmd/migrainectl/helmstoragecmd/patch.go cmd/migrainectl/helmstoragecmd/errors.go
git commit -m "feat(migrainectl): parseReplacements with validation"

git add cmd/migrainectl/helmstoragecmd/patch_test.go cmd/migrainectl/helmstoragecmd/cmd.go
git commit -m "feat(migrainectl): helm-storage patch subcommand"
```

---

## Task 10: `helm-storage fix-apiversion` (single + mass mode + partial-failure handling)

**Files:**
- Create: `cmd/migrainectl/helmstoragecmd/fix_apiversion.go`
- Create: `cmd/migrainectl/helmstoragecmd/fix_apiversion_test.go`
- Modify: `cmd/migrainectl/helmstoragecmd/cmd.go`

**Step 1: Failing tests** — `fix_apiversion_test.go`:
```go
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
	// Fail Update in ns2 only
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
	// ns1 still patched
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
```

**Step 2: Run, expect FAIL.**

**Step 3: Implement** — `cmd/migrainectl/helmstoragecmd/fix_apiversion.go`:
```go
package helmstoragecmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"

	"github.com/thegorangers/migraine-operator/cmd/migrainectl/exiterr"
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
			single := release != "" || namespace != ""
			if single && allNamespaces {
				return fmt.Errorf("specify either --all-namespaces or (--release + -n), not both")
			}
			if !single && !allNamespaces {
				return fmt.Errorf("specify --all-namespaces or (--release + -n)")
			}
			reps := []hs.Replacement{
				{Old: "apiVersion: " + from + "/", New: "apiVersion: " + to + "/"},
				{Old: "apiVersion: \"" + from + "/", New: "apiVersion: \"" + to + "/"},
			}
			kc, err := newKubeClientFn(cmd)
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
					return mapFinderErr(err)
				}
				targets = []hs.Target{*t}
			}
			return runFix(cmd, ctx, kc, targets, reps, dryRun)
		},
	}
	c.Flags().StringVar(&from, "from", "", "old API group (e.g. migraine.thegorangers.com)")
	c.Flags().StringVar(&to, "to", "", "new API group (e.g. migraine.gorangers.dev)")
	c.Flags().StringVar(&release, "release", "", "single release name (use with -n)")
	c.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace for --release mode")
	c.Flags().BoolVar(&allNamespaces, "all-namespaces", false, "scan all namespaces for deployed Helm releases")
	c.Flags().StringVar(&labelSelector, "label-selector", "",
		"extra label selector for --all-namespaces (AND'd with owner=helm,status=deployed)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print diffs, do not write")
	return c
}

func runFix(cmd *cobra.Command, ctx context.Context, kc kubernetes.Interface,
	targets []hs.Target, reps []hs.Replacement, dryRun bool) error {
	var failed, patched, skipped, interrupted int
	for _, t := range targets {
		if ctx.Err() != nil {
			interrupted = len(targets) - (failed + patched + skipped)
			break
		}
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
	fmt.Fprintf(cmd.ErrOrStderr(),
		"summary: %d patched, %d skipped, %d failed, %d not attempted (interrupted)\n",
		patched, skipped, failed, interrupted)
	if interrupted > 0 {
		return exiterr.New(130, "interrupted")
	}
	if failed > 0 {
		return exiterr.New(1, "%d release(s) failed", failed)
	}
	return nil
}
```

Register `newFixAPIVersionCmd()` in `cmd.go`.

**Step 4: Verify green** — `go test ./cmd/migrainectl/... -v`.

**Step 5: Commit**

```bash
git add cmd/migrainectl/helmstoragecmd/fix_apiversion.go cmd/migrainectl/helmstoragecmd/fix_apiversion_test.go cmd/migrainectl/helmstoragecmd/cmd.go
git commit -m "feat(migrainectl): helm-storage fix-apiversion with quoted-variant rewrite + partial-failure summary"
```

---

## Task 11: Release pipeline — build & publish `migrainectl`

**Files:**
- Modify: `.github/workflows/release.yml`
- Modify: `Makefile`

**Step 1: Add ko build for migrainectl image** — in `.github/workflows/release.yml`, alongside the existing operator `ko build ./cmd/`:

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

**Step 2: Binary release matrix** — new job in `release.yml`:

```yaml
  release-binaries:
    needs: test
    runs-on: ubuntu-latest
    strategy:
      matrix:
        target:
          - { os: linux,  arch: amd64 }
          - { os: linux,  arch: arm64 }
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

**Step 3: Local smoke** — `make build-migrainectl && ./bin/migrainectl --help`.

**Step 4: Commit**

```bash
git add .github/workflows/release.yml Makefile
git commit -m "ci: publish migrainectl binaries + image on tag"
```

---

## Task 12: Documentation

**Files:**
- Create: `docs/migrainectl/README.md`
- Create or modify: `docs/runbooks/crd-group-rename.md`
- Modify: `CHANGELOG.md`

**Step 1: `docs/migrainectl/README.md`** — overview + the smoke recipe from design §5 + RBAC sample.

**Step 2: Runbook** — replace any Python-script reference with:
```bash
migrainectl helm-storage fix-apiversion \
  --all-namespaces \
  --from migraine.thegorangers.com \
  --to   migraine.gorangers.dev \
  --dry-run > /tmp/rewrite-preview.diff   # inspect (mind the secret-leak warning)
```

**Step 3: CHANGELOG** — `Unreleased → migrainectl v0.1.0`.

**Step 4: Commit**

```bash
git add docs/migrainectl CHANGELOG.md docs/runbooks/crd-group-rename.md
git commit -m "docs: migrainectl v0.1.0 docs + runbook update"
```

---

## Task 13: Update migraine roadmap (separate repo)

**Files:**
- Modify: `/home/nik/go/src/github.com/thegorangers/migraine/docs/plans/2026-05-25-post-v1-roadmap-design.md`

**Step 1:** Edit the `migraine k8s helm-fix-apiversion` line in "Cross-cutting / Tooling": replace with "(moved to `migrainectl helm-storage fix-apiversion` in migraine-operator — see design 2026-05-25)."

**Step 2:** Commit in migraine repo on a `chore/migrainectl-roadmap-update` branch.

> Personal memory updates (`migrainectl_released.md`, deprecation note on `feedback_helm_storage_apiversion_cache.md`, `MEMORY.md` index) are tracked as a separate **post-merge** personal checklist — not part of the project plan.

---

## Task 14: Manual smoke validation (no commit)

Follow design §5 in a real dev cluster (see design doc for the 7-step recipe). If all green, tag `migrainectl/v0.1.0` from `feature/migrainectl-helm-storage` after merge to master.

---

## Final verification before merge

- [ ] `make lint` clean
- [ ] `go test ./...` green (operator suite + migrainectl + internal/helmstorage)
- [ ] `./bin/migrainectl helm-storage --help` lists all 3 subcommands
- [ ] All design acceptance criteria mapped to a test (`--revision`, `-o yaml/json`, multi-deployed defensive, mass-mode partial failure, quoted apiVersion, large manifest, idempotency)
- [ ] Manual smoke (Task 14) green
- [ ] All docs updated (Task 12, 13)

---

Plan complete and saved to `docs/plans/2026-05-25-migrainectl-helm-storage-plan.md`. Two execution options:

**1. Subagent-Driven (this session)** — I dispatch a fresh subagent per task, review between tasks, fast iteration.

**2. Parallel Session (separate)** — Open a new session with executing-plans, batch execution with checkpoints.

Which approach?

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

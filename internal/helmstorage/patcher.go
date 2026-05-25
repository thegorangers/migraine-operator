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

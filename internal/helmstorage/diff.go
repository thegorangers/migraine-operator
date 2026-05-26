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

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

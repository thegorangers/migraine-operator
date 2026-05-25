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

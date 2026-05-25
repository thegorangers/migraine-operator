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

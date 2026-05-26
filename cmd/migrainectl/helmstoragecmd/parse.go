package helmstoragecmd

import (
	"fmt"
	"strings"

	hs "github.com/thegorangers/migraine-operator/internal/helmstorage"
)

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

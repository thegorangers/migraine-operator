// Package sourceimage defines the image reference contract shared by admission and reconciliation.
package sourceimage

import (
	_ "crypto/sha256" // Register SHA-256 for distribution/reference digest validation.
	"errors"
	"strings"

	"github.com/distribution/reference"
)

// Pinned reports whether image uses digest syntax. Validate before resolving a Job.
func Pinned(image string) bool {
	return strings.Contains(image, "@")
}

// Validate leaves legacy repository names untouched, including registry ports.
func Validate(image string) error {
	if !Pinned(image) {
		return nil
	}
	ref, err := reference.Parse(image)
	canonical, ok := ref.(reference.Canonical)
	_, tagged := ref.(reference.Tagged)
	if err != nil || !ok || tagged || canonical.Digest().Algorithm() != "sha256" {
		return errors.New("spec.source.image must use repository@sha256:<64 lowercase hex digits> without a tag")
	}
	return nil
}

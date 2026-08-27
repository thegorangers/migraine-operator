package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The Job name decides whether the controller creates a run or adopts the one
// already there. Leaving the migraine image out of it means upgrading the
// image is invisible: the controller finds a Job with the same name, adopts
// the failed run made by the previous image, and never retries with the new
// one. Observed in the cluster — a release stayed Failed across an image
// upgrade until the Job was deleted by hand.
func TestMigrationJobName_ImageIsPartOfTheIdentity(t *testing.T) {
	t.Parallel()

	const (
		release  = "svc"
		tag      = "abc123"
		migTag   = "v0.0.2"
		migHash  = "sha256:deadbeef"
		deployID = "111-222"
	)

	before := migrationJobName(release, tag, migTag, migHash, deployID, "migraine:0.3.2-alpine")
	after := migrationJobName(release, tag, migTag, migHash, deployID, "migraine:1.1.0-alpine")

	require.NotEqual(t, before, after,
		"a different migraine image is a different desired state and needs its own Job")
}

func TestMigrationJobName_StableForTheSameInputs(t *testing.T) {
	t.Parallel()

	a := migrationJobName("svc", "abc", "v1", "h", "d", "img")
	b := migrationJobName("svc", "abc", "v1", "h", "d", "img")

	require.Equal(t, a, b)
}

// A Kubernetes object name cannot exceed 63 characters.
func TestMigrationJobName_FitsTheNameLimit(t *testing.T) {
	t.Parallel()

	name := migrationJobName(
		"a-very-long-service-name-that-eats-the-whole-budget-and-then-some",
		"tag", "v1", "hash", "deploy", "ghcr.io/thegorangers/migraine:1.1.0-alpine")

	require.LessOrEqual(t, len(name), 63)
}

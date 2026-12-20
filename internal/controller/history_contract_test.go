package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// This is the half of a two-repository contract that lives here: what the
// operator leaves in the history directory. The other half is in migraine,
// which searches that directory for "<name>.down.sql".
//
// Neither side's tests could see the other, and what fell through the gap was
// mounting the archive as the tar CI ships rather than its contents — the
// directory held one .b64 file, migraine found nothing, and the rollback used
// the copy recorded at apply time while still reporting success.
//
// The test runs the exact script that goes into the Job, on a payload captured
// from a running release, so it fails if either the script or the payload
// shape changes.
func TestHistoryExtractScript_LeavesDownMigrationsOnDisk(t *testing.T) {
	t.Parallel()

	raw := t.TempDir()
	dest := t.TempDir()

	payload, err := os.ReadFile(filepath.Join("testdata", migrationsTarKey))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(raw, migrationsTarKey), payload, 0o600))

	out, err := exec.Command("sh", "-c", HistoryExtractScript(raw, dest)).CombinedOutput() //nolint:gosec
	require.NoError(t, err, "extraction failed: %s", out)

	var downs []string

	require.NoError(t, filepath.Walk(dest, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if !info.IsDir() && strings.HasSuffix(path, ".down.sql") {
			downs = append(downs, path)
		}

		return nil
	}))

	require.NotEmpty(t, downs,
		"the history directory must hold down migrations, not the archive they came in")

	// migraine searches recursively because catalogues keep migrations under
	// version subdirectories. Asserting the path contains a separator proves
	// nothing — dest is absolute — so assert the nesting itself.
	rel, err := filepath.Rel(dest, downs[0])
	require.NoError(t, err)
	require.Contains(t, rel, string(os.PathSeparator),
		"migrations live under a version directory; a flat result means the layout changed")

	// Extracted SQL files and directories must be readable by the non-root
	// migraine container without being world-writable or unnecessarily
	// executable.
	require.NoError(t, filepath.Walk(dest, func(path string, info os.FileInfo, err error) error {
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0o002, "path %s must not be world-writable", path)
		if !info.IsDir() {
			require.Zero(t, info.Mode().Perm()&0o111, "SQL file %s should not be executable", path)
		}
		return nil
	}))
}

// No archive is a documented fallback, so extraction must not fail the pod.
func TestHistoryExtractScript_ToleratesAMissingArchive(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("sh", "-c", //nolint:gosec
		HistoryExtractScript(t.TempDir(), t.TempDir())).CombinedOutput()

	// The requirement is that a missing archive does not fail the pod. What
	// the script prints while doing so is not the requirement.
	require.NoError(t, err, "a missing archive must not fail extraction: %s", out)
}

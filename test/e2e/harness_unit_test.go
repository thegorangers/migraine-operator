//go:build e2e

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testDSN = "postgres://migraine:s3cr3t-e2e-pass@postgres.e2e.svc:5432/migraine?sslmode=disable"

func TestHarnessUnit_LeakAssertionsUseRawEvidence(t *testing.T) {
	registerSecret(testDSN)
	rawOutputs := map[string]string{
		"release yaml":   "status: {}\n",
		"migration logs": "connected to " + testDSN,
		"k8s events":     "Normal MigrationApplied",
		"operator logs":  "password=" + "s3cr3t-e2e-pass",
	}
	err := assertNoDSNInRawOutputs(rawOutputs, testDSN)
	require.Error(t, err, "raw DSN and password must be rejected")
	require.NotContains(t, err.Error(), "s3cr3t-e2e-pass")

	// Negative control: if a caller redacts before asserting, the leak check
	// would pass — proving why assertNoDSNLeak must pass raw, unredacted output.
	redacted := make(map[string]string, len(rawOutputs))
	for k, v := range rawOutputs {
		redacted[k] = redactSecrets(v)
	}
	require.NoError(t, assertNoDSNInRawOutputs(redacted, testDSN),
		"control check: redaction masks the leak, so the real assertion must never receive redacted text")

	clean := map[string]string{"operator logs": "migration completed for release smoke"}
	require.NoError(t, assertNoDSNInRawOutputs(clean, testDSN))
	require.Error(t, assertNoDSNInRawOutputs(clean, ""), "empty DSN in test setup must fail loudly")
}

func TestHarnessUnit_VerifyCLICheckoutAndImagePinning(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitRun := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v1\n"), 0o644))
	gitRun("add", "a.txt")
	gitRun("commit", "-qm", "init")
	head := gitRun("rev-parse", "HEAD")

	got, err := verifyCLICheckout(ctx, repo, head)
	require.NoError(t, err)
	require.Equal(t, head, got)

	_, err = verifyCLICheckout(ctx, repo, "0000000000000000000000000000000000000000")
	require.Error(t, err, "wrong expected ref must be rejected")

	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("dirty\n"), 0o644))
	_, err = verifyCLICheckout(ctx, repo, head)
	require.Error(t, err, "dirty tracked file must be rejected")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("x\n"), 0o644))
	_, err = verifyCLICheckout(ctx, repo, head)
	require.Error(t, err, "untracked file must be rejected")

	require.NoError(t, verifyImageRevision(map[string]string{
		"org.opencontainers.image.revision": head,
	}, head))
	require.Error(t, verifyImageRevision(nil, head), "missing source label must be rejected")
	require.Error(t, verifyImageRevision(map[string]string{
		"org.opencontainers.image.revision": "deadbeef",
	}, head))

	// LoadMigrationImage must reject floating/unpinned tags and existing local
	// images whose revision metadata does not match the pinned CLI source.
	require.Error(t, LoadMigrationImage(ctx, "migraine-cli:latest"))
	require.Error(t, LoadMigrationImage(ctx, "migraine-cli"))
	t.Setenv("MIGRAINE_CLI_ROOT", "")
	t.Setenv("MIGRAINE_CLI_REF", head)
	require.Error(t, LoadMigrationImage(ctx, "alpine:3.21"),
		"pre-existing image without matching revision label must not be accepted")
}

func TestHarnessUnit_PreserveRawDiagnosticsSecurely(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	path, redacted, err := preserveRawDiagnostics("dsn=" + testDSN + "\n")
	require.NoError(t, err)
	require.NotContains(t, redacted, "s3cr3t-e2e-pass")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "raw diagnostics must be private")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), testDSN, "raw file keeps unredacted evidence for the operator")
}

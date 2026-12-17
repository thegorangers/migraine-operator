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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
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

func TestHarnessUnit_PhaseFailedConditionRedacted(t *testing.T) {
	registerSecret(testDSN)
	conditions := []metav1.Condition{{
		Type:    v1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  "MigrationFailed",
		Message: "apply failed for " + testDSN + " (password=s3cr3t-e2e-pass)",
	}}
	err := formatReleaseFailure("smoke", conditions)
	require.ErrorIs(t, err, errReleaseFailed)
	require.NotContains(t, err.Error(), testDSN)
	require.NotContains(t, err.Error(), "s3cr3t-e2e-pass")
	require.Contains(t, err.Error(), "MigrationFailed")

	// Even an error assembled from raw Conditions must be sanitized before
	// Gomega prints it, while errors.Is still detects the PhaseFailed sentinel.
	rawErr := fmt.Errorf("%w: release smoke reason=%v", errReleaseFailed, conditions)
	safeErr := sanitizeError(rawErr)
	require.ErrorIs(t, safeErr, errReleaseFailed)
	require.NotContains(t, safeErr.Error(), testDSN)
	require.NotContains(t, safeErr.Error(), "s3cr3t-e2e-pass")

	// Raw evidence stays available only in the private 0600 diagnostics file.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	path, redacted, err := preserveRawDiagnostics(conditions[0].Message)
	require.NoError(t, err)
	require.NotContains(t, redacted, "s3cr3t-e2e-pass")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), testDSN)
}

func TestHarnessUnit_SetupTestE2EFakeKindFailure(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	tmp := t.TempDir()
	cluster := "unit-fake-kind-cluster"
	marker := filepath.Join(tmp, "migraine-e2e-markers", cluster)

	fakeKind := filepath.Join(tmp, "fake-kind")
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"  get) exit 0 ;;\n" +
		"  create) echo 'simulated kind create failure' >&2; exit 1 ;;\n" +
		"esac\nexit 0\n"
	require.NoError(t, os.WriteFile(fakeKind, []byte(script), 0o755))

	cmd := exec.Command("make", "setup-test-e2e", "KIND="+fakeKind, "KIND_CLUSTER="+cluster)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "failing kind create must fail setup-test-e2e; output: %s", out)
	_, statErr := os.Stat(marker)
	require.ErrorIs(t, statErr, os.ErrNotExist, "no cleanup marker may be written when cluster creation fails")

	okKind := filepath.Join(tmp, "ok-kind")
	require.NoError(t, os.WriteFile(okKind, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	okCmd := exec.Command("make", "setup-test-e2e", "KIND="+okKind, "KIND_CLUSTER="+cluster)
	okCmd.Dir = repoRoot
	okCmd.Env = append(os.Environ(), "TMPDIR="+tmp)
	out, err = okCmd.CombinedOutput()
	require.NoError(t, err, "fake successful create should pass; output: %s", out)
	_, statErr = os.Stat(marker)
	require.NoError(t, statErr, "cleanup marker must be written after successful creation")
}

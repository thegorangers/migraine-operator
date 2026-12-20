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
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
)

const (
	migrationsTarKey         = "migrations.tar.b64"
	initialWorkflowTag       = "v1.0.0"
	deployIDConfigMapKey     = "deployId"
	migrationTagConfigMapKey = "migrationTag"
	jobNameLabel             = "batch.kubernetes.io/job-name"
	legacyJobNameLabel       = "job-name"
)

// fixtureRevision describes one SQL revision in a synthetic catalogue.
type fixtureRevision struct {
	Name       string
	VersionDir string
	UpSQL      string
	DownSQL    string
	// OmitDown models a later release whose reviewed archive no longer ships
	// the .down.sql file even though the database recorded a snapshot earlier.
	OmitDown bool
}

func calcH2(content []byte) string {
	sum := sha256.Sum256(content)
	return "h2:" + base64.StdEncoding.EncodeToString(sum[:])
}

// buildCatalogueArchive produces a deterministic base64-encoded tar of a
// migration catalogue with strict h2 hashes, matching what `migraine fmt`
// records in a service repository.
func buildCatalogueArchive(version string, revisions []fixtureRevision) (string, error) {
	if version == "" {
		return "", fmt.Errorf("catalogue version must not be empty")
	}
	var changelog strings.Builder
	changelog.WriteString("version: " + version + "\n")
	if len(revisions) == 0 {
		changelog.WriteString("revisions: []\n")
	} else {
		changelog.WriteString("revisions:\n")
	}

	files := map[string]string{}
	sorted := append([]fixtureRevision(nil), revisions...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	seen := make(map[string]bool, len(sorted))
	for _, rev := range sorted {
		if rev.Name == "" || rev.VersionDir == "" {
			return "", fmt.Errorf("revision %q must carry both name and version directory", rev.Name)
		}
		if seen[rev.Name] {
			return "", fmt.Errorf("duplicate revision name %q", rev.Name)
		}
		seen[rev.Name] = true
		upPath := rev.VersionDir + "/" + rev.Name + ".up.sql"
		downPath := rev.VersionDir + "/" + rev.Name + ".down.sql"
		files[upPath] = rev.UpSQL
		if rev.OmitDown {
			_, _ = fmt.Fprintf(&changelog, "  - name: %s\n    hash:\n      up: %s\n",
				rev.Name, calcH2([]byte(rev.UpSQL)))
			continue
		}
		files[downPath] = rev.DownSQL
		_, _ = fmt.Fprintf(&changelog, "  - name: %s\n    hash:\n      up: %s\n      down: %s\n",
			rev.Name, calcH2([]byte(rev.UpSQL)), calcH2([]byte(rev.DownSQL)))
	}
	files["changelog.yml"] = changelog.String()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		body := files[name]
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(body)),
		}); err != nil {
			return "", err
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func createCatalogueConfigMap(ctx context.Context, namespace, name, version string, revisions []fixtureRevision) error {
	archiveB64, err := buildCatalogueArchive(version, revisions)
	if err != nil {
		return err
	}
	return applyK8sObject(ctx, namespace, &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string]string{migrationsTarKey: archiveB64},
	})
}

// setDeployIDConfigMap writes the per-deploy nonce and the migration tag
// consumed by deployIdFrom and migrationTagFrom.
func setDeployIDConfigMap(ctx context.Context, namespace, releaseName, deployID, migrationTag string) error {
	return applyK8sObject(ctx, namespace, &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: releaseName + "-deploy-id", Namespace: namespace},
		Data: map[string]string{
			deployIDConfigMapKey:     deployID,
			migrationTagConfigMapKey: migrationTag,
		},
	})
}

// newWorkflowRelease starts at v1.0.0 and resolves the migration tag from the
// snapshotted catalogue's changelog.yml version. Only deployIdFrom is bound to
// the mutable <name>-deploy-id ConfigMap: rotating the deployID while the
// release is already Applied is a controller no-op, so a subsequent atomic
// spec patch creates exactly one Job without an intermediate mixed-input run.
func newWorkflowRelease(
	namespace, name, configMapName, dsnSecretName, cliImage string, historyLimit *int32,
) *v1.MigraineRelease {
	return NewMigraineRelease(Fixture{
		Namespace:     namespace,
		Name:          name,
		Tag:           initialWorkflowTag,
		DeployID:      "managed-by-" + name + "-deploy-id",
		DSNSecretName: dsnSecretName,
		ConfigMapName: configMapName,
		MigraineImage: cliImage,
		HistoryLimit:  historyLimit,
	})
}

// setupWorkflowManager installs the CRDs/controller once and loads the pinned
// real CLI image into the isolated Kind cluster.
func setupWorkflowManager(t *testing.T) string {
	t.Helper()
	g := gomega.NewWithT(t)
	ctx := context.Background()
	requireKindContext(g)
	ensureManagerForHarness(g)
	t.Cleanup(func() { cleanupManagerForHarness(g) })

	cliImage := configuredMigraineImage()
	g.Expect(LoadMigrationImage(ctx, cliImage)).To(gomega.Succeed())
	return cliImage
}

// setupWorkflowDatabase provisions an isolated namespace and a dedicated
// PostgreSQL instance so revision state never leaks between scenarios.
func setupWorkflowDatabase(t *testing.T, prefix string) (context.Context, string, string) {
	t.Helper()
	g := gomega.NewWithT(t)
	ns := createHarnessNamespace(g, prefix)
	t.Cleanup(func() { cleanupHarnessNamespace(g, ns) })
	ctx := WithNamespace(context.Background(), ns)
	dsnSecretName, err := InstallPostgreSQL(ctx, ns)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return ctx, ns, dsnSecretName
}

// setupWorkflowEnvironment provisions an isolated Kind-verified namespace,
// the pinned real CLI image, and a dedicated PostgreSQL instance.
func setupWorkflowEnvironment(t *testing.T, prefix string) (context.Context, string, string, string) {
	t.Helper()
	cliImage := setupWorkflowManager(t)
	ctx, ns, dsnSecretName := setupWorkflowDatabase(t, prefix)
	return ctx, ns, dsnSecretName, cliImage
}

func getWorkflowRelease(ctx context.Context, namespace, name string) (*v1.MigraineRelease, error) {
	out, err := runKubectl(ctx, kubectlGet, releaseKindMigraine, name, "-n", namespace, "-o", "json")
	if err != nil {
		return nil, err
	}
	var rel v1.MigraineRelease
	if err := json.Unmarshal([]byte(out), &rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

// waitForFreshReleaseApplied waits until the release has completed a NEW Job
// attempt (different from prevJobName) with the expected deployID, avoiding a
// stale Applied status from the previous release.
func waitForFreshReleaseApplied(
	ctx context.Context, g gomega.Gomega, namespace, name, prevJobName, wantDeployID string,
) *v1.MigraineRelease {
	deadline := time.Now().Add(3 * time.Minute)
	var lastErr error
	var current *v1.MigraineRelease
	for {
		current, lastErr = getWorkflowRelease(ctx, namespace, name)
		if lastErr == nil {
			attempt := current.Status.Attempt
			if attempt != nil && attempt.JobName != "" && attempt.JobName != prevJobName {
				if attempt.DeployID == wantDeployID {
					if current.Status.Phase == v1.PhaseFailed {
						lastErr = formatReleaseFailure(name, current.Status.Conditions)
						g.Expect(sanitizeError(lastErr)).NotTo(gomega.HaveOccurred(),
							collectHarnessDiagnostics(ctx, namespace, name))
						return current
					}
					if current.Status.Phase == v1.PhaseApplied {
						return current
					}
				}
				lastErr = fmt.Errorf("release %s phase=%q attempt=%+v waiting for deployID=%q",
					name, current.Status.Phase, attempt, wantDeployID)
			} else {
				lastErr = fmt.Errorf("release %s phase=%q waiting for a new attempt (previous job %s)",
					name, current.Status.Phase, prevJobName)
			}
		}
		if time.Now().After(deadline) {
			g.Expect(sanitizeError(lastErr)).NotTo(gomega.HaveOccurred(),
				collectHarnessDiagnostics(ctx, namespace, name))
			return current
		}
		select {
		case <-ctx.Done():
			g.Expect(ctx.Err()).NotTo(gomega.HaveOccurred())
			return current
		case <-time.After(2 * time.Second):
		}
	}
}

// waitForRollbackRefusal waits for a fresh migration Job to fail and returns
// the raw logs of its migraine container plus the updated release status.
func waitForRollbackRefusal(
	ctx context.Context, g gomega.Gomega, namespace, name, prevJobName string,
) (string, *v1.MigraineRelease) {
	deadline := time.Now().Add(3 * time.Minute)
	var current *v1.MigraineRelease
	for {
		var err error
		current, err = getWorkflowRelease(ctx, namespace, name)
		if err == nil && current.Status.Attempt != nil &&
			current.Status.Attempt.JobName != "" && current.Status.Attempt.JobName != prevJobName &&
			current.Status.Phase == v1.PhaseFailed {
			logs, logErr := jobContainerLogs(ctx, namespace, current.Status.Attempt.JobName)
			g.Expect(logErr).NotTo(gomega.HaveOccurred())
			return logs, current
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			g.Expect(ctx.Err()).NotTo(gomega.HaveOccurred())
			return "", current
		case <-time.After(2 * time.Second):
		}
	}
	g.Expect(fmt.Errorf("release %s did not reach Failed for a fresh attempt (previous job %s)",
		name, prevJobName)).NotTo(gomega.HaveOccurred(), collectHarnessDiagnostics(ctx, namespace, name))
	return "", current
}

func jobContainerLogs(ctx context.Context, namespace, jobName string) (string, error) {
	var podName string
	for _, label := range []string{jobNameLabel, legacyJobNameLabel} {
		out, err := runKubectl(ctx, kubectlGet, "pods", "-n", namespace,
			"-l", label+"="+jobName, "-o", "jsonpath={.items[0].metadata.name}")
		if err == nil && strings.TrimSpace(out) != "" {
			podName = strings.TrimSpace(out)
			break
		}
	}
	if podName == "" {
		return "", fmt.Errorf("no pod found for job %s", jobName)
	}
	return runKubectl(ctx, kubectlLogs, podName, "-c", "migraine", "-n", namespace)
}

// assertLastSuccessPreserved checks that a failed rollback recorded its own
// attempt while leaving the previous successful tag and archive hash intact.
func assertLastSuccessPreserved(g gomega.Gomega, failed, lastSuccess *v1.MigraineRelease) {
	g.Expect(failed.Status.Phase).To(gomega.Equal(v1.PhaseFailed))
	g.Expect(failed.Status.CurrentTag).To(gomega.Equal(lastSuccess.Status.CurrentTag))
	g.Expect(failed.Status.MigrationsHash).To(gomega.Equal(lastSuccess.Status.MigrationsHash),
		"failed rollback must not replace the archive hash of the applied schema")
	for _, cond := range failed.Status.Conditions {
		if cond.Type == v1.ConditionReady {
			g.Expect(cond.Reason).To(gomega.Equal(v1.ReasonMigrationFailed))
		}
	}
}

func patchWorkflowRelease(ctx context.Context, namespace, name, mergePatch string) error {
	_, err := runKubectl(ctx, "patch", releaseKindMigraine, name, "-n", namespace,
		"--type=merge", "-p", mergePatch)
	return err
}

func listReleaseJobs(ctx context.Context, namespace, releaseName string) ([]batchv1.Job, error) {
	out, err := runKubectl(ctx, kubectlGet, "jobs", "-n", namespace,
		"-l", "migraine.gorangers.dev/release="+releaseName, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list batchv1.JobList
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func assertReleaseJobIdentity(ctx context.Context, g gomega.Gomega, rel *v1.MigraineRelease) {
	g.Expect(rel.Status.Attempt).NotTo(gomega.BeNil(), "release must record status.attempt")
	attempt := rel.Status.Attempt
	g.Expect(attempt.JobName).NotTo(gomega.BeEmpty())
	g.Expect(attempt.JobUID).NotTo(gomega.BeEmpty())
	out, err := runKubectl(ctx, kubectlGet, "job", attempt.JobName, "-n", rel.Namespace, "-o", "jsonpath={.metadata.uid}")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(out).To(gomega.Equal(string(attempt.JobUID)), "status.attempt.jobUID must match the actual Job UID")
	g.Expect(rel.Status.JobName).To(gomega.Equal(attempt.JobName))
}

func assertTableMissing(ctx context.Context, g gomega.Gomega, namespace, table string) {
	out, err := queryPostgres(ctx, namespace,
		fmt.Sprintf("SELECT COALESCE(to_regclass('public.%s')::text, '');", table))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(strings.TrimSpace(out)).To(gomega.BeEmpty(), "expected table %q to be dropped in PostgreSQL", table)
}

func activeRevisions(rows []Revision) []Revision {
	out := make([]Revision, 0, len(rows))
	for _, row := range rows {
		if row.DeletedAt == nil {
			out = append(out, row)
		}
	}
	return out
}

func activeRevisionNames(rows []Revision) []string {
	active := activeRevisions(rows)
	names := make([]string, 0, len(active))
	for _, row := range active {
		names = append(names, row.Name)
	}
	return names
}

// checkAppliedPostgresState verifies that a no-op reconcile left the real
// PostgreSQL schema and the exact active revision set untouched.
func checkAppliedPostgresState(
	existingTables map[string]bool, rows []Revision, wantTables []string, wantRevisions map[string]string,
) error {
	for _, table := range wantTables {
		if !existingTables[table] {
			return fmt.Errorf("expected table %q to exist in PostgreSQL", table)
		}
	}
	return assertRevisionSet(rows, wantRevisions)
}

func assertAppliedPostgresState(
	ctx context.Context, g gomega.Gomega, namespace string, wantTables []string, wantRevisions map[string]string,
) {
	existing := make(map[string]bool, len(wantTables))
	for _, table := range wantTables {
		out, err := queryPostgres(ctx, namespace,
			fmt.Sprintf("SELECT COALESCE(to_regclass('public.%s')::text, '');", table))
		g.Expect(err).NotTo(gomega.HaveOccurred())
		existing[table] = strings.TrimSpace(out) == table
	}
	rows, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(checkAppliedPostgresState(existing, rows, wantTables, wantRevisions)).To(gomega.Succeed())
}

func assertRevisionSet(rows []Revision, want map[string]string) error {
	active := activeRevisions(rows)
	if len(active) != len(want) {
		return fmt.Errorf("active revision count = %d, want %d (rows: %+v)", len(active), len(want), active)
	}
	for _, row := range active {
		tag, ok := want[row.Name]
		if !ok || row.Tag != tag {
			return fmt.Errorf("unexpected active revision %s (tag %s), want %v", row.Name, row.Tag, want)
		}
	}
	return nil
}

var rollbackSourceLineRE = regexp.MustCompile(
	`(?m)^.*msg="Executing rollback migration".*\bname=([^\s"]+)\s+source=(history|snapshot)\b.*$`,
)

// assertRollbackSource verifies the CLI's structured rollback log line and
// refuses silent fallback when a specific DOWN source is expected.
func assertRollbackSource(logs, revision, wantSource string) error {
	if wantSource != "history" && wantSource != "snapshot" {
		return fmt.Errorf("expected rollback source must be history or snapshot, got %q", wantSource)
	}
	for _, match := range rollbackSourceLineRE.FindAllStringSubmatch(logs, -1) {
		if match[1] == revision && match[2] == wantSource {
			return nil
		}
	}
	return fmt.Errorf("rollback log for %s did not report source=%s", revision, wantSource)
}

func int32Ptr(v int32) *int32 { return ptr.To(v) }

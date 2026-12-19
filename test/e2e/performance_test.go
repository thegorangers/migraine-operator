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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/test/utils"
)

const (
	// configMapMaxBytes is the Kubernetes API server limit on a ConfigMap
	// (1 MiB, including keys and metadata overhead).
	configMapMaxBytes = 1 << 20

	// perfLongOptIn enables the real 31-minute wait past the production
	// 30m runningLongThreshold. Without it, the test runs a short Running
	// observability probe so the full 50-minute suite stays within budget.
	perfLongOptIn = "E2E_LONG_MIGRATION"
	perfLongSleep = 31 * time.Minute

	perfBudgetFileEnv     = "E2E_PERF_BUDGET_FILE"
	perfBudgetOverrideEnv = "E2E_PERF_BUDGET_OVERRIDE"
)

// perfScaleCase describes one catalogue scale run and its source transport.
type perfScaleCase struct {
	id    string
	count int
	image bool
}

// perfBudget bounds the wall-clock durations and mean MigraineRelease
// reconcile latency of one scale case. Values come from repeated baseline
// runs (see docs/performance-baseline.md), never from guessed constants.
type perfBudget struct {
	EndToEndSeconds        float64 `json:"endToEndSeconds"`
	JobSeconds             float64 `json:"jobSeconds"`
	MeanReconcileLatencyMs float64 `json:"meanReconcileLatencyMs"`
}

type perfBudgetFile struct {
	Version     int                   `json:"version"`
	Environment string                `json:"environment"`
	Formula     string                `json:"formula"`
	Budgets     map[string]perfBudget `json:"budgets"`
}

var perfScaleCases = []perfScaleCase{
	{id: "configmap-100", count: 100, image: false},
	{id: "image-100", count: 100, image: true},
	{id: "image-500", count: 500, image: true},
	{id: "image-1000", count: 1000, image: true},
}

// perfScaleMeasurement is emitted as a JSON line per completed case so the
// baseline document and budget calculation use raw machine data.
type perfScaleMeasurement struct {
	Case             string  `json:"case"`
	Revisions        int     `json:"revisions"`
	Source           string  `json:"source"`
	ArchiveBuildMs   float64 `json:"archiveBuildMs"`
	ArchiveTarBytes  int     `json:"archiveTarBytes"`
	ArchiveB64Bytes  int     `json:"archiveB64Bytes"`
	ImageBuildLoadMs float64 `json:"imageBuildLoadMs"`
	EndToEndSec      float64 `json:"endToEndSec"`
	JobSec           float64 `json:"jobSec"`
	CLIAppliedLogs   int     `json:"cliAppliedLogs"`
	// ManagerRSSMiB and PostgresRSSMiB are post-apply RSS readings sampled
	// after the release reaches Applied, not peak memory.
	ManagerRSSMiB          float64 `json:"managerRssMiB"`
	PostgresRSSMiB         float64 `json:"postgresRssMiB"`
	Reconciles             float64 `json:"reconciles"`
	APITotal               float64 `json:"apiRequests"`
	ReconcileDurationSec   float64 `json:"reconcileDurationSec"`
	MeanReconcileLatencyMs float64 `json:"meanReconcileLatencyMs"`
}

// perfMetricsSample holds the controller-runtime counters scraped from the
// manager's metrics endpoint for a single apply window. Reconcile counters and
// histograms are filtered strictly to controller="migrainerelease"; APITotal
// (rest_client_requests_total) has no controller label and is manager-wide.
type perfMetricsSample struct {
	Reconciles     float64
	ReconcileSum   float64
	ReconcileCount float64
	APITotal       float64
	ManagerRSS     float64
}

var perfAppliedLogRE = regexp.MustCompile(`Migration applied successfully`)

// TestLargeCataloguePreservesOrderAndCompleteness applies synthetic 100, 500
// and 1000-revision catalogues through ConfigMap (100 only, under the 1 MiB
// API limit) and OCI image sources (all three), then checks that PostgreSQL
// executed and recorded every revision in exact changelog order.
func TestLargeCataloguePreservesOrderAndCompleteness(t *testing.T) {
	cliImage := setupWorkflowManager(t)
	g := gomega.NewWithT(t)
	metricsURL, stopMetrics := startPerfManagerMetrics(g)
	t.Cleanup(stopMetrics)

	budgets := loadPerfBudgets(t)
	for _, tc := range perfScaleCases {
		t.Run(tc.id, func(t *testing.T) {
			g := gomega.NewWithT(t)
			ctx, ns, dsnSecret := setupWorkflowDatabase(t, "perf-"+tc.id)
			measurement := runPerfScaleCase(ctx, g, t, ns, dsnSecret, cliImage, tc, metricsURL)
			assertPerfBudget(t, budgets, tc.id, measurement)
			raw, err := json.Marshal(measurement)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			t.Logf("PERF_SCALE %s", raw)
		})
	}
}

func runPerfScaleCase(
	ctx context.Context, g gomega.Gomega, t *testing.T, ns, dsnSecret, cliImage string,
	tc perfScaleCase, metricsURL string,
) perfScaleMeasurement {
	t.Helper()
	const releaseName = "scale-release"
	defer func() {
		if t.Failed() {
			t.Logf("scale diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	revisions := buildScaleRevisions(tc.count)
	m := perfScaleMeasurement{
		Case:      tc.id,
		Revisions: tc.count,
		Source:    "configmap",
	}
	if tc.image {
		m.Source = "image"
	}

	archiveStart := time.Now()
	archiveB64, err := buildCatalogueArchive("v1.0.0", revisions)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	m.ArchiveBuildMs = float64(time.Since(archiveStart).Nanoseconds()) / 1e6
	rawTar, err := base64.StdEncoding.DecodeString(archiveB64)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	m.ArchiveTarBytes = len(rawTar)
	m.ArchiveB64Bytes = len(archiveB64)

	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, tc.id+"-1", "v1.0.0")).To(gomega.Succeed())
	var release *v1.MigraineRelease
	if tc.image {
		// 500/1000-revision base64 tars exceed the 1 MiB ConfigMap ceiling, so
		// they travel as an OCI image unpacked by the copy-migrations initContainer.
		if tc.count >= 500 {
			g.Expect(m.ArchiveB64Bytes).To(gomega.BeNumerically(">", configMapMaxBytes),
				"500/1000-revision archives must exceed the ConfigMap limit")
		}
		appImage := "migraine-e2e-perf-" + tc.id + ":v1.0.0"
		imgStart := time.Now()
		buildAppSourceImage(t, appImage, revisions)
		g.Expect(utils.LoadImageToKindClusterWithName(appImage)).To(gomega.Succeed())
		m.ImageBuildLoadMs = float64(time.Since(imgStart).Nanoseconds()) / 1e6
		// Source.Image is a repository without a tag: the operator appends
		// ":<release.Tag>" when building the initContainer image reference.
		release = NewMigraineRelease(Fixture{
			Namespace: ns, Name: releaseName, Tag: "v1.0.0", DeployID: tc.id + "-1",
			DSNSecretName: dsnSecret, SourceImage: "migraine-e2e-perf-" + tc.id, MigraineImage: cliImage,
		})
	} else {
		g.Expect(m.ArchiveB64Bytes).To(gomega.BeNumerically("<", configMapMaxBytes),
			"100-revision ConfigMap archive must stay below 1 MiB")
		g.Expect(applyLargeCatalogueConfigMap(ctx, ns, "scale-migrations", "v1.0.0", revisions)).To(gomega.Succeed())
		release = newWorkflowRelease(ns, releaseName, "scale-migrations", dsnSecret, cliImage, nil)
	}

	before := scrapePerfManagerMetrics(g, metricsURL)
	applyStart := time.Now()
	g.Expect(applyMigraineRelease(ctx, release)).To(gomega.Succeed())
	applied := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", tc.id+"-1")
	m.EndToEndSec = time.Since(applyStart).Seconds()
	after := scrapePerfManagerMetrics(g, metricsURL)
	m.Reconciles = math.Max(0, after.Reconciles-before.Reconciles)
	m.APITotal = math.Max(0, after.APITotal-before.APITotal)
	m.ReconcileDurationSec = math.Max(0, after.ReconcileSum-before.ReconcileSum)
	latencyCount := math.Max(0, after.ReconcileCount-before.ReconcileCount)
	g.Expect(latencyCount).To(gomega.BeNumerically(">", 0),
		"controller_runtime_reconcile_time_seconds_count{controller=\"migrainerelease\"} must advance during apply")
	m.MeanReconcileLatencyMs = (m.ReconcileDurationSec / latencyCount) * 1000

	assertReleaseJobIdentity(ctx, g, applied)
	out, err := runKubectl(ctx, kubectlGet, "job", applied.Status.Attempt.JobName, "-n", ns, "-o", "json")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	var job batchv1.Job
	g.Expect(json.Unmarshal([]byte(out), &job)).To(gomega.Succeed())
	g.Expect(job.Status.StartTime).NotTo(gomega.BeNil())
	g.Expect(job.Status.CompletionTime).NotTo(gomega.BeNil())
	m.JobSec = job.Status.CompletionTime.Sub(job.Status.StartTime.Time).Seconds()

	logs, err := jobContainerLogs(ctx, ns, applied.Status.Attempt.JobName)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	m.CLIAppliedLogs = len(perfAppliedLogRE.FindAllString(logs, -1))
	g.Expect(m.CLIAppliedLogs).To(gomega.Equal(tc.count),
		"CLI must log one successful apply per revision")

	assertPerfScalePostgresState(ctx, g, ns, revisions)
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	m.ManagerRSSMiB = after.ManagerRSS
	m.PostgresRSSMiB = readPostgresRSSMiB(ctx, g, ns)
	return m
}

// applyLargeCatalogueConfigMap uses Server-Side Apply because a ~293 KiB
// base64 archive exceeds the 256 KiB limit on the client-side kubectl apply
// last-applied-configuration annotation even though it fits the 1 MiB ConfigMap.
func applyLargeCatalogueConfigMap(
	ctx context.Context, namespace, name, version string, revisions []fixtureRevision,
) error {
	archiveB64, err := buildCatalogueArchive(version, revisions)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string]string{migrationsTarKey: archiveB64},
	})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "--server-side",
		"--field-manager=e2e-perf", "-n", namespace, "-f", "-")
	cmd.Stdin = bytes.NewReader(payload)
	_, err = runCommand(cmd)
	return err
}

func buildScaleRevisions(count int) []fixtureRevision {
	revisions := make([]fixtureRevision, 0, count)
	for i := 1; i <= count; i++ {
		name := fmt.Sprintf("%04d_scale_%04d", i, i)
		up := fmt.Sprintf("INSERT INTO perf_scale_order (seq, revision_name) VALUES (%d, '%s');\n", i, name)
		down := fmt.Sprintf("DELETE FROM perf_scale_order WHERE seq = %d;\n", i)
		if i == 1 {
			up = "CREATE TABLE perf_scale_order (seq integer PRIMARY KEY, revision_name text NOT NULL);\n" + up
			down = "DROP TABLE perf_scale_order;\n"
		}
		revisions = append(revisions, fixtureRevision{
			Name:       name,
			VersionDir: "v1.0.0",
			UpSQL:      up,
			DownSQL:    down,
		})
	}
	return revisions
}

func assertPerfScalePostgresState(ctx context.Context, g gomega.Gomega, ns string, revisions []fixtureRevision) {
	tablesOut, err := queryPostgres(ctx, ns,
		`SELECT COALESCE(json_agg(row_to_json(r) ORDER BY seq), '[]'::json) FROM (
			SELECT seq, revision_name FROM perf_scale_order
		) r;`)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	var inserted []struct {
		Seq          int    `json:"seq"`
		RevisionName string `json:"revision_name"`
	}
	g.Expect(json.Unmarshal([]byte(strings.TrimSpace(tablesOut)), &inserted)).To(gomega.Succeed())
	g.Expect(inserted).To(gomega.HaveLen(len(revisions)), "every scale revision must insert exactly one ordered row")
	for i, row := range inserted {
		g.Expect(row.Seq).To(gomega.Equal(i+1), "insert sequence gap or reordering at index %d", i)
		g.Expect(row.RevisionName).To(gomega.Equal(revisions[i].Name))
	}

	rows, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	active := activeRevisions(rows)
	g.Expect(active).To(gomega.HaveLen(len(revisions)), "migraine_revisions must record every active revision")
	for i, row := range active {
		g.Expect(row.Name).To(gomega.Equal(revisions[i].Name), "revision order at index %d", i)
		g.Expect(row.Tag).To(gomega.Equal("v1.0.0"))
		g.Expect(row.Checksum).To(gomega.Equal(calcH2([]byte(revisions[i].UpSQL))))
		if i > 0 {
			g.Expect(row.CreatedAt.After(active[i-1].CreatedAt)).To(gomega.BeTrue(),
				"created_at must advance across per-revision transactions (%s -> %s)", active[i-1].Name, row.Name)
		}
	}
}

// TestLongMigrationKeepsRunningStatusObservable verifies that a live migration
// Job is reported as Running (and past 30m as MigrationRunningLong in the
// opt-in E2E_LONG_MIGRATION=1 run) without ever being killed or recreated.
func TestLongMigrationKeepsRunningStatusObservable(t *testing.T) {
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "long-mig")
	g := gomega.NewWithT(t)
	const releaseName = "long-migration"
	defer func() {
		if t.Failed() {
			t.Logf("long-migration diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	longRun := os.Getenv(perfLongOptIn) == "1"
	sleepDuration := 20 * time.Second
	if longRun {
		// 31 minutes exceeds the production runningLongThreshold (30m) with
		// enough margin for the controller's 10s requeue to report the state.
		sleepDuration = perfLongSleep
	}

	revisions := []fixtureRevision{{
		Name:       "0001_slow_table",
		VersionDir: "v1.0.0",
		UpSQL: fmt.Sprintf("SELECT pg_sleep(%d);\nCREATE TABLE long_running_probe (id integer PRIMARY KEY);\n",
			int(sleepDuration.Seconds())),
		DownSQL: "DROP TABLE long_running_probe;\n",
	}}
	g.Expect(createCatalogueConfigMap(ctx, ns, "long-migrations", "v1.0.0", revisions)).To(gomega.Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "long-1", "v1.0.0")).To(gomega.Succeed())
	release := newWorkflowRelease(ns, releaseName, "long-migrations", dsnSecret, cliImage, nil)
	g.Expect(applyMigraineRelease(ctx, release)).To(gomega.Succeed())

	jobName, jobUID, startTime := waitForRunningReleaseAndJob(ctx, g, ns, releaseName)
	assertLiveJobUntouched(ctx, g, ns, jobName, jobUID, startTime)

	if longRun {
		elapsed := waitForRunningLongCondition(ctx, g, ns, releaseName, jobName, jobUID, startTime)
		t.Logf("MigrationRunningLong observed after %s on the unmodified Job startTime", elapsed)
	}

	waitForLongReleaseApplied(ctx, g, ns, releaseName, jobName, jobUID, startTime)
	assertTableExists(ctx, g, ns, "long_running_probe")
	rows, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(assertRevisionSet(rows, map[string]string{"0001_slow_table": "v1.0.0"})).To(gomega.Succeed())
	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(jobs).To(gomega.HaveLen(1), "the controller must never kill or recreate a long-running Job")
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

func waitForRunningReleaseAndJob(
	ctx context.Context, g gomega.Gomega, ns, name string,
) (string, string, time.Time) {
	var jobName, jobUID string
	var startTime time.Time
	g.Eventually(func() bool {
		rel, err := getWorkflowRelease(ctx, ns, name)
		if err == nil && rel.Status.Phase == v1.PhaseFailed {
			g.Expect(formatReleaseFailure(name, rel.Status.Conditions)).NotTo(gomega.HaveOccurred())
		}
		if err != nil || rel.Status.Attempt == nil || rel.Status.Attempt.JobName == "" {
			return false
		}
		out, jobErr := runKubectl(ctx, kubectlGet, "job", rel.Status.Attempt.JobName, "-n", ns, "-o", "json")
		if jobErr != nil {
			return false
		}
		var job batchv1.Job
		if json.Unmarshal([]byte(out), &job) != nil || job.Status.StartTime == nil ||
			job.Spec.ActiveDeadlineSeconds != nil {
			return false
		}
		if findReadyReason(rel.Status.Conditions) != v1.ReasonMigrationRunning {
			return false
		}
		jobName, jobUID, startTime = job.Name, string(job.UID), job.Status.StartTime.Time
		return true
	}, 3*time.Minute, 2*time.Second).Should(gomega.BeTrue(), "release did not enter Running with a live Job")
	return jobName, jobUID, startTime
}

func findReadyReason(conditions []metav1.Condition) string {
	for _, cond := range conditions {
		if cond.Type == v1.ConditionReady {
			return cond.Reason
		}
	}
	return ""
}

func assertRunningReason(ctx context.Context, g gomega.Gomega, ns, name, want string) string {
	rel, err := getWorkflowRelease(ctx, ns, name)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(rel.Status.Phase).To(gomega.Equal(v1.PhaseRunning))
	for _, cond := range rel.Status.Conditions {
		if cond.Type == v1.ConditionReady {
			g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(gomega.Equal(want))
			return cond.Message
		}
	}
	g.Expect(false).To(gomega.BeTrue(), "release has no Ready condition")
	return ""
}

func waitForRunningLongCondition(
	ctx context.Context, g gomega.Gomega, ns, name, jobName, jobUID string, startTime time.Time,
) time.Duration {
	threshold := 30 * time.Minute
	for time.Since(startTime) < threshold {
		time.Sleep(15 * time.Second)
		assertLiveJobUntouched(ctx, g, ns, jobName, jobUID, startTime)
		// Re-check after the sleep: a 15s nap that started at 29m55s wakes
		// after the controller has already crossed the 30m threshold.
		if time.Since(startTime) >= threshold {
			break
		}
		msg := assertRunningReason(ctx, g, ns, name, v1.ReasonMigrationRunning)
		g.Expect(msg).NotTo(gomega.ContainSubstring("over 30m0s"))
	}
	// The reconciler requeues every 10s; allow 90s after the 30m mark. The
	// callback must return the observed reason rather than calling g.Expect
	// with the outer FailNow handler: at 30m00s the previous 10s requeue may
	// not have run yet, and a transient MigrationRunning must be retried.
	var observed time.Duration
	g.Eventually(func() (string, error) {
		assertLiveJobUntouched(ctx, g, ns, jobName, jobUID, startTime)
		rel, err := getWorkflowRelease(ctx, ns, name)
		if err != nil {
			return "", err
		}
		for _, cond := range rel.Status.Conditions {
			if cond.Type == v1.ConditionReady {
				if cond.Status == metav1.ConditionFalse && cond.Reason == v1.ReasonMigrationRunningLong {
					observed = time.Since(startTime)
				}
				return cond.Reason + "|" + cond.Message, nil
			}
		}
		return "", fmt.Errorf("release %s has no Ready condition", name)
	}, 90*time.Second, 5*time.Second).Should(gomega.MatchRegexp(`^MigrationRunningLong\|.*over 30m0s`))
	return observed
}

func assertLiveJobUntouched(
	ctx context.Context, g gomega.Gomega, ns, jobName, jobUID string, startTime time.Time,
) {
	out, err := runKubectl(ctx, kubectlGet, "job", jobName, "-n", ns, "-o", "json")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	var job batchv1.Job
	g.Expect(json.Unmarshal([]byte(out), &job)).To(gomega.Succeed())
	g.Expect(string(job.UID)).To(gomega.Equal(jobUID))
	g.Expect(job.Status.StartTime).NotTo(gomega.BeNil())
	g.Expect(job.Status.StartTime.Time.Equal(startTime)).To(gomega.BeTrue(),
		"job status.startTime must be preserved verbatim (not patched or reset)")
	g.Expect(job.DeletionTimestamp).To(gomega.BeNil(), "running Job must not be deleted")
	g.Expect(job.Status.Failed).To(gomega.BeZero(), "running Job must not fail or be killed")
}

func waitForLongReleaseApplied(
	ctx context.Context, g gomega.Gomega, ns, name, jobName, jobUID string, startTime time.Time,
) {
	deadline := time.Now().Add(36 * time.Minute)
	for {
		assertLiveJobUntouched(ctx, g, ns, jobName, jobUID, startTime)
		rel, err := getWorkflowRelease(ctx, ns, name)
		if err == nil {
			if rel.Status.Phase == v1.PhaseFailed {
				g.Expect(formatReleaseFailure(name, rel.Status.Conditions)).NotTo(gomega.HaveOccurred())
			}
			if rel.Status.Phase == v1.PhaseApplied {
				return
			}
		}
		g.Expect(time.Now().Before(deadline)).To(gomega.BeTrue(), "long migration did not complete naturally")
		time.Sleep(5 * time.Second)
	}
}

// loadPerfBudgets fails closed: measurement-only mode requires an explicit
// E2E_PERF_BUDGET_FILE=off. Any missing/unreadable file, malformed JSON,
// missing case or nonpositive budget aborts the run before migrations start.
func loadPerfBudgets(t *testing.T) map[string]perfBudget {
	t.Helper()
	g := gomega.NewWithT(t)
	if os.Getenv(perfBudgetFileEnv) == "off" {
		return nil
	}
	path := os.Getenv(perfBudgetFileEnv)
	if path == "" {
		_, thisFile, _, ok := runtime.Caller(0)
		g.Expect(ok).To(gomega.BeTrue())
		path = filepath.Join(filepath.Dir(thisFile), "testdata", "performance-budgets.json")
	}
	budgets, err := readPerfBudgetFile(path)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"performance budget gate is fail-closed; set %s=off explicitly for measurement-only runs", perfBudgetFileEnv)
	g.Expect(validatePerfBudgets(budgets, perfScaleCases)).To(gomega.Succeed())
	if override := os.Getenv(perfBudgetOverrideEnv); override != "" {
		g.Expect(applyPerfBudgetOverride(budgets, override)).To(gomega.Succeed())
	}
	return budgets
}

func readPerfBudgetFile(path string) (map[string]perfBudget, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read performance budget file %s: %w", path, err)
	}
	var parsed perfBudgetFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode performance budget file %s: %w", path, err)
	}
	if parsed.Budgets == nil {
		return nil, fmt.Errorf("performance budget file %s has no budgets map", path)
	}
	return parsed.Budgets, nil
}

func validatePerfBudgets(budgets map[string]perfBudget, required []perfScaleCase) error {
	if len(budgets) == 0 {
		return fmt.Errorf("performance budgets map is empty")
	}
	for _, tc := range required {
		b, ok := budgets[tc.id]
		if !ok {
			return fmt.Errorf("missing performance budget for required case %s", tc.id)
		}
		if err := validateSinglePerfBudget(b); err != nil {
			return fmt.Errorf("case %s: %w", tc.id, err)
		}
	}
	return nil
}

func validateSinglePerfBudget(b perfBudget) error {
	if b.EndToEndSeconds <= 0 || math.IsNaN(b.EndToEndSeconds) || math.IsInf(b.EndToEndSeconds, 0) ||
		b.JobSeconds <= 0 || math.IsNaN(b.JobSeconds) || math.IsInf(b.JobSeconds, 0) ||
		b.MeanReconcileLatencyMs <= 0 || math.IsNaN(b.MeanReconcileLatencyMs) || math.IsInf(b.MeanReconcileLatencyMs, 0) {
		return fmt.Errorf("budgets must be positive finite durations (got %+v)", b)
	}
	return nil
}

func applyPerfBudgetOverride(budgets map[string]perfBudget, override string) error {
	caseID, secs, ok := strings.Cut(override, ":")
	if !ok || caseID == "" {
		return fmt.Errorf("budget override %q must be <case-id>:<seconds>", override)
	}
	entry, exists := budgets[caseID]
	if !exists {
		return fmt.Errorf("budget override targets unknown case %q", caseID)
	}
	val, err := strconv.ParseFloat(secs, 64)
	if err != nil || val <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return fmt.Errorf("budget override %q must carry a positive finite duration in seconds", override)
	}
	entry.EndToEndSeconds = val
	if err := validateSinglePerfBudget(entry); err != nil {
		return err
	}
	budgets[caseID] = entry
	return nil
}

func assertPerfBudget(t *testing.T, budgets map[string]perfBudget, caseID string, m perfScaleMeasurement) {
	t.Helper()
	if budgets == nil {
		return // explicit E2E_PERF_BUDGET_FILE=off measurement-only mode
	}
	budget, ok := budgets[caseID]
	g := gomega.NewWithT(t)
	g.Expect(ok).To(gomega.BeTrue(), "missing performance budget for case %s (fail-closed)", caseID)
	g.Expect(validateSinglePerfBudget(budget)).To(gomega.Succeed(), "invalid performance budget for case %s", caseID)
	g.Expect(m.EndToEndSec).To(gomega.BeNumerically("<=", budget.EndToEndSeconds),
		"%s end-to-end apply %.2fs exceeded budget %.2fs", caseID, m.EndToEndSec, budget.EndToEndSeconds)
	g.Expect(m.JobSec).To(gomega.BeNumerically("<=", budget.JobSeconds),
		"%s Job duration %.2fs exceeded budget %.2fs", caseID, m.JobSec, budget.JobSeconds)
	g.Expect(m.MeanReconcileLatencyMs).To(gomega.BeNumerically("<=", budget.MeanReconcileLatencyMs),
		"%s mean reconcile latency %.2fms exceeded budget %.2fms",
		caseID, m.MeanReconcileLatencyMs, budget.MeanReconcileLatencyMs)
}

// TestPerfUnitBudgetSensitivity checks scale fixture ordering, archive size
// against the 1 MiB ConfigMap ceiling, and budget override math.
func TestPerfUnitBudgetSensitivity(t *testing.T) {
	g := gomega.NewWithT(t)
	revisions := buildScaleRevisions(1000)
	g.Expect(revisions).To(gomega.HaveLen(1000))
	g.Expect(revisions[0].Name).To(gomega.Equal("0001_scale_0001"))
	g.Expect(revisions[999].Name).To(gomega.Equal("1000_scale_1000"))
	archive, err := buildCatalogueArchive("v1.0.0", revisions)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(len(archive)).To(gomega.BeNumerically(">", configMapMaxBytes))

	budgets := map[string]perfBudget{
		"image-100": {EndToEndSeconds: 10, JobSeconds: 10, MeanReconcileLatencyMs: 15},
	}
	g.Expect(applyPerfBudgetOverride(budgets, "image-100:0.05")).To(gomega.Succeed())
	g.Expect(budgets["image-100"]).To(gomega.Equal(perfBudget{
		EndToEndSeconds: 0.05, JobSeconds: 10, MeanReconcileLatencyMs: 15,
	}))
	for _, bad := range []string{
		"missing-separator", "unknown-case:1", "image-100:0", "image-100:-2",
		"image-100:NaN", "image-100:+Inf", "image-100:abc",
	} {
		g.Expect(applyPerfBudgetOverride(budgets, bad)).To(gomega.HaveOccurred(), "override %q must be rejected", bad)
	}
}

// TestPerfUnitBudgetFailClosed verifies that every non-explicit path through
// the budget gate rejects missing/deleted files, wrong paths, missing cases
// and nonpositive or missing latency budgets.
func TestPerfUnitBudgetFailClosed(t *testing.T) {
	g := gomega.NewWithT(t)
	t.Setenv(perfBudgetFileEnv, "off")
	g.Expect(loadPerfBudgets(t)).To(gomega.BeNil(), "only explicit off opts out of budget enforcement")

	valid := make(map[string]perfBudget, len(perfScaleCases))
	for _, tc := range perfScaleCases {
		valid[tc.id] = perfBudget{EndToEndSeconds: 20, JobSeconds: 15, MeanReconcileLatencyMs: 25}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "budgets.json")
	writeBudgets := func(b map[string]perfBudget) {
		raw, err := json.Marshal(perfBudgetFile{Version: 1, Budgets: b})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(os.WriteFile(path, raw, 0o600)).To(gomega.Succeed())
	}

	writeBudgets(valid)
	loaded, err := readPerfBudgetFile(path)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(validatePerfBudgets(loaded, perfScaleCases)).To(gomega.Succeed())

	// Deleted file and wrong path must both fail closed.
	g.Expect(os.Remove(path)).To(gomega.Succeed())
	_, err = readPerfBudgetFile(path)
	g.Expect(err).To(gomega.HaveOccurred(), "deleted budget file must fail")
	_, err = readPerfBudgetFile(filepath.Join(dir, "wrong", "missing.json"))
	g.Expect(err).To(gomega.HaveOccurred(), "wrong budget path must fail")

	// Malformed JSON must fail closed.
	g.Expect(os.WriteFile(path, []byte("{broken"), 0o600)).To(gomega.Succeed())
	_, err = readPerfBudgetFile(path)
	g.Expect(err).To(gomega.HaveOccurred(), "malformed budget JSON must fail")

	// A missing required case must fail closed.
	missingCase := maps.Clone(valid)
	delete(missingCase, "image-500")
	g.Expect(validatePerfBudgets(missingCase, perfScaleCases)).To(gomega.HaveOccurred())

	// Nonpositive or omitted (zero) latency/duration budgets must fail closed.
	for _, bad := range []perfBudget{
		{EndToEndSeconds: 0, JobSeconds: 15, MeanReconcileLatencyMs: 25},
		{EndToEndSeconds: 20, JobSeconds: -1, MeanReconcileLatencyMs: 25},
		{EndToEndSeconds: 20, JobSeconds: 15, MeanReconcileLatencyMs: 0},
		{EndToEndSeconds: math.NaN(), JobSeconds: 15, MeanReconcileLatencyMs: 25},
	} {
		invalid := maps.Clone(valid)
		invalid["image-1000"] = bad
		g.Expect(validatePerfBudgets(invalid, perfScaleCases)).To(gomega.HaveOccurred(), "budget %+v must fail", bad)
	}
}

func startPerfManagerMetrics(g gomega.Gomega) (string, func()) {
	_, err := utils.Run(exec.Command("kubectl", "patch", "deployment",
		"migraine-operator-controller-manager", "-n", "migraine-operator-system",
		"--type=json", "-p", `[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--metrics-bind-address=:8080"}]`))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = utils.Run(exec.Command("kubectl", "rollout", "status", "deployment/migraine-operator-controller-manager",
		"-n", "migraine-operator-system", "--timeout=120s"))
	g.Expect(err).NotTo(gomega.HaveOccurred())

	podOut, err := utils.Run(exec.Command("kubectl", "get", "pods", "-n", "migraine-operator-system",
		"-l", "control-plane=controller-manager", "-o", "jsonpath={.items[0].metadata.name}"))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	podName := strings.TrimSpace(podOut)
	g.Expect(podName).NotTo(gomega.BeEmpty())

	port := freeLocalPort()
	pfCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pfCtx, "kubectl", "port-forward", "pod/"+podName,
		"-n", "migraine-operator-system", "--address=127.0.0.1", fmt.Sprintf("%d:8080", port))
	var pfOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &pfOut, &pfOut
	g.Expect(cmd.Start()).To(gomega.Succeed())
	stop := func() {
		cancel()
		_ = cmd.Wait()
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	g.Eventually(func() int {
		resp, getErr := http.Get(baseURL + "/metrics") //nolint:noctx // local port-forward readiness probe
		if getErr != nil {
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}, 30*time.Second, 500*time.Millisecond).Should(gomega.Equal(http.StatusOK), "metrics endpoint: %s", pfOut.String())
	return baseURL, stop
}

func scrapePerfManagerMetrics(g gomega.Gomega, baseURL string) perfMetricsSample {
	resp, err := http.Get(baseURL + "/metrics") //nolint:noctx // local port-forward scrape
	g.Expect(err).NotTo(gomega.HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	g.Expect(resp.StatusCode).To(gomega.Equal(http.StatusOK))
	body, err := io.ReadAll(resp.Body)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	var sample perfMetricsSample
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		val, parseErr := strconv.ParseFloat(fields[1], 64)
		if parseErr != nil {
			continue
		}
		switch {
		case strings.HasPrefix(fields[0], `controller_runtime_reconcile_total{`) &&
			strings.Contains(fields[0], `controller="migrainerelease"`):
			sample.Reconciles += val
		case strings.HasPrefix(fields[0], `controller_runtime_reconcile_time_seconds_sum{`) &&
			strings.Contains(fields[0], `controller="migrainerelease"`):
			sample.ReconcileSum += val
		case strings.HasPrefix(fields[0], `controller_runtime_reconcile_time_seconds_count{`) &&
			strings.Contains(fields[0], `controller="migrainerelease"`):
			sample.ReconcileCount += val
		case strings.HasPrefix(fields[0], "rest_client_requests_total{"):
			sample.APITotal += val
		case fields[0] == "process_resident_memory_bytes":
			sample.ManagerRSS = val / (1024 * 1024)
		}
	}
	return sample
}

func readPostgresRSSMiB(ctx context.Context, g gomega.Gomega, ns string) float64 {
	out, err := runKubectl(ctx, "exec", "deploy/"+postgresAppName, "-n", ns, "--",
		"sh", "-c", "cat /sys/fs/cgroup/memory.current 2>/dev/null || cat /sys/fs/cgroup/memory/memory.usage_in_bytes")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	bytesUsed, err := strconv.ParseFloat(strings.TrimSpace(out), 64)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return bytesUsed / (1024 * 1024)
}

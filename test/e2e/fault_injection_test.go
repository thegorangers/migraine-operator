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
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
)

var postIndexRevision = fixtureRevision{
	Name:       "0003_create_gadgets",
	VersionDir: "v1.1.0",
	UpSQL:      "CREATE TABLE gadgets (id bigserial PRIMARY KEY, label text NOT NULL);\n",
	DownSQL:    "DROP TABLE gadgets;\n",
}

// TestFaultInjectionNonTransactionalRecovery drops the migration connection
// right before and right after a CREATE INDEX CONCURRENTLY statement against
// real PostgreSQL, then drives recovery through the real `migraine repair`
// CLI inside the cluster.
func TestFaultInjectionNonTransactionalRecovery(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		outcome   string
		wantIndex bool
	}{
		{mode: "before", outcome: "not-completed", wantIndex: false},
		{mode: "after", outcome: "completed", wantIndex: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			runNonTransactionalFaultScenario(t, tc.mode, tc.outcome, tc.wantIndex)
		})
	}
}

func runNonTransactionalFaultScenario(t *testing.T, mode, outcome string, wantIndex bool) {
	g := NewWithT(t)
	ctx, ns, baseDSN, cliImage := setupWorkflowEnvironment(t, "fault-"+mode)
	const releaseName = "fault-recovery"
	defer func() {
		if t.Failed() {
			t.Logf("fault-injection diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	proxyDSN, proxyControlURL, stopProxy, err := installPGFaultProxy(ctx, ns, baseDSN)
	g.Expect(err).NotTo(HaveOccurred())
	defer stopProxy()

	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-1", "")).To(Succeed())
	release := newWorkflowRelease(ns, releaseName, "catalogue-v1", proxyDSN, cliImage, nil)
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	first := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "deploy-1")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})

	indexUp := "CREATE INDEX CONCURRENTLY idx_widgets_name ON widgets(name); -- fault:" + mode + "\n"
	indexDown := "DROP INDEX CONCURRENTLY IF EXISTS idx_widgets_name;\n"
	indexRevision := fixtureRevision{
		Name:       "0002_add_name_idx",
		VersionDir: "v1.1.0",
		UpSQL:      indexUp,
		DownSQL:    indexDown,
	}
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, indexRevision, postIndexRevision})).To(Succeed())

	armNeedle := "-- fault:" + mode
	g.Expect(armPGProxyFault(ctx, proxyControlURL, mode, armNeedle)).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())

	failed, failedLogs := waitForReleaseFailure(ctx, g, ns, releaseName, string(first.Status.Attempt.JobUID))
	g.Expect(waitForPGProxyFault(ctx, proxyControlURL)).To(Succeed())
	assertReleaseJobIdentity(ctx, g, failed)
	assertLastSuccessPreserved(g, failed, first)
	g.Expect(failedLogs).NotTo(ContainSubstring(extractPasswordFromSecret(ctx, g, ns, proxyDSN)))
	assertPostgresIndexState(ctx, g, ns, wantIndex)
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})
	assertTableMissing(ctx, g, ns, "gadgets")

	markers := listRepairMarkers(ctx, g, ns, cliImage, proxyDSN, releaseName)
	g.Expect(markers).To(HaveLen(1))
	g.Expect(markers[0].Direction).To(Equal("up"))
	g.Expect(markers[0].Name).To(Equal("0002_add_name_idx"))
	g.Expect(markers[0].Tag).To(Equal("v1.1.0"))

	// Deleting the failed Job must not bypass the CLI repair guard: the fresh
	// Job fails on the unresolved marker before running 0003.
	_, err = runKubectl(ctx, "delete", "job", failed.Status.Attempt.JobName, "-n", ns,
		"--wait=true", "--timeout=60s")
	g.Expect(err).NotTo(HaveOccurred())
	blocked, blockedLogs := waitForReleaseFailure(ctx, g, ns, releaseName, string(failed.Status.Attempt.JobUID))
	g.Expect(blockedLogs).To(ContainSubstring("unresolved repair operation(s)"))
	g.Expect(blockedLogs).To(ContainSubstring("migraine repair list"))
	assertTableMissing(ctx, g, ns, "gadgets")
	assertNoDSNLeak(ctx, g, ns, releaseName, proxyDSN)

	resolveOut, err := runMigraineCLIJob(ctx, ns, "repair-resolve-up", cliImage, proxyDSN,
		"repair", "resolve", "--id", markers[0].ID.String(), "--outcome", outcome, "--yes")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resolveOut).To(ContainSubstring(markers[0].ID.String()))
	assertRepairListEmpty(ctx, g, ns, cliImage, proxyDSN)
	assertPostgresIndexState(ctx, g, ns, wantIndex)
	if outcome == "completed" {
		assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
			"0001_create_widgets": "v1.0.0",
			"0002_add_name_idx":   "v1.1.0",
		})
	}

	// A normal apply after repair resumes safely, applying or skipping 0002
	// according to the confirmed outcome and then running 0003.
	resumed := waitForFreshReleaseAppliedAfterJobDelete(ctx, g, ns, releaseName, blocked.Status.Attempt.JobName)
	g.Expect(resumed.Status.CurrentTag).To(Equal("v1.1.0"))
	assertPostgresIndexState(ctx, g, ns, true)
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets", "gadgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
		"0002_add_name_idx":   "v1.1.0",
		"0003_create_gadgets": "v1.1.0",
	})

	runNonTransactionalDownScenario(ctx, g, ns, releaseName, cliImage, proxyDSN, proxyControlURL,
		"catalogue-v1", mode, outcome, resumed)
	assertNoDSNLeak(ctx, g, ns, releaseName, proxyDSN)
}

func runNonTransactionalDownScenario(
	ctx context.Context, g Gomega, ns, releaseName, cliImage, proxyDSN, proxyControlURL, catalogueV1, mode, outcome string,
	prev *v1.MigraineRelease,
) {
	indexDown := "DROP INDEX CONCURRENTLY IF EXISTS idx_widgets_name"
	g.Expect(armPGProxyFault(ctx, proxyControlURL, mode, indexDown)).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-2-rollback", "")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"`+catalogueV1+`"}}}}`)).To(Succeed())

	failed, _ := waitForReleaseFailure(ctx, g, ns, releaseName, string(prev.Status.Attempt.JobUID))
	g.Expect(waitForPGProxyFault(ctx, proxyControlURL)).To(Succeed())
	assertLastSuccessPreserved(g, failed, prev)
	assertPostgresIndexState(ctx, g, ns, mode == "before")
	assertTableMissing(ctx, g, ns, "gadgets")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
		"0002_add_name_idx":   "v1.1.0",
	})

	markers := listRepairMarkers(ctx, g, ns, cliImage, proxyDSN, releaseName)
	g.Expect(markers).To(HaveLen(1))
	g.Expect(markers[0].Direction).To(Equal("down"))
	g.Expect(markers[0].Name).To(Equal("0002_add_name_idx"))

	resolveOut, err := runMigraineCLIJob(ctx, ns, "repair-resolve-down", cliImage, proxyDSN,
		"repair", "resolve", "--id", markers[0].ID.String(), "--outcome", outcome, "--yes")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resolveOut).To(ContainSubstring(markers[0].ID.String()))
	assertRepairListEmpty(ctx, g, ns, cliImage, proxyDSN)
	assertPostgresIndexState(ctx, g, ns, outcome == "not-completed")
	if outcome == "not-completed" {
		assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
			"0001_create_widgets": "v1.0.0",
			"0002_add_name_idx":   "v1.1.0",
		})
	} else {
		assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
			"0001_create_widgets": "v1.0.0",
		})
	}

	// For before/not-completed the index and active revision survived; the next
	// apply safely re-runs DROP INDEX CONCURRENTLY and retires the revision.
	// For after/completed the retry observes the already-retired schema.
	final := waitForFreshReleaseAppliedAfterJobDelete(ctx, g, ns, releaseName, failed.Status.Attempt.JobName)
	g.Expect(final.Status.CurrentTag).To(Equal("v1.0.0"))
	assertPostgresIndexState(ctx, g, ns, false)
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})
}

func listRepairMarkers(
	ctx context.Context, g Gomega, ns, cliImage, dsnSecret, releaseName string,
) []repairMarker {
	out, err := runMigraineCLIJob(ctx, ns, "repair-list", cliImage, dsnSecret, "repair", "list")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(out).NotTo(ContainSubstring(extractPasswordFromSecret(ctx, g, ns, dsnSecret)))
	g.Expect(out).NotTo(ContainSubstring(releaseName))
	markers, err := parseRepairList(out)
	g.Expect(err).NotTo(HaveOccurred())
	return markers
}

func assertRepairListEmpty(ctx context.Context, g Gomega, ns, cliImage, dsnSecret string) {
	out, err := runMigraineCLIJob(ctx, ns, "repair-list-empty", cliImage, dsnSecret, "repair", "list")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(strings.TrimSpace(out)).To(Equal("No unresolved repair operations."))
}

func assertPostgresIndexState(ctx context.Context, g Gomega, ns string, wantExists bool) {
	out, err := queryPostgres(ctx, ns, `SELECT COALESCE((
		SELECT i.indisvalid::text FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relname = 'idx_widgets_name'), '');`)
	g.Expect(err).NotTo(HaveOccurred())
	if wantExists {
		g.Expect(strings.TrimSpace(out)).To(Equal("true"), "idx_widgets_name must exist and be valid")
	} else {
		g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "idx_widgets_name must not exist")
	}
}

func TestFaultInjectionUnitParseRepairList(t *testing.T) {
	g := NewWithT(t)
	markers, err := parseRepairList(
		"ID\tDIRECTION\tNAME\tTAG\tCREATED AT\n" +
			"3f6c8d2e-1234-4abc-9def-0123456789ab  up  0002_idx  v1.1.0  2026-12-18T01:00:00Z\n")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(markers).To(HaveLen(1))
	g.Expect(markers[0].Direction).To(Equal("up"))
	g.Expect(markers[0].Name).To(Equal("0002_idx"))

	empty, err := parseRepairList("No unresolved repair operations.\n")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(empty).To(BeEmpty())

	_, err = parseRepairList("ID DIRECTION NAME TAG\nnot-a-uuid up 0002_idx v1.1.0\n")
	g.Expect(err).To(HaveOccurred(), "malformed UUID must fail parsing rather than be skipped")
	_, err = parseRepairList("unexpected banner output\n")
	g.Expect(err).To(HaveOccurred(), "non-empty output without markers must not pass as an empty list")
}

// TestFaultInjectionUnitMidSetPrefixSensitivity verifies the exact PostgreSQL
// assertions used by the mid-set and repair scenarios reject unsafe states.
func TestFaultInjectionUnitMidSetPrefixSensitivity(t *testing.T) {
	widgetsOnly := map[string]bool{"widgets": true}
	validPrefix := []Revision{
		{Name: "0001_create_widgets", Tag: "v1.0.0"},
	}
	if err := checkAppliedPostgresState(widgetsOnly, validPrefix, []string{"widgets"},
		map[string]string{"0001_create_widgets": "v1.0.0"}); err != nil {
		t.Fatalf("valid mid-set prefix rejected: %v", err)
	}
	for name, rows := range map[string][]Revision{
		"failed 0002 booked as active": {
			{Name: "0001_create_widgets", Tag: "v1.0.0"},
			{Name: "0002_bad_gadgets", Tag: "v1.0.0"},
		},
		"prefix 0001 missing": {},
		"0003 ran after 0002 failure": {
			{Name: "0001_create_widgets", Tag: "v1.0.0"},
			{Name: "0003_after_gadgets", Tag: "v1.0.0"},
		},
	} {
		if err := checkAppliedPostgresState(widgetsOnly, rows, []string{"widgets"},
			map[string]string{"0001_create_widgets": "v1.0.0"}); err == nil {
			t.Fatalf("unsafe state %q was accepted", name)
		}
	}
	if err := checkAppliedPostgresState(map[string]bool{}, validPrefix, []string{"widgets"},
		map[string]string{"0001_create_widgets": "v1.0.0"}); err == nil {
		t.Fatal("missing widgets table was accepted")
	}
}

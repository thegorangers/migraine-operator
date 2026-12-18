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
	"testing"
	"time"

	. "github.com/onsi/gomega"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
)

var slowWidgetRevision = fixtureRevision{
	Name:       "0001_create_widgets",
	VersionDir: "v1.0.0",
	UpSQL: "CREATE TABLE widgets (id bigserial PRIMARY KEY, name text NOT NULL);\n" +
		"INSERT INTO widgets (name) VALUES ('alpha');\nSELECT pg_sleep(20);\n",
	DownSQL: "DROP TABLE widgets;\n",
}

// TestRecoveryOperatorCrashDeletedJobAndDesiredChange exercises operator and
// Job lifecycle faults against live PostgreSQL migrations.
func TestRecoveryOperatorCrashDeletedJobAndDesiredChange(t *testing.T) {
	t.Run("OperatorCrashAfterJobCreate", func(t *testing.T) {
		runOperatorCrashScenario(t)
	})
	t.Run("DeletedRunningJob", func(t *testing.T) {
		runDeletedJobScenario(t)
	})
	t.Run("DesiredChangeDuringRunning", func(t *testing.T) {
		runDesiredChangeScenario(t)
	})
}

func runOperatorCrashScenario(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "crash")
	const releaseName = "crash-recovery"
	defer func() {
		if t.Failed() {
			t.Logf("crash-recovery diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()
	defer scaleManagerTo(ctx, g, 1)
	scaleManagerTo(ctx, g, 2)

	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{slowWidgetRevision})).To(Succeed())
	release := NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.0.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-v1", MigraineImage: cliImage,
	})
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	running := waitForReleaseRunningWithJob(ctx, g, ns, releaseName)
	assertReleaseJobIdentity(ctx, g, running)

	// Kill the current leader while the migration Job is still running, so the
	// surviving replica must adopt the existing Job by owner UID + fingerprint.
	leader := currentLeaderPodName(ctx, g)
	_, err := runKubectl(ctx, "delete", "pod", leader, "-n", namespace, "--wait=false")
	g.Expect(err).NotTo(HaveOccurred())

	after := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "")
	g.Expect(after.Status.Attempt.JobName).To(Equal(running.Status.Attempt.JobName))
	g.Expect(after.Status.Attempt.JobUID).To(Equal(running.Status.Attempt.JobUID))

	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jobs).To(HaveLen(1), "operator failover must not create a duplicate Job")
	rows, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRevisionSet(rows, map[string]string{"0001_create_widgets": "v1.0.0"})).To(Succeed())
	assertTableExists(ctx, g, ns, "widgets")
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

func runDeletedJobScenario(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "deljob")
	const releaseName = "deleted-job"
	defer func() {
		if t.Failed() {
			t.Logf("deleted-job diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{slowWidgetRevision})).To(Succeed())
	release := NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.0.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-v1", MigraineImage: cliImage,
	})
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	running := waitForReleaseRunningWithJob(ctx, g, ns, releaseName)

	// Deleting the active Job interrupts the transaction; the operator must
	// recreate the missing Job with a fresh UID and finish the migration once.
	_, err := runKubectl(ctx, "delete", "job", running.Status.Attempt.JobName, "-n", ns,
		"--wait=true", "--timeout=60s")
	g.Expect(err).NotTo(HaveOccurred())

	applied := waitForReleaseAppliedWithNewUID(ctx, g, ns, releaseName, string(running.Status.Attempt.JobUID))
	assertReleaseJobIdentity(ctx, g, applied)
	g.Expect(applied.Status.Attempt.JobUID).NotTo(Equal(running.Status.Attempt.JobUID))
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})
	out, err := queryPostgres(ctx, ns, "SELECT count(*) FROM widgets;")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(out).To(Equal("1\n"), "rolled-back interrupted transaction must not duplicate rows")
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

func runDesiredChangeScenario(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "midrun")
	const releaseName = "desired-midrun"
	defer func() {
		if t.Failed() {
			t.Logf("desired-change diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{slowWidgetRevision})).To(Succeed())
	release := NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.0.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-v1", MigraineImage: cliImage,
	})
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	running := waitForReleaseRunningWithJob(ctx, g, ns, releaseName)

	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())

	// The in-flight Job must finish uninterrupted and complete before the
	// controller starts a second Job; an Applied status must never pair the
	// v1.1.0 desired tag with the old v1.0.0 attempt's outcome.
	deadline := time.Now().Add(3 * time.Minute)
	var second *v1.MigraineRelease
	for time.Now().Before(deadline) {
		current, err := getWorkflowRelease(ctx, ns, releaseName)
		g.Expect(err).NotTo(HaveOccurred())
		if current.Status.Phase == v1.PhaseApplied && current.Status.Attempt != nil {
			g.Expect(current.Status.CurrentTag).To(Equal(current.Status.Attempt.Tag),
				"Applied must record the actual attempt's tag")
		}
		if current.Status.Attempt != nil && current.Status.Attempt.Tag == "v1.1.0" &&
			current.Status.Phase == v1.PhaseApplied {
			second = current
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	g.Expect(second).NotTo(BeNil(), "release did not advance to v1.1.0")
	g.Expect(second.Status.Attempt.JobName).NotTo(Equal(running.Status.Attempt.JobName))
	g.Expect(second.Status.CurrentTag).To(Equal("v1.1.0"))
	firstJobOut, err := runKubectl(ctx, kubectlGet, "job", running.Status.Attempt.JobName, "-n", ns,
		"-o", "jsonpath={.status.succeeded}")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(firstJobOut).To(Equal("1"), "original v1.0.0 Job must have completed successfully")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets", "gadgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
		"0002_create_gadgets": "v1.1.0",
	})
	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jobs).To(HaveLen(2), "desired change during Running must serialize into exactly two Jobs")
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

// TestRecoveryMidSetFailurePreservesPrefix verifies that when a later revision
// in a multi-revision release fails, earlier committed revisions stay applied
// and later revisions never start.
func TestRecoveryMidSetFailurePreservesPrefix(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "midset")
	const releaseName = "midset"
	defer func() {
		if t.Failed() {
			t.Logf("mid-set diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	badRevision := fixtureRevision{
		Name:       "0002_bad_gadgets",
		VersionDir: "v1.1.0",
		UpSQL:      "CREATE TABLE gadgets (id int);\nSELECT 1/0;\n",
		DownSQL:    "DROP TABLE gadgets;\n",
	}
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(applyMigraineRelease(ctx, NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.0.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-v1", MigraineImage: cliImage,
	}))).To(Succeed())
	first := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "")

	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, badRevision, postIndexRevision})).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())
	failed, logs := waitForReleaseFailure(ctx, g, ns, releaseName, string(first.Status.Attempt.JobUID))
	assertLastSuccessPreserved(g, failed, first)
	g.Expect(logs).To(ContainSubstring("0002_bad_gadgets"))
	assertTableMissing(ctx, g, ns, "gadgets")
	assertTableMissing(ctx, g, ns, "sprockets")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})
	// Transactional failure rolled back atomically: no repair marker is needed.
	assertRepairListEmpty(ctx, g, ns, cliImage, dsnSecret)
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

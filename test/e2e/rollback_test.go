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

	. "github.com/onsi/gomega"
)

func TestRollbackFromHistoryAndRepeatedDeploy(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "rollback")
	const releaseName = "history"
	defer func() {
		if t.Failed() {
			t.Logf("rollback history diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	t.Log("deploying v1.0.0 then v1.1.0 with catalogue archiving enabled")
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-1", "v1.0.0")).To(Succeed())
	release := newWorkflowRelease(ns, releaseName, "catalogue-v1", dsnSecret, cliImage, nil)
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	v1Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "deploy-1")

	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-2", "v1.1.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())
	v2Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, v1Rel.Status.Attempt.JobName, "deploy-2")
	assertTableExists(ctx, g, ns, "gadgets")

	t.Log("rolling back to v1.0.0 must resolve DOWN from the archived history")
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-3", "v1.0.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-v1"}}}}`)).To(Succeed())
	rollback1 := waitForFreshReleaseApplied(ctx, g, ns, releaseName, v2Rel.Status.Attempt.JobName, "deploy-3")
	assertReleaseJobIdentity(ctx, g, rollback1)
	logs1, err := jobContainerLogs(ctx, ns, rollback1.Status.Attempt.JobName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRollbackSource(logs1, "0002_create_gadgets", "history")).To(Succeed())
	g.Expect(logs1).NotTo(ContainSubstring("name=0002_create_gadgets source=snapshot"))

	assertTableExists(ctx, g, ns, "widgets")
	assertTableMissing(ctx, g, ns, "gadgets")
	revisions, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRevisionSet(revisions, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})).To(Succeed())
	g.Expect(revisions).To(HaveLen(2), "rolled-back revision must remain as a soft-deleted row")
	g.Expect(revisions[1].Name).To(Equal("0002_create_gadgets"))
	g.Expect(revisions[1].DeletedAt).NotTo(BeNil())

	t.Log("rolling forward to v1.1.0 again")
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-4", "v1.1.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())
	forward2 := waitForFreshReleaseApplied(ctx, g, ns, releaseName, rollback1.Status.Attempt.JobName, "deploy-4")
	assertTableExists(ctx, g, ns, "gadgets")

	t.Log("repeating the same v1.0.0 rollback with a new deployID must create a distinct Job")
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-5", "v1.0.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-v1"}}}}`)).To(Succeed())
	rollback2 := waitForFreshReleaseApplied(ctx, g, ns, releaseName, forward2.Status.Attempt.JobName, "deploy-5")
	assertReleaseJobIdentity(ctx, g, rollback2)
	g.Expect(rollback2.Status.Attempt.JobName).NotTo(Equal(rollback1.Status.Attempt.JobName),
		"repeated rollback must not adopt the first rollback's completed Job")
	g.Expect(rollback2.Status.Attempt.JobUID).NotTo(Equal(rollback1.Status.Attempt.JobUID))
	g.Expect(rollback2.Status.Attempt.Tag).To(Equal(rollback1.Status.Attempt.Tag))
	g.Expect(rollback2.Status.Attempt.MigrationTag).To(Equal(rollback1.Status.Attempt.MigrationTag))
	g.Expect(rollback2.Status.Attempt.MigrationsHash).To(Equal(rollback1.Status.Attempt.MigrationsHash),
		"control check: only the deployID changed between the two rollbacks")

	logs2, err := jobContainerLogs(ctx, ns, rollback2.Status.Attempt.JobName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRollbackSource(logs2, "0002_create_gadgets", "history")).To(Succeed())
	assertTableMissing(ctx, g, ns, "gadgets")
	revisions, err = QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRevisionSet(revisions, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})).To(Succeed())

	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(len(jobs)).To(BeNumerically(">=", 5),
		"two forward and three rollback deploys must each have their own Job")
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

func TestRollbackFromSnapshot(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "snapshot")
	const releaseName = "snapshot"
	defer func() {
		if t.Failed() {
			t.Logf("rollback snapshot diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	t.Log("deploying v1.0.0 and v1.1.0 with historyLimit=0 (archiving disabled)")
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-1", "v1.0.0")).To(Succeed())
	release := newWorkflowRelease(ns, releaseName, "catalogue-v1", dsnSecret, cliImage, int32Ptr(0))
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	v1Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "deploy-1")

	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-2", "v1.1.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())
	v2Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, v1Rel.Status.Attempt.JobName, "deploy-2")
	assertTableExists(ctx, g, ns, "gadgets")

	t.Log("rolling back without an archive must resolve DOWN from the database snapshot")
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "deploy-3", "v1.0.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-v1"}}}}`)).To(Succeed())
	rolledBack := waitForFreshReleaseApplied(ctx, g, ns, releaseName, v2Rel.Status.Attempt.JobName, "deploy-3")
	assertReleaseJobIdentity(ctx, g, rolledBack)
	logs, err := jobContainerLogs(ctx, ns, rolledBack.Status.Attempt.JobName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRollbackSource(logs, "0002_create_gadgets", "snapshot")).To(Succeed())
	g.Expect(logs).NotTo(ContainSubstring("name=0002_create_gadgets source=history"))

	assertTableExists(ctx, g, ns, "widgets")
	assertTableMissing(ctx, g, ns, "gadgets")
	revisions, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRevisionSet(revisions, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})).To(Succeed())

	archives, err := runKubectl(ctx, kubectlGet, "configmaps", "-n", ns,
		"-l", "migraine.gorangers.dev/release="+releaseName+",migraine.gorangers.dev/source-snapshot!=true",
		"-o", "jsonpath={.items[*].metadata.name}")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(archives).To(BeEmpty(), "historyLimit=0 must not write catalogue archives")
	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

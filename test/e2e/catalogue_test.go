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
	"testing"

	. "github.com/onsi/gomega"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
)

func TestCatalogueRollbackRefusals(t *testing.T) {
	cliImage := setupWorkflowManager(t)

	t.Run("MixedSourceRollbackRefusedBeforeAnyChange", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "mixed-src")
		const releaseName = "mixed"
		defer func() {
			if t.Failed() {
				t.Logf("mixed-source diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		applyUpToV110(ctx, g, ns, releaseName, dsnSecret, cliImage, "mixed")
		// v1.2.0 applies 0003, but its reviewed archive omits 0002's .down.sql
		// even though the database still holds the snapshot from v1.1.0.
		archiveWithoutGadgetDown := gadgetRevision
		archiveWithoutGadgetDown.OmitDown = true
		g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v3", "v1.2.0",
			[]fixtureRevision{widgetRevision, archiveWithoutGadgetDown, sprocketRevision})).To(Succeed())
		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "mixed-3", "v1.2.0")).To(Succeed())
		prev := getAppliedJob(ctx, g, ns, releaseName)
		g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
			`{"spec":{"tag":"v1.2.0","source":{"configMapRef":{"name":"catalogue-v3"}}}}`)).To(Succeed())
		v3 := waitForFreshReleaseApplied(ctx, g, ns, releaseName, prev, "mixed-3")
		assertTableExists(ctx, g, ns, "sprockets")

		g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
			[]fixtureRevision{widgetRevision})).To(Succeed())
		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "mixed-4", "v1.0.0")).To(Succeed())
		g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
			`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-v1"}}}}`)).To(Succeed())
		logs, failed := waitForRollbackRefusal(ctx, g, ns, releaseName, v3.Status.Attempt.JobName)
		g.Expect(logs).To(ContainSubstring("the archived catalogue covers only part of this rollback"))
		g.Expect(logs).To(ContainSubstring("0002_create_gadgets"))
		assertLastSuccessPreserved(g, failed, v3)
		assertTableExists(ctx, g, ns, "widgets")
		assertTableExists(ctx, g, ns, "gadgets")
		assertTableExists(ctx, g, ns, "sprockets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets":   "v1.0.0",
			"0002_create_gadgets":   "v1.1.0",
			"0003_create_sprockets": "v1.2.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})

	t.Run("EmptyDownMigrationRefusedBeforeAnyChange", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "empty-down")
		const releaseName = "empty-down"
		defer func() {
			if t.Failed() {
				t.Logf("empty-down diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		emptyDownGadget := gadgetRevision
		emptyDownGadget.DownSQL = "-- TODO: write reversible down migration\n"
		g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
			[]fixtureRevision{widgetRevision})).To(Succeed())
		g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
			[]fixtureRevision{widgetRevision, emptyDownGadget})).To(Succeed())
		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "empty-1", "v1.0.0")).To(Succeed())
		release := newWorkflowRelease(ns, releaseName, "catalogue-v1", dsnSecret, cliImage, nil)
		g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
		v1Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "empty-1")

		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "empty-2", "v1.1.0")).To(Succeed())
		g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
			`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())
		v2Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, v1Rel.Status.Attempt.JobName, "empty-2")
		assertTableExists(ctx, g, ns, "gadgets")

		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "empty-3", "v1.0.0")).To(Succeed())
		g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
			`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-v1"}}}}`)).To(Succeed())
		logs, failed := waitForRollbackRefusal(ctx, g, ns, releaseName, v2Rel.Status.Attempt.JobName)
		g.Expect(logs).To(ContainSubstring("no rollback available"))
		g.Expect(logs).To(ContainSubstring("contains no statements"))
		assertLastSuccessPreserved(g, failed, v2Rel)
		assertTableExists(ctx, g, ns, "gadgets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets": "v1.0.0",
			"0002_create_gadgets": "v1.1.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})

	t.Run("UnknownRollbackTagRefusedBeforeAnyChange", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "missing-tag")
		const releaseName = "missing-tag"
		defer func() {
			if t.Failed() {
				t.Logf("missing-tag diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		v2Rel := applyUpToV110(ctx, g, ns, releaseName, dsnSecret, cliImage, "tag")
		// A branch catalogue from v1.0.0 + 0003 omits the applied 0002 and asks
		// to roll back to a tag the database has never seen.
		g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-branch", "v9.9.9",
			[]fixtureRevision{widgetRevision, sprocketRevision})).To(Succeed())
		prev := getAppliedJob(ctx, g, ns, releaseName)
		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "tag-3", "v9.9.9")).To(Succeed())
		g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
			`{"spec":{"tag":"v9.9.9","source":{"configMapRef":{"name":"catalogue-branch"}}}}`)).To(Succeed())
		logs, failed := waitForRollbackRefusal(ctx, g, ns, releaseName, prev)
		g.Expect(logs).To(ContainSubstring("was never applied to this database"))
		g.Expect(logs).To(ContainSubstring("v9.9.9"))
		assertLastSuccessPreserved(g, failed, v2Rel)
		assertTableExists(ctx, g, ns, "widgets")
		assertTableExists(ctx, g, ns, "gadgets")
		assertTableMissing(ctx, g, ns, "sprockets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets": "v1.0.0",
			"0002_create_gadgets": "v1.1.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})

	t.Run("NewerCatalogueAgainstRollbackTagRefusedBeforeAnyChange", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "cat-mismatch")
		const releaseName = "cat-mismatch"
		defer func() {
			if t.Failed() {
				t.Logf("catalogue-mismatch diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		v2Rel := applyUpToV110(ctx, g, ns, releaseName, dsnSecret, cliImage, "cat")
		// The artifact claims version v1.0.0 in changelog.yml (the known earlier
		// tag), but its directory carries an unapplied 0003 migration.
		g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-newer", "v1.0.0",
			[]fixtureRevision{widgetRevision, gadgetRevision, sprocketRevision})).To(Succeed())
		prev := getAppliedJob(ctx, g, ns, releaseName)
		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "cat-3", "v1.0.0")).To(Succeed())
		g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
			`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-newer"}}}}`)).To(Succeed())
		logs, failed := waitForRollbackRefusal(ctx, g, ns, releaseName, prev)
		g.Expect(logs).To(ContainSubstring("the migration directory and the target tag describe different releases"))
		g.Expect(logs).To(ContainSubstring("0003_create_sprockets"))
		assertLastSuccessPreserved(g, failed, v2Rel)
		assertTableExists(ctx, g, ns, "widgets")
		assertTableExists(ctx, g, ns, "gadgets")
		assertTableMissing(ctx, g, ns, "sprockets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets": "v1.0.0",
			"0002_create_gadgets": "v1.1.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})
}

func applyUpToV110(
	ctx context.Context, g Gomega, ns, releaseName, dsnSecret, cliImage, deployPrefix string,
) *v1.MigraineRelease {
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, deployPrefix+"-1", "v1.0.0")).To(Succeed())
	release := newWorkflowRelease(ns, releaseName, "catalogue-v1", dsnSecret, cliImage, nil)
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	v1Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", deployPrefix+"-1")

	g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, deployPrefix+"-2", "v1.1.0")).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())
	v2Rel := waitForFreshReleaseApplied(ctx, g, ns, releaseName, v1Rel.Status.Attempt.JobName, deployPrefix+"-2")
	g.Expect(v2Rel.Status.Phase).To(Equal(v1.PhaseApplied))
	return v2Rel
}

func getAppliedJob(ctx context.Context, g Gomega, ns, releaseName string) string {
	rel, err := getWorkflowRelease(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rel.Status.Attempt).NotTo(BeNil())
	return rel.Status.Attempt.JobName
}

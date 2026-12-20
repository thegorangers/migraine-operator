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

var (
	widgetRevision = fixtureRevision{
		Name:       "0001_create_widgets",
		VersionDir: "v1.0.0",
		UpSQL:      "CREATE TABLE widgets (id bigserial PRIMARY KEY, name text NOT NULL);\n",
		DownSQL:    "DROP TABLE widgets;\n",
	}
	gadgetRevision = fixtureRevision{
		Name:       "0002_create_gadgets",
		VersionDir: "v1.1.0",
		UpSQL:      "CREATE TABLE gadgets (id bigserial PRIMARY KEY, label text NOT NULL);\n",
		DownSQL:    "DROP TABLE gadgets;\n",
	}
	sprocketRevision = fixtureRevision{
		Name:       "0003_create_sprockets",
		VersionDir: "v1.2.0",
		UpSQL:      "CREATE TABLE sprockets (id bigserial PRIMARY KEY, sku text NOT NULL);\n",
		DownSQL:    "DROP TABLE sprockets;\n",
	}
)

func TestApplyFreshNoOpAndSequentialReleases(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "apply")
	const releaseName = "sequential"
	defer func() {
		if t.Failed() {
			t.Logf("apply workflow diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	t.Log("applying the first release v1.0.0 from a fresh database")
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(Succeed())
	release := NewMigraineRelease(Fixture{
		Namespace:     ns,
		Name:          releaseName,
		Tag:           "v1.0.0",
		DSNSecretName: dsnSecret,
		ConfigMapName: "catalogue-v1",
		MigraineImage: cliImage,
	})
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())

	first := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "")
	assertReleaseJobIdentity(ctx, g, first)
	g.Expect(first.Status.CurrentTag).To(Equal("v1.0.0"))
	g.Expect(first.Status.CurrentMigrationTag).To(BeEmpty(),
		"migrationTagFrom unset: the CLI resolves the deploy tag from changelog.yml")
	assertTableExists(ctx, g, ns, "widgets")
	revisions, err := QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRevisionSet(revisions, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})).To(Succeed())

	t.Log("reconciling unchanged desired inputs must remain a no-op without a new Job")
	_, err = runKubectl(ctx, "annotate", releaseKindMigraine, releaseName, "-n", ns,
		"e2e.gorangers.dev/noop-check=1", "--overwrite")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
	time.Sleep(8 * time.Second)
	afterNoop, err := getWorkflowRelease(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(afterNoop.Status.Phase).To(Equal(v1.PhaseApplied))
	g.Expect(afterNoop.Status.Attempt.JobName).To(Equal(first.Status.Attempt.JobName))
	g.Expect(afterNoop.Status.Attempt.JobUID).To(Equal(first.Status.Attempt.JobUID))
	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jobs).To(HaveLen(1), "no-op reconcile must not create a second Job")

	t.Log("verifying the no-op reconcile left the PostgreSQL schema and active revisions untouched")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})

	t.Log("deploying the second sequential release v1.1.0")
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, releaseName,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(Succeed())

	second := waitForFreshReleaseApplied(ctx, g, ns, releaseName, first.Status.Attempt.JobName, "")
	assertReleaseJobIdentity(ctx, g, second)
	g.Expect(second.Status.CurrentTag).To(Equal("v1.1.0"))
	g.Expect(second.Status.CurrentMigrationTag).To(BeEmpty())
	g.Expect(second.Status.Attempt.JobName).NotTo(Equal(first.Status.Attempt.JobName))
	assertTableExists(ctx, g, ns, "gadgets")
	revisions, err = QueryRevisionState(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assertRevisionSet(revisions, map[string]string{
		"0001_create_widgets": "v1.0.0",
		"0002_create_gadgets": "v1.1.0",
	})).To(Succeed())
	jobs, err = listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jobs).To(HaveLen(2), "each sequential release must run in its own Job")

	assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
}

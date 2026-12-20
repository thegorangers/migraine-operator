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
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	. "github.com/onsi/gomega"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
)

// TestFinalizerProtectsRunningMigrationAndForceDelete verifies that normal and
// mistyped force-delete requests hold the finalizer until the active Job
// finishes, while literal force-delete=true releases the finalizer mid-flight.
func TestFinalizerProtectsRunningMigrationAndForceDelete(t *testing.T) {
	g := NewWithT(t)
	ctx, ns, dsnSecret, cliImage := setupWorkflowEnvironment(t, "finalizer")
	const releaseName = "guarded"
	defer func() {
		if t.Failed() {
			t.Logf("finalizer diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
		}
	}()

	t.Log("normal deletion during a running migration waits for the Job to commit")
	slowRev := slowWidgetRevision
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-slow", "v1.0.0",
		[]fixtureRevision{slowRev})).To(Succeed())
	g.Expect(applyMigraineRelease(ctx, NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.0.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-slow", MigraineImage: cliImage,
	}))).To(Succeed())
	running := waitForReleaseRunningWithJob(ctx, g, ns, releaseName)

	_, err := runKubectl(ctx, "delete", releaseKindMigraine, releaseName, "-n", ns, "--wait=false")
	g.Expect(err).NotTo(HaveOccurred())
	assertDeletionHeld(ctx, g, ns, releaseName, running.Status.Attempt.JobName)

	// Once the Job finishes, the operator releases the finalizer and the
	// garbage collector removes the release — after the migration committed.
	waitForReleaseGone(ctx, g, ns, releaseName, 90*time.Second)
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{
		"0001_create_widgets": "v1.0.0",
	})

	t.Log("non-literal force-delete annotation must not release the finalizer")
	junkRev := slowRev
	junkRev.Name = "0002_create_gadgets"
	junkRev.VersionDir = "v1.1.0"
	junkRev.UpSQL = "CREATE TABLE gadgets (id bigserial PRIMARY KEY);\nSELECT pg_sleep(45);\n"
	junkRev.DownSQL = "DROP TABLE gadgets;\n"
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-junk", "v1.1.0",
		[]fixtureRevision{widgetRevision, junkRev})).To(Succeed())
	g.Expect(applyMigraineRelease(ctx, NewMigraineRelease(Fixture{
		Namespace: ns, Name: releaseName, Tag: "v1.1.0",
		DSNSecretName: dsnSecret, ConfigMapName: "catalogue-junk", MigraineImage: cliImage,
	}))).To(Succeed())
	junkRunning := waitForFreshReleaseRunning(ctx, g, ns, releaseName, "0001_create_widgets")
	_, err = runKubectl(ctx, "annotate", releaseKindMigraine, releaseName, "-n", ns,
		forceDeleteAnnotation+"=yes", "--overwrite")
	g.Expect(err).NotTo(HaveOccurred())
	_, err = runKubectl(ctx, "delete", releaseKindMigraine, releaseName, "-n", ns, "--wait=false")
	g.Expect(err).NotTo(HaveOccurred())
	assertDeletionHeld(ctx, g, ns, releaseName, junkRunning.Status.Attempt.JobName)

	// Literal force-delete=true releases the finalizer immediately and kills
	// the in-flight migration mid-apply (the documented operator hazard).
	_, err = runKubectl(ctx, "annotate", releaseKindMigraine, releaseName, "-n", ns,
		forceDeleteAnnotation+"=true", "--overwrite")
	g.Expect(err).NotTo(HaveOccurred())
	_, err = runKubectl(ctx, "delete", releaseKindMigraine, releaseName, "-n", ns,
		"--ignore-not-found=true", "--wait=true", "--timeout=30s")
	g.Expect(err).NotTo(HaveOccurred())
	waitForReleaseGone(ctx, g, ns, releaseName, 30*time.Second)
	jobs, err := listReleaseJobs(ctx, ns, releaseName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jobs).To(BeEmpty(), "forced delete must cascade-delete the migration Job")

	// PostgreSQL must not show a committed revision for the killed migration;
	// terminate any orphaned backend still running pg_sleep so teardown is fast.
	out, err := queryPostgres(ctx, ns,
		"SELECT count(*) FROM migraine_revisions WHERE name = '0002_create_gadgets' AND deleted_at IS NULL;")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(strings.TrimSpace(out)).To(Equal("0"))
	_, err = queryPostgres(ctx, ns,
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND query LIKE '%pg_sleep%';")
	g.Expect(err).NotTo(HaveOccurred())
	pw := extractPasswordFromSecret(ctx, g, ns, dsnSecret)
	opLogs, err := runKubectl(ctx, kubectlLogs, "-n", namespace,
		"-l", "control-plane=controller-manager", "-c", "manager", "--tail=500")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(opLogs).NotTo(ContainSubstring(pw))
	evOut, err := runKubectl(ctx, kubectlGet, "events", "-n", ns, "-o", "yaml")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(evOut).NotTo(ContainSubstring(pw))
}

const forceDeleteAnnotation = "migraine.gorangers.dev/force-delete"

func assertDeletionHeld(ctx context.Context, g Gomega, ns, name, wantJob string) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		rel, err := getWorkflowRelease(ctx, ns, name)
		if err == nil && !rel.DeletionTimestamp.IsZero() {
			var readyReason string
			for _, cond := range rel.Status.Conditions {
				if cond.Type == v1.ConditionReady {
					readyReason = cond.Reason
				}
			}
			if readyReason == v1.ReasonDeletionPending {
				g.Expect(rel.Finalizers).To(ContainElement(migrationFinalizer))
				jobOut, jobErr := runKubectl(ctx, kubectlGet, "job", wantJob, "-n", ns,
					"-o", "jsonpath={.metadata.name}")
				g.Expect(jobErr).NotTo(HaveOccurred())
				g.Expect(jobOut).To(Equal(wantJob), "active Job must survive while deletion is held")
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	g.Expect(fmt.Errorf("release %s did not enter DeletionPending hold", name)).NotTo(gomega.HaveOccurred())
}

func waitForReleaseGone(ctx context.Context, g Gomega, ns, name string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, err := runKubectl(ctx, kubectlGet, releaseKindMigraine, name, "-n", ns, "-o", "name")
		if err != nil && strings.Contains(err.Error(), "NotFound") {
			return
		}
		time.Sleep(1 * time.Second)
	}
	g.Expect(fmt.Errorf("release %s was not deleted within %s", name, timeout)).NotTo(gomega.HaveOccurred())
}

func waitForFreshReleaseRunning(
	ctx context.Context, g Gomega, ns, name, appliedRevision string,
) *v1.MigraineRelease {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		rel, err := getWorkflowRelease(ctx, ns, name)
		if err == nil && rel.Status.Phase == v1.PhaseRunning &&
			rel.Status.Attempt != nil && rel.Status.Attempt.Tag == "v1.1.0" {
			return rel
		}
		time.Sleep(500 * time.Millisecond)
	}
	g.Expect(fmt.Errorf("release %s did not start v1.1.0 after %s", name, appliedRevision)).NotTo(gomega.HaveOccurred())
	return nil
}

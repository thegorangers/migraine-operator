//go:build e2e && published

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"os"
	"testing"
	"time"

	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
)

// TestPublishedPair exercises an already installed bundle. Never call the
// source-build setup helpers here, even if the published CLI cannot be pulled.
func TestPublishedPair(t *testing.T) {
	g := gomega.NewWithT(t)
	requireKindContext(g)
	image := os.Getenv("MIGRAINE_IMG")
	g.Expect(image).To(gomega.MatchRegexp(`^ghcr\.io/thegorangers/migraine@sha256:[0-9a-f]{64}$`))
	ctx, ns, secret := setupWorkflowDatabase(t, "published")
	const name = "published"
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v1", "v1.0.0",
		[]fixtureRevision{widgetRevision})).To(gomega.Succeed())
	g.Expect(createCatalogueConfigMap(ctx, ns, "catalogue-v2", "v1.1.0",
		[]fixtureRevision{widgetRevision, gadgetRevision})).To(gomega.Succeed())
	g.Expect(setDeployIDConfigMap(ctx, ns, name, "first", "v1.0.0")).To(gomega.Succeed())
	release := newWorkflowRelease(ns, name, "catalogue-v1", secret, image, nil)
	g.Expect(applyMigraineRelease(ctx, release)).To(gomega.Succeed())
	check := func(prev, deploy, tag string) *v1.MigraineRelease {
		r := waitForFreshReleaseApplied(ctx, g, ns, name, prev, deploy)
		assertReleaseJobIdentity(ctx, g, r)
		ready := meta.FindStatusCondition(r.Status.Conditions, v1.ConditionReady)
		g.Expect(ready).NotTo(gomega.BeNil())
		g.Expect(ready.Status).To(gomega.Equal(metav1.ConditionTrue))
		g.Expect(ready.ObservedGeneration).To(gomega.Equal(r.Generation))
		g.Expect(r.Status.CurrentTag).To(gomega.Equal(tag))
		actual, err := runKubectl(ctx, "get", "job", r.Status.JobName, "-n", ns,
			"-o", `jsonpath={.spec.template.spec.containers[?(@.name=="migraine")].image}`)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(actual).To(gomega.Equal(image))
		t.Logf("deploy=%s tag=%s job=%s uid=%s", deploy, tag, r.Status.JobName, r.Status.Attempt.JobUID)
		return r
	}
	first := check("", "first", "v1.0.0")
	assertTableExists(ctx, g, ns, "widgets")
	_, err := runKubectl(ctx, "annotate", releaseKindMigraine, name, "-n", ns, "e2e.gorangers.dev/noop=1")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Consistently(func() (int, error) {
		jobs, err := listReleaseJobs(ctx, ns, name)
		if err != nil || len(jobs) != 1 || jobs[0].UID != first.Status.Attempt.JobUID {
			return 0, err
		}
		return 1, nil
	}, 10*time.Second, time.Second).Should(gomega.Equal(1))
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{"0001_create_widgets": "v1.0.0"})
	g.Expect(setDeployIDConfigMap(ctx, ns, name, "second", "v1.1.0")).To(gomega.Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, name,
		`{"spec":{"tag":"v1.1.0","source":{"configMapRef":{"name":"catalogue-v2"}}}}`)).To(gomega.Succeed())
	second := check(first.Status.JobName, "second", "v1.1.0")
	assertTableExists(ctx, g, ns, "gadgets")
	g.Expect(setDeployIDConfigMap(ctx, ns, name, "rollback", "v1.0.0")).To(gomega.Succeed())
	g.Expect(patchWorkflowRelease(ctx, ns, name,
		`{"spec":{"tag":"v1.0.0","source":{"configMapRef":{"name":"catalogue-v1"}}}}`)).To(gomega.Succeed())
	back := check(second.Status.JobName, "rollback", "v1.0.0")
	g.Expect(back.Status.Attempt.JobUID).NotTo(gomega.Equal(first.Status.Attempt.JobUID))
	assertTableMissing(ctx, g, ns, "gadgets")
	assertAppliedPostgresState(ctx, g, ns, []string{"widgets"}, map[string]string{"0001_create_widgets": "v1.0.0"})
	assertRepairListEmpty(ctx, g, ns, image, secret)
}

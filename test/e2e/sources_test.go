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
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/test/utils"
)

func TestSourcesImageAndConfigMap(t *testing.T) {
	cliImage := setupWorkflowManager(t)

	t.Run("ImageSourceAppliesRealRevision", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "src-image")
		const releaseName = "src-image"
		defer func() {
			if t.Failed() {
				t.Logf("image-source diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		t.Log("building a local application image carrying /migrations")
		appImage := "migraine-e2e-app:v1.0.0"
		buildAppSourceImage(t, appImage, []fixtureRevision{widgetRevision})
		g.Expect(utils.LoadImageToKindClusterWithName(appImage)).To(Succeed())

		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "img-1", "v1.0.0")).To(Succeed())
		release := NewMigraineRelease(Fixture{
			Namespace:     ns,
			Name:          releaseName,
			Tag:           "v1.0.0",
			DeployID:      "img-1",
			DSNSecretName: dsnSecret,
			SourceImage:   "migraine-e2e-app",
			MigraineImage: cliImage,
		})
		release.Spec.MigrationTagFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef{
			Name: releaseName + "-deploy-id", Key: migrationTagConfigMapKey,
		}}
		g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
		applied := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "img-1")
		assertReleaseJobIdentity(ctx, g, applied)
		assertPodInitContainer(ctx, g, ns, applied.Status.Attempt.JobName, "copy-migrations")
		assertTableExists(ctx, g, ns, "widgets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets": "v1.0.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})

	t.Run("ImageSourceIdentityChangeSameTagRunsNewJob", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "src-id")
		const releaseName = "src-id"
		defer func() {
			if t.Failed() {
				t.Logf("image-source identity diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		extraRevision := fixtureRevision{
			Name:       "0002_create_gadgets_same_tag",
			VersionDir: "v1.0.0",
			UpSQL:      "CREATE TABLE gadgets (id bigserial PRIMARY KEY, label text NOT NULL);\n",
			DownSQL:    "DROP TABLE gadgets;\n",
		}
		appA := "migraine-e2e-app-id-a"
		appB := "migraine-e2e-app-id-b"
		buildAppSourceImageAt(t, appA+":v1.0.0", "/migrations", []fixtureRevision{widgetRevision})
		buildAppSourceImageAt(t, appB+":v1.0.0", "/alt-migrations", []fixtureRevision{widgetRevision, extraRevision})
		g.Expect(utils.LoadImageToKindClusterWithName(appA + ":v1.0.0")).To(Succeed())
		g.Expect(utils.LoadImageToKindClusterWithName(appB + ":v1.0.0")).To(Succeed())

		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "img-id-1", "v1.0.0")).To(Succeed())
		release := NewMigraineRelease(Fixture{
			Namespace:     ns,
			Name:          releaseName,
			Tag:           "v1.0.0",
			DeployID:      "img-id-1",
			DSNSecretName: dsnSecret,
			SourceImage:   appA,
			MigraineImage: cliImage,
		})
		release.Spec.MigrationTagFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef{
			Name: releaseName + "-deploy-id", Key: migrationTagConfigMapKey,
		}}
		g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
		applied := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "img-id-1")
		assertReleaseJobIdentity(ctx, g, applied)
		firstJob := applied.Status.Attempt.JobName
		assertTableExists(ctx, g, ns, "widgets")

		// Change only the source image repository (same deploy tag, same deployID).
		live, err := getWorkflowRelease(ctx, ns, releaseName)
		g.Expect(err).NotTo(HaveOccurred())
		live.Spec.Source.Image = appB
		live.Spec.Source.Path = "/alt-migrations"
		g.Expect(applyMigraineRelease(ctx, live)).To(Succeed())
		reapplied := waitForFreshReleaseApplied(ctx, g, ns, releaseName, firstJob, "img-id-1")
		assertReleaseJobIdentity(ctx, g, reapplied)
		g.Expect(reapplied.Status.Attempt.SourceIdentity).NotTo(Equal(applied.Status.Attempt.SourceIdentity))
		assertTableExists(ctx, g, ns, "gadgets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets":          "v1.0.0",
			"0002_create_gadgets_same_tag": "v1.0.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})

	t.Run("ConfigMapSourceAppliesRealRevisionFromImmutableSnapshot", func(t *testing.T) {
		g := NewWithT(t)
		ctx, ns, dsnSecret := setupWorkflowDatabase(t, "src-cm")
		const releaseName = "src-cm"
		defer func() {
			if t.Failed() {
				t.Logf("configmap-source diagnostics:\n%s", reportHarnessFailure(ctx, ns, releaseName))
			}
		}()

		g.Expect(createCatalogueConfigMap(ctx, ns, "app-migrations", "v1.0.0",
			[]fixtureRevision{widgetRevision})).To(Succeed())
		g.Expect(setDeployIDConfigMap(ctx, ns, releaseName, "cm-1", "v1.0.0")).To(Succeed())
		release := newWorkflowRelease(ns, releaseName, "app-migrations", dsnSecret, cliImage, nil)
		g.Expect(applyMigraineRelease(ctx, release)).To(Succeed())
		applied := waitForFreshReleaseApplied(ctx, g, ns, releaseName, "", "cm-1")
		assertReleaseJobIdentity(ctx, g, applied)
		assertPodInitContainer(ctx, g, ns, applied.Status.Attempt.JobName, "untar-migrations")

		snapshotName := applied.Status.Attempt.JobName + "-source"
		snapshotPath := `jsonpath={.immutable}|{.metadata.labels.migraine\.gorangers\.dev/source-snapshot}` +
			`|{.data.migrations\.tar\.b64}`
		out, err := runKubectl(ctx, kubectlGet, "configmap", snapshotName, "-n", ns, "-o", snapshotPath)
		g.Expect(err).NotTo(HaveOccurred())
		wantArchive, err := buildCatalogueArchive("v1.0.0", []fixtureRevision{widgetRevision})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("true|true|"+wantArchive),
			"the Job must mount an immutable per-attempt snapshot of the validated catalogue")

		assertTableExists(ctx, g, ns, "widgets")
		revisions, err := QueryRevisionState(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(assertRevisionSet(revisions, map[string]string{
			"0001_create_widgets": "v1.0.0",
		})).To(Succeed())
		assertNoDSNLeak(ctx, g, ns, releaseName, dsnSecret)
	})
}

func buildAppSourceImage(t *testing.T, imageTag string, revisions []fixtureRevision) {
	t.Helper()
	buildAppSourceImageAt(t, imageTag, "/migrations", revisions)
}

func buildAppSourceImageAt(t *testing.T, imageTag, destDir string, revisions []fixtureRevision) {
	t.Helper()
	g := NewWithT(t)
	archive, err := buildCatalogueArchive("v1.0.0", revisions)
	g.Expect(err).NotTo(HaveOccurred())
	raw, err := base64.StdEncoding.DecodeString(archive)
	g.Expect(err).NotTo(HaveOccurred())
	files := untarAll(t, raw)

	buildDir := t.TempDir()
	for rel, body := range files {
		dst := filepath.Join(buildDir, "migrations", filepath.FromSlash(rel))
		g.Expect(os.MkdirAll(filepath.Dir(dst), 0o755)).To(Succeed())
		g.Expect(os.WriteFile(dst, []byte(body), 0o644)).To(Succeed())
	}
	dockerfile := fmt.Sprintf("FROM alpine:3.21\nCOPY migrations %s\n", destDir)
	g.Expect(os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte(dockerfile), 0o644)).To(Succeed())
	_, err = runCommand(exec.Command("docker", "build", "-q", "-t", imageTag, buildDir))
	g.Expect(err).NotTo(HaveOccurred())
}

func assertPodInitContainer(ctx context.Context, g Gomega, ns, jobName, wantInit string) {
	var podName string
	for _, label := range []string{jobNameLabel, legacyJobNameLabel} {
		out, err := runKubectl(ctx, kubectlGet, "pods", "-n", ns,
			"-l", label+"="+jobName, "-o", "jsonpath={.items[0].metadata.name}")
		if err == nil && out != "" {
			podName = out
			break
		}
	}
	g.Expect(podName).NotTo(BeEmpty())
	out, err := runKubectl(ctx, kubectlGet, "pod", podName, "-n", ns,
		"-o", "jsonpath={.spec.initContainers[0].name}|{.status.initContainerStatuses[0].state.terminated.exitCode}")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(out).To(Equal(wantInit + "|0"))
}

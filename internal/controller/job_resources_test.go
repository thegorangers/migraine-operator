package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// A pod with no resource requests lands in QoS class BestEffort — first in
// line for eviction under node pressure. Evicting a migration mid-apply is
// exactly the harm this operator exists to avoid, so every container it
// creates must request something.
func TestBuildMigrationJob_AllContainersRequestResources(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source.ConfigMapRef = &migrav1alpha1.ConfigMapRef{Name: "svc-migrations"}
	release.Spec.Source.Image = ""

	job := buildMigrationJob(release, "", "test-job", "historyhash")

	spec := job.Spec.Template.Spec
	require.NotEmpty(t, spec.InitContainers, "fixture must exercise the initContainer paths")

	all := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
	for _, c := range all {
		assert.False(t, c.Resources.Requests.Cpu().IsZero(),
			"container %q must request CPU or the pod is BestEffort", c.Name)
		assert.False(t, c.Resources.Requests.Memory().IsZero(),
			"container %q must request memory or the pod is BestEffort", c.Name)
	}
}

// Same requirement on the image source path, which builds a different
// initContainer.
func TestBuildMigrationJob_ImageSourceInitContainerRequestsResources(t *testing.T) {
	release := newTestRelease()

	job := buildMigrationJob(release, "", "test-job", "")

	spec := job.Spec.Template.Spec
	require.Len(t, spec.InitContainers, 1)
	assert.Equal(t, "copy-migrations", spec.InitContainers[0].Name)
	assert.False(t, spec.InitContainers[0].Resources.Requests.Memory().IsZero())
}

// A memory limit can only ever kill a migration partway through. Requests buy
// the scheduling protection we actually want, so the default carries requests
// and no limits — a deliberate asymmetry, pinned here so nobody "completes"
// it later without reading why.
func TestBuildMigrationJob_DefaultsSetNoLimitsOnMigrationContainer(t *testing.T) {
	release := newTestRelease()

	job := buildMigrationJob(release, "", "test-job", "")

	migraine := job.Spec.Template.Spec.Containers[0]
	require.Equal(t, "migraine", migraine.Name)
	assert.Empty(t, migraine.Resources.Limits,
		"an OOMKill mid-migration is the failure this default exists to avoid")
}

// Clusters with a ResourceQuota that mandates limits need a way to set them,
// and a migration with a known appetite deserves a real request.
func TestBuildMigrationJob_SpecResourcesOverrideDefaults(t *testing.T) {
	release := newTestRelease()
	release.Spec.JobResources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}

	job := buildMigrationJob(release, "", "test-job", "")

	migraine := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "250m", migraine.Resources.Requests.Cpu().String())
	assert.Equal(t, "512Mi", migraine.Resources.Requests.Memory().String())
	assert.Equal(t, "1Gi", migraine.Resources.Limits.Memory().String())
}

// jobResources configures the migration, not the plumbing. Init containers
// untar a file; they must keep their own small footprint so a large request
// meant for the migration is not multiplied across the pod's scheduling
// requirement (the scheduler takes the max of init and sum of main, so an
// oversized init request raises the bar for nothing).
func TestBuildMigrationJob_SpecResourcesDoNotLeakIntoInitContainers(t *testing.T) {
	release := newTestRelease()
	release.Spec.JobResources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
	}

	job := buildMigrationJob(release, "", "test-job", "")

	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	init := job.Spec.Template.Spec.InitContainers[0]
	want := defaultInitResources()
	assert.Equal(t, want.Requests.Memory().String(),
		init.Resources.Requests.Memory().String(),
		"init containers keep their own footprint")
}

// A partial override must not silently drop the rest of the default. Someone
// setting only a memory limit still needs CPU and memory requests, or they
// have quietly put the pod back in BestEffort.
func TestBuildMigrationJob_PartialResourcesKeepDefaultRequests(t *testing.T) {
	release := newTestRelease()
	release.Spec.JobResources = &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}

	job := buildMigrationJob(release, "", "test-job", "")

	migraine := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "1Gi", migraine.Resources.Limits.Memory().String())
	assert.False(t, migraine.Resources.Requests.Cpu().IsZero(),
		"an unspecified request must fall back to the default, not to nothing")
	assert.False(t, migraine.Resources.Requests.Memory().IsZero(),
		"an unspecified request must fall back to the default, not to nothing")
}

// The defaults are a promise about scheduling behaviour, so pin the numbers.
func TestDefaultMigrationResources_Values(t *testing.T) {
	def := defaultMigrationResources()

	assert.Equal(t, "100m", def.Requests.Cpu().String())
	assert.Equal(t, "128Mi", def.Requests.Memory().String())
	assert.Empty(t, def.Limits)
}

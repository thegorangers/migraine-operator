package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type failingConfigMapGetClient struct {
	client.Client
	err error
}

func (c failingConfigMapGetClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == "ci-deploy" {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestResolveDeployID_FailsClosedOnMissingOrEmptyKey(t *testing.T) {
	release := newTestRelease()
	cl := fake.NewClientBuilder().WithScheme(newScheme()).Build()

	// Optional: not configured at all is valid and returns no nonce.
	val, err := resolveDeployID(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Empty(t, val)

	release.Spec.DeployIDFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "ci-deploy", Key: "deployId"},
	}

	// Configured but the ConfigMap is absent -> error.
	_, err = resolveDeployID(context.Background(), cl, release)
	require.Error(t, err)

	// Configured but the key is absent -> error.
	cm := &corev1.ConfigMap{
		Name: "ci-deploy", Namespace: release.Namespace,
		Data: map[string]string{"other": "x"},
	}
	cl = fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cm).Build()
	_, err = resolveDeployID(context.Background(), cl, release)
	require.Error(t, err)

	// Configured but the key is empty -> error.
	cm.Data["deployId"] = ""
	cl = fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cm).Build()
	_, err = resolveDeployID(context.Background(), cl, release)
	require.Error(t, err)

	cm.Data["deployId"] = "pipe-7-job-3"
	cl = fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(cm).Build()
	val, err = resolveDeployID(context.Background(), cl, release)
	require.NoError(t, err)
	assert.Equal(t, "pipe-7-job-3", val)
}

func failedReleaseWithDeployID() (*migrav1.MigraineRelease, *batchv1.Job) {
	release := newTestRelease()
	release.Spec.DeployIDFrom = &migrav1.TagFrom{
		ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "ci-deploy", Key: "deployId"},
	}
	jobName := migrationJobName(release.Name, release.Spec.Tag, "", "", "pipe-1-job-1", release.Spec.MigraineImage, resolvedSourceIdentity(release.Spec.Source))
	failedJob := &batchv1.Job{
		Name:      jobName,
		Namespace: release.Namespace,
		UID:       types.UID("failed-job-uid"),
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: migrav1.GroupVersion.String(),
			Kind:       releaseKind,
			Name:       release.Name,
			UID:        release.UID,
			Controller: new(true),
		}},
	}
	release.Status = migrav1.MigraineReleaseStatus{
		Phase:   migrav1.PhaseFailed,
		JobName: failedJob.Name,
		Attempt: &migrav1.MigrationAttemptStatus{
			Tag:           release.Spec.Tag,
			DeployID:      "pipe-1-job-1",
			MigraineImage: release.Spec.MigraineImage,
			JobName:       failedJob.Name,
			JobUID:        failedJob.UID,
		},
		Conditions: []metav1.Condition{{
			Type:   migrav1.ConditionReady,
			Status: metav1.ConditionFalse,
			Reason: migrav1.ReasonMigrationFailed,
		}},
	}
	return release, failedJob
}

func TestReconcile_FailedDeployIDConfigMapErrorOrEmptyKeyFailsClosed(t *testing.T) {
	transientErr := errors.New("apiserver timeout reading deployId")

	for _, tc := range []struct {
		name    string
		cm      *corev1.ConfigMap
		readErr error
	}{
		{name: "transient read error", readErr: transientErr},
		{name: "configmap missing"},
		{name: "key missing", cm: &corev1.ConfigMap{
			Name: "ci-deploy", Namespace: "production",
			Data: map[string]string{"other": "x"},
		}},
		{name: "key empty", cm: &corev1.ConfigMap{
			Name: "ci-deploy", Namespace: "production",
			Data: map[string]string{"deployId": ""},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, failedJob := failedReleaseWithDeployID()
			objs := []client.Object{release, failedJob}
			if tc.cm != nil {
				objs = append(objs, tc.cm)
			}
			r, cl := newReconciler(objs...)
			if tc.readErr != nil {
				r.Client = failingConfigMapGetClient{Client: cl, err: tc.readErr}
			}

			_, err := r.Reconcile(context.Background(), requestFor(release))
			require.Error(t, err, "a configured deployIdFrom that cannot be resolved must fail closed")

			var updated migrav1.MigraineRelease
			require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
			assert.Equal(t, migrav1.PhaseFailed, updated.Status.Phase)
			require.NotNil(t, updated.Status.Attempt, "failed attempt snapshot must be preserved")
			assert.Equal(t, "pipe-1-job-1", updated.Status.Attempt.DeployID)
			assert.Equal(t, failedJob.UID, updated.Status.Attempt.JobUID)
			cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
			require.NotNil(t, cond)
			assert.NotEqual(t, migrav1.ReasonMigrationFailed, cond.Reason)

			var jobs batchv1.JobList
			require.NoError(t, cl.List(context.Background(), &jobs))
			assert.Len(t, jobs.Items, 1, "must not create or retry a Job while deployIdFrom is unresolved")
		})
	}
}

func TestReconcile_RunningDeployIDResolutionFailureDoesNotRecreateDeletedJob(t *testing.T) {
	release, _ := failedReleaseWithDeployID()
	release.Status.Phase = migrav1.PhaseRunning
	release.Status.Conditions[0].Reason = migrav1.ReasonMigrationRunning
	release.Spec.Source = migrav1.SourceSpec{Image: "registry.example.com/my-service"}

	// The active Job is gone; deployIdFrom now resolves empty.
	emptyCM := &corev1.ConfigMap{
		Name: "ci-deploy", Namespace: release.Namespace,
		Data: map[string]string{"deployId": ""},
	}
	r, cl := newReconciler(release, emptyCM)

	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.Error(t, err)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobs))
	assert.Empty(t, jobs.Items, "must never re-create a Running Job from partial desired inputs")
}

func TestResolvedSourceIdentity(t *testing.T) {
	assert.Empty(t, resolvedSourceIdentity(migrav1.SourceSpec{
		ConfigMapRef: &migrav1.ConfigMapRef{Name: "catalogue"},
	}))
	assert.Equal(t, "image=registry.example.com/app:v1|path=/migrations", resolvedSourceIdentity(migrav1.SourceSpec{
		Image: "registry.example.com/app:v1",
	}))
	assert.Equal(t, "image=registry.example.com/app:v1|path=/migrations", resolvedSourceIdentity(migrav1.SourceSpec{
		Image: "registry.example.com/app:v1",
		Path:  "/migrations",
	}))
	assert.NotEqual(t,
		resolvedSourceIdentity(migrav1.SourceSpec{Image: "registry.example.com/app-a:v1"}),
		resolvedSourceIdentity(migrav1.SourceSpec{Image: "registry.example.com/app-b:v1"}),
	)
	assert.NotEqual(t,
		resolvedSourceIdentity(migrav1.SourceSpec{Image: "registry.example.com/app:v1", Path: "/a"}),
		resolvedSourceIdentity(migrav1.SourceSpec{Image: "registry.example.com/app:v1", Path: "/b"}),
	)
}

func TestMigrationJobName_SourceIdentityIsPartOfTheIdentity(t *testing.T) {
	base := migrationJobName("svc", "v1", "", "", "", "migraine:1.0", "image=app-a:v1|path=/migrations")
	changedRepo := migrationJobName("svc", "v1", "", "", "", "migraine:1.0", "image=app-b:v1|path=/migrations")
	changedPath := migrationJobName("svc", "v1", "", "", "", "migraine:1.0", "image=app-a:v1|path=/alt")
	assert.NotEqual(t, base, changedRepo)
	assert.NotEqual(t, base, changedPath)
}

func TestReconcile_DigestSource(t *testing.T) {
	release := newTestRelease()
	const repo = "registry.example.com:5000/team/catalogue@sha256:"
	release.Spec.Source.Image = repo + strings.Repeat("a", 64)
	release.Status.Phase = migrav1.PhaseApplied
	release.Status.CurrentTag = release.Spec.Tag // legacy status without an attempt
	r, cl := newReconciler(release)
	ctx := context.Background()
	req := requestFor(release)
	var previous string
	for _, char := range []string{"a", "b"} {
		var current migrav1.MigraineRelease
		require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
		current.Spec.Source.Image = repo + strings.Repeat(char, 64)
		require.NoError(t, cl.Update(ctx, &current))
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
		require.Equal(t, migrav1.PhaseRunning, current.Status.Phase)
		require.NotEqual(t, previous, current.Status.JobName)
		previous = current.Status.JobName
		require.NotNil(t, current.Status.Attempt)
		require.Equal(t, "image="+current.Spec.Source.Image+"|path=/migrations", current.Status.Attempt.SourceIdentity)
		var job batchv1.Job
		require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: release.Namespace, Name: previous}, &job))
		require.Equal(t, current.Spec.Source.Image, job.Spec.Template.Spec.InitContainers[0].Image)
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		require.NoError(t, cl.Status().Update(ctx, &job))
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
		require.Equal(t, migrav1.PhaseApplied, current.Status.Phase)
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
		require.Equal(t, migrav1.PhaseApplied, current.Status.Phase)
		require.Equal(t, previous, current.Status.JobName)
	}
}

func TestReconcile_DigestWhileRunning(t *testing.T) {
	const repo = "example.org/catalogue@sha256:"
	for _, state := range []string{"active", "complete", "missing", "changed"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			release := newTestRelease()
			release.Spec.Source.Image = repo + strings.Repeat("a", 64)
			r, cl := newReconciler(release)
			req := requestFor(release)
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			var current migrav1.MigraineRelease
			require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
			old := current.Status.Attempt.DeepCopy()
			require.NotNil(t, old)
			var job batchv1.Job
			require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: release.Namespace, Name: old.JobName}, &job))
			current.Spec.Source.Image = repo + "bad"
			current.Generation = 2 // Simulate the API server's spec update.
			if state == "changed" {
				current.Spec.Source.Image = repo + strings.Repeat("b", 64)
			}
			require.NoError(t, cl.Update(ctx, &current))
			if state == "missing" {
				require.NoError(t, cl.Delete(ctx, &job))
			}
			_, err = r.Reconcile(ctx, req)
			if state == "changed" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			var jobs batchv1.JobList
			require.NoError(t, cl.List(ctx, &jobs))
			if state == "missing" {
				require.Empty(t, jobs.Items)
				return
			}
			require.Len(t, jobs.Items, 1)
			require.Equal(t, old.JobName, jobs.Items[0].Name)
			if state == "active" {
				return
			}
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			require.NoError(t, cl.Status().Update(ctx, &job))
			_, err = r.Reconcile(ctx, req)
			if state == "changed" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
			require.Equal(t, old.Tag, current.Status.CurrentTag)
			require.Equal(t, old.SourceIdentity, current.Status.Attempt.SourceIdentity)
			ready := meta.FindStatusCondition(current.Status.Conditions, migrav1.ConditionReady)
			require.NotNil(t, ready)
			require.Equal(t, metav1.ConditionFalse, ready.Status)
			require.Equal(t, int64(2), ready.ObservedGeneration)
			if state == "complete" {
				require.Equal(t, migrav1.ReasonMigrationConfigError, ready.Reason)
				require.Equal(t, migrav1.PhaseFailed, current.Status.Phase)
				return
			}
			require.Equal(t, migrav1.PhasePending, current.Status.Phase)
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
			require.NotEqual(t, old.JobName, current.Status.JobName)
			require.Equal(t, resolvedSourceIdentity(current.Spec.Source), current.Status.Attempt.SourceIdentity)
		})
	}
}

func TestReconcile_DigestTagFrom(t *testing.T) {
	ctx := context.Background()
	release := newTestRelease()
	release.Spec.Source.Image = "example.org/catalogue@sha256:" + strings.Repeat("a", 64)
	release.Spec.Tag = ""
	release.Spec.TagFrom = &migrav1.TagFrom{ConfigMapKeyRef: migrav1.ConfigMapKeyRef{Name: "deploy", Key: "tag"}}
	cm := &corev1.ConfigMap{Name: "deploy", Namespace: release.Namespace, Data: map[string]string{"tag": "v1"}}
	r, cl := newReconciler(release, cm)
	req := requestFor(release)
	var previous string
	for _, tag := range []string{"v1", "v2"} {
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cm), cm))
		cm.Data["tag"] = tag
		require.NoError(t, cl.Update(ctx, cm))
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		var current migrav1.MigraineRelease
		require.NoError(t, cl.Get(ctx, req.NamespacedName, &current))
		require.NotNil(t, current.Status.Attempt)
		require.Equal(t, tag, current.Status.Attempt.Tag)
		require.NotEqual(t, previous, current.Status.JobName)
		previous = current.Status.JobName
		var job batchv1.Job
		require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: release.Namespace, Name: previous}, &job))
		require.Equal(t, release.Spec.Source.Image, job.Spec.Template.Spec.InitContainers[0].Image)
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		require.NoError(t, cl.Status().Update(ctx, &job))
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
}

func TestReconcile_InvalidDigestSource(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source.Image = "registry.example.com/catalogue@sha256:bad"
	r, cl := newReconciler(release)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.Error(t, err)
	var jobs batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobs))
	require.Empty(t, jobs.Items)
}

func TestReconcile_ImageSourceChangeWithSameTagCreatesNewJob(t *testing.T) {
	release := newTestRelease()
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	var first migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &first))
	firstJob := first.Status.JobName

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	jobs.Items[0].Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobComplete, Status: corev1.ConditionTrue,
	}}
	require.NoError(t, cl.Status().Update(ctx, &jobs.Items[0]))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &first))
	require.Equal(t, migrav1.PhaseApplied, first.Status.Phase)

	// Change only the source image repository (same tag, no deployId).
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &first))
	first.Spec.Source.Image = "registry.example.com/other-service"
	require.NoError(t, cl.Update(ctx, &first))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	var second migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &second))
	assert.Equal(t, migrav1.PhaseRunning, second.Status.Phase)
	assert.NotEqual(t, firstJob, second.Status.JobName, "changing source.image with the same tag must run a new Job")

	// Complete the second run, then change only source.path.
	require.NoError(t, cl.List(ctx, &jobs))
	for i := range jobs.Items {
		jobs.Items[i].Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: corev1.ConditionTrue,
		}}
		require.NoError(t, cl.Status().Update(ctx, &jobs.Items[i]))
	}
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &second))
	require.Equal(t, migrav1.PhaseApplied, second.Status.Phase)

	second.Spec.Source.Path = "/alt-migrations"
	require.NoError(t, cl.Update(ctx, &second))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	var third migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &third))
	assert.Equal(t, migrav1.PhaseRunning, third.Status.Phase)
	assert.NotEqual(t, second.Status.JobName, third.Status.JobName,
		"changing source.path with the same tag must run a new Job")
}

func TestReconcile_FailedImageSourceChangeCreatesNewJob(t *testing.T) {
	release := newTestRelease()
	r, cl := newReconciler(release)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	firstJob := updated.Status.JobName

	var jobs batchv1.JobList
	require.NoError(t, cl.List(ctx, &jobs))
	jobs.Items[0].Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
	}}
	require.NoError(t, cl.Status().Update(ctx, &jobs.Items[0]))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)

	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	updated.Spec.Source.Image = "registry.example.com/fixed-service"
	require.NoError(t, cl.Update(ctx, &updated))
	_, err = r.Reconcile(ctx, requestFor(release))
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.NotEqual(t, firstJob, updated.Status.JobName)
}

func expectedJobWithServerDefaults(t *testing.T, release *migrav1.MigraineRelease) *batchv1.Job {
	t.Helper()
	sourceID := resolvedSourceIdentity(release.Spec.Source)
	attempt := migrav1.MigrationAttemptStatus{
		Tag:            release.Spec.Tag,
		MigraineImage:  release.Spec.MigraineImage,
		SourceIdentity: sourceID,
	}
	name := migrationJobName(
		release.Name, release.Spec.Tag, "", "", "", release.Spec.MigraineImage, sourceID,
	)
	job := buildMigrationJob(release, "", name, "")
	job.Annotations = map[string]string{annotationRunFingerprint: migrationRunFingerprint(attempt)}
	// Simulate defaults injected by the Kubernetes API server on readback.
	job.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirst
	job.Spec.Template.Spec.SchedulerName = corev1.DefaultSchedulerName
	job.Spec.Template.Spec.TerminationGracePeriodSeconds = new(int64(30))
	for i := range job.Spec.Template.Spec.InitContainers {
		c := &job.Spec.Template.Spec.InitContainers[i]
		c.ImagePullPolicy = corev1.PullIfNotPresent
		c.TerminationMessagePath = "/dev/termination-log"
		c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}
	for i := range job.Spec.Template.Spec.Containers {
		c := &job.Spec.Template.Spec.Containers[i]
		c.ImagePullPolicy = corev1.PullIfNotPresent
		c.TerminationMessagePath = "/dev/termination-log"
		c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}
	return job
}

func TestReconcile_AdoptsExpectedJobWithAPIServerDefaults(t *testing.T) {
	release := newTestRelease()
	existing := expectedJobWithServerDefaults(t, release)
	existing.UID = types.UID("adopted-uid")
	release.Finalizers = []string{migrationFinalizer}

	r, cl := newReconciler(release, existing)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err, "API-server defaulted fields must not cause a false spec mismatch")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, existing.UID, updated.Status.ObservedJobUID)
}

func TestJobExecutionSpecMatchesConfigMapDefaultMode(t *testing.T) {
	want := expectedJobWithServerDefaults(t, newTestRelease())
	want.Spec.Template.Spec.Volumes = []corev1.Volume{{
		Name: "snapshot-volume",
		ConfigMap: &corev1.ConfigMapVolumeSource{
			Name: "snapshot",
		},
	}}
	got := want.DeepCopy()
	configMap := got.Spec.Template.Spec.Volumes[0].ConfigMap
	configMap.DefaultMode = new(corev1.ConfigMapVolumeSourceDefaultMode)
	match, reason := jobExecutionSpecMatches(got, want)
	assert.True(t, match, reason)

	configMap.DefaultMode = new(int32(0600))
	match, _ = jobExecutionSpecMatches(got, want)
	assert.False(t, match)

	configMap.DefaultMode = new(corev1.ConfigMapVolumeSourceDefaultMode)
	configMap.Name = "different-snapshot"
	match, _ = jobExecutionSpecMatches(got, want)
	assert.False(t, match)
}

func TestReconcile_RefusesAdoptionOnAlteredPodSpec(t *testing.T) {
	release := newTestRelease()
	release.Finalizers = []string{migrationFinalizer}

	for _, tc := range []struct {
		name   string
		mutate func(*batchv1.Job)
	}{
		{name: "altered migraine args", mutate: func(j *batchv1.Job) {
			j.Spec.Template.Spec.Containers[0].Args = []string{"apply", "--yes", "-d", "/attacker"}
		}},
		{name: "added sidecar container", mutate: func(j *batchv1.Job) {
			j.Spec.Template.Spec.Containers = append(j.Spec.Template.Spec.Containers, corev1.Container{
				Name: "sidecar", Image: "alpine:3.21",
			})
		}},
		{name: "altered init security context", mutate: func(j *batchv1.Job) {
			j.Spec.Template.Spec.InitContainers[0].SecurityContext.AllowPrivilegeEscalation = new(true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := expectedJobWithServerDefaults(t, release)
			existing.UID = types.UID("squatted-uid")
			tc.mutate(existing)

			r, cl := newReconciler(release.DeepCopy(), existing)
			_, err := r.Reconcile(context.Background(), requestFor(release))
			require.ErrorContains(t, err, "spec")

			var updated migrav1.MigraineRelease
			require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
			assert.NotEqual(t, migrav1.PhaseRunning, updated.Status.Phase)
			assert.Empty(t, updated.Status.ObservedJobUID)
			cond := meta.FindStatusCondition(updated.Status.Conditions, migrav1.ConditionReady)
			require.NotNil(t, cond)
			assert.Equal(t, migrav1.ReasonMigrationJobReplaced, cond.Reason)
		})
	}
}

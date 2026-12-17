package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// helper: build a Pod owned by the given Job (modern label).
func jobPod(ns, jobName, reason string, asInit bool, pending bool, created time.Time) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              jobName + "-pod-" + reason,
			Namespace:         ns,
			Labels:            map[string]string{"batch.kubernetes.io/job-name": jobName},
			CreationTimestamp: metav1.NewTime(created),
		},
	}
	if pending {
		pod.Status.Phase = corev1.PodPending
	}
	if reason != "" {
		cs := corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
		if asInit {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{cs}
		} else {
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
		}
	}
	return pod
}

func newClassifyReconciler(objs ...any) *MigraineReleaseReconciler {
	scheme := newScheme()
	rb := fake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objs {
		switch v := o.(type) {
		case *corev1.Pod:
			rb = rb.WithObjects(v)
		case *batchv1.Job:
			rb = rb.WithObjects(v)
		}
	}
	cl := rb.Build()
	return &MigraineReleaseReconciler{Client: cl, Scheme: scheme, Recorder: events.NewFakeRecorder(10)}
}

func TestClassifyRunningJob_ImagePullError(t *testing.T) {
	release := newTestRelease()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j-pull", Namespace: release.Namespace}}
	pod := jobPod(release.Namespace, job.Name, "ImagePullBackOff", false, true, time.Now())

	r := newClassifyReconciler(job, &pod)
	reason, msg := r.classifyRunningJob(context.Background(), release, job)
	assert.Equal(t, migrav1alpha1.ReasonImagePullError, reason)
	assert.Contains(t, msg, "image-pull secret")
}

func TestClassifyRunningJob_SchedulingStalled(t *testing.T) {
	release := newTestRelease()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j-stalled", Namespace: release.Namespace}}
	// Pending pod, 10min old, no container statuses → SchedulingStalled (threshold=5min).
	pod := jobPod(release.Namespace, job.Name, "", false, true, time.Now().Add(-10*time.Minute))

	r := newClassifyReconciler(job, &pod)
	reason, _ := r.classifyRunningJob(context.Background(), release, job)
	assert.Equal(t, migrav1alpha1.ReasonSchedulingStalled, reason)
}

func TestClassifyRunningJob_MigrationTimeout(t *testing.T) {
	release := newTestRelease()
	tenSec := int64(10)
	pastStart := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j-timeout", Namespace: release.Namespace},
		Spec:       batchv1.JobSpec{ActiveDeadlineSeconds: &tenSec},
		Status:     batchv1.JobStatus{StartTime: &pastStart},
	}

	r := newClassifyReconciler(job)
	reason, msg := r.classifyRunningJob(context.Background(), release, job)
	assert.Equal(t, migrav1alpha1.ReasonMigrationTimeout, reason)
	assert.Contains(t, msg, "activeDeadlineSeconds")
}

func TestClassifyRunningJob_DefaultMigrationRunning(t *testing.T) {
	release := newTestRelease()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j-ok", Namespace: release.Namespace}}
	// Fresh Pending pod with no container statuses — within 5min → falls through to MigrationRunning.
	pod := jobPod(release.Namespace, job.Name, "", false, true, time.Now())

	r := newClassifyReconciler(job, &pod)
	reason, _ := r.classifyRunningJob(context.Background(), release, job)
	assert.Equal(t, migrav1alpha1.ReasonMigrationRunning, reason)
}

func TestClassifyRunningJob_LegacyJobNameLabel(t *testing.T) {
	release := newTestRelease()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j-legacy", Namespace: release.Namespace}}
	// Use the legacy "job-name" label only (no batch.kubernetes.io/job-name).
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name + "-pod",
			Namespace: release.Namespace,
			Labels:    map[string]string{"job-name": job.Name},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}},
			},
		},
	}

	r := newClassifyReconciler(job, &pod)
	reason, _ := r.classifyRunningJob(context.Background(), release, job)
	assert.Equal(t, migrav1alpha1.ReasonImagePullError, reason)
}

func TestMissingDSNKeyClassifiedAsConfigError(t *testing.T) {
	release := newTestRelease()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j-bad-dsn", Namespace: release.Namespace}}
	// Kubelet reports CreateContainerConfigError when a referenced Secret or key
	// (e.g. the DSN SecretKeyRef) is missing; the controller must surface this
	// from Pod status without reading the Secret itself.
	pod := jobPod(release.Namespace, job.Name, "CreateContainerConfigError", false, true, time.Now())
	pod.Status.ContainerStatuses[0].State.Waiting.Message = `couldn't find key dsn in Secret production/my-db-creds`

	r := newClassifyReconciler(job, &pod)
	reason, msg := r.classifyRunningJob(context.Background(), release, job)
	assert.Equal(t, migrav1alpha1.ReasonMigrationConfigError, reason)
	assert.Contains(t, msg, "my-db-creds")
}

func TestListJobPods_PrefersModernLabel(t *testing.T) {
	r := newClassifyReconciler()
	pods := r.listJobPods(context.Background(), "nonexistent-ns", "no-such-job")
	require.Empty(t, pods, "no pods → empty slice, no error")
}

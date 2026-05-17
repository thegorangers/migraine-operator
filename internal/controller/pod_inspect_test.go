package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func waitingPod(reason string, asInit bool) corev1.Pod {
	cs := corev1.ContainerStatus{
		State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: reason},
		},
	}
	st := corev1.PodStatus{}
	if asInit {
		st.InitContainerStatuses = []corev1.ContainerStatus{cs}
	} else {
		st.ContainerStatuses = []corev1.ContainerStatus{cs}
	}
	return corev1.Pod{Status: st}
}

func TestPodImagePullStuck(t *testing.T) {
	cases := []struct {
		name string
		pods []corev1.Pod
		want bool
	}{
		{"empty list", nil, false},
		{"empty pod no statuses", []corev1.Pod{{}}, false},
		{"main ImagePullBackOff", []corev1.Pod{waitingPod("ImagePullBackOff", false)}, true},
		{"main ErrImagePull", []corev1.Pod{waitingPod("ErrImagePull", false)}, true},
		{"main RegistryUnavailable", []corev1.Pod{waitingPod("RegistryUnavailable", false)}, true},
		{"init ImagePullBackOff", []corev1.Pod{waitingPod("ImagePullBackOff", true)}, true},
		{"main CrashLoopBackOff (different reason)", []corev1.Pod{waitingPod("CrashLoopBackOff", false)}, false},
		{"early Pending no ContainerStatuses", []corev1.Pod{{Status: corev1.PodStatus{Phase: corev1.PodPending}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, podImagePullStuck(tc.pods))
		})
	}
}

func TestPodSchedulingStalled(t *testing.T) {
	now := metav1.Now()
	old := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	threshold := 5 * time.Minute

	cases := []struct {
		name string
		pods []corev1.Pod
		want bool
	}{
		{"empty list", nil, false},
		{
			"fresh Pending no statuses, under threshold",
			[]corev1.Pod{{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: now}, Status: corev1.PodStatus{Phase: corev1.PodPending}}},
			false,
		},
		{
			"old Pending no statuses, over threshold",
			[]corev1.Pod{{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: old}, Status: corev1.PodStatus{Phase: corev1.PodPending}}},
			true,
		},
		{
			"old Pending WITH ContainerStatuses (= pulling, not scheduling)",
			[]corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: old},
				Status: corev1.PodStatus{
					Phase:             corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}},
				},
			}},
			false,
		},
		{
			"Running phase",
			[]corev1.Pod{{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: old}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, podSchedulingStalled(tc.pods, threshold))
		})
	}
}

func TestJobPastDeadline(t *testing.T) {
	tenSec := int64(10)
	pastStart := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	freshStart := metav1.NewTime(time.Now())

	cases := []struct {
		name string
		job  *batchv1.Job
		want bool
	}{
		{"nil", nil, false},
		{"no deadline configured", &batchv1.Job{Spec: batchv1.JobSpec{}}, false},
		{
			"deadline set, past start, not complete",
			&batchv1.Job{
				Spec:   batchv1.JobSpec{ActiveDeadlineSeconds: &tenSec},
				Status: batchv1.JobStatus{StartTime: &pastStart},
			},
			true,
		},
		{
			"deadline set, fresh start, within deadline",
			&batchv1.Job{
				Spec:   batchv1.JobSpec{ActiveDeadlineSeconds: &tenSec},
				Status: batchv1.JobStatus{StartTime: &freshStart},
			},
			false,
		},
		{
			"deadline set, past start, but Complete — excluded",
			&batchv1.Job{
				Spec: batchv1.JobSpec{ActiveDeadlineSeconds: &tenSec},
				Status: batchv1.JobStatus{
					StartTime:  &pastStart,
					Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
				},
			},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, jobPastDeadline(tc.job))
		})
	}
}

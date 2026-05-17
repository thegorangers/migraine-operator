package controller

import (
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

// podImagePullStuck returns true when any pod in the list has any
// container (init or main) waiting on an image-pull error.
//
// Early-Pending pods with no ContainerStatuses populated yet return
// false — that's the brief window between Job creation and the first
// pull attempt; the upstream reason stays MigrationRunning until the
// pull either succeeds or produces a status entry.
//
// Reasons matched: ImagePullBackOff, ErrImagePull, RegistryUnavailable.
// Other waiting reasons (CrashLoopBackOff, CreateContainerConfigError)
// belong to different failure modes and are not flagged here.
func podImagePullStuck(pods []corev1.Pod) bool {
	for _, p := range pods {
		statuses := append([]corev1.ContainerStatus{}, p.Status.ContainerStatuses...)
		statuses = append(statuses, p.Status.InitContainerStatuses...)
		for _, cs := range statuses {
			w := cs.State.Waiting
			if w == nil {
				continue
			}
			switch w.Reason {
			case "ImagePullBackOff", "ErrImagePull", "RegistryUnavailable":
				return true
			}
		}
	}
	return false
}

// podSchedulingStalled returns true when a pod has been Pending without
// any container status populated (= not yet scheduled, or scheduled but
// image-pull not yet initiated) for longer than threshold. Catches
// Insufficient resources / NodeAffinity issues.
//
// Pods that have moved past scheduling (any ContainerStatuses entry,
// regardless of state) are excluded — those are covered by
// podImagePullStuck or the running-job branch.
func podSchedulingStalled(pods []corev1.Pod, threshold time.Duration) bool {
	now := time.Now()
	for _, p := range pods {
		if p.Status.Phase != corev1.PodPending {
			continue
		}
		if len(p.Status.ContainerStatuses) > 0 {
			continue
		}
		if now.Sub(p.CreationTimestamp.Time) > threshold {
			return true
		}
	}
	return false
}

// jobPastDeadline returns true when the Job's activeDeadlineSeconds has
// elapsed AND the Job is neither Complete nor Failed (i.e., it's still
// running over deadline — Kubernetes will mark it Failed soon, but we
// want the more-specific reason now). When activeDeadlineSeconds is
// unset, returns false unconditionally.
func jobPastDeadline(job *batchv1.Job) bool {
	if job == nil || job.Spec.ActiveDeadlineSeconds == nil {
		return false
	}
	if job.Status.StartTime == nil {
		return false
	}
	if isJobComplete(job) || isJobFailed(job) {
		return false
	}
	deadline := job.Status.StartTime.Add(time.Duration(*job.Spec.ActiveDeadlineSeconds) * time.Second)
	return time.Now().After(deadline)
}

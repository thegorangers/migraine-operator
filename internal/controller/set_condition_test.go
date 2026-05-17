package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	migrav1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// I1 regression — setCondition must preserve LastTransitionTime when the
// observable condition (Status + Reason + Message) is identical to the
// existing one. Otherwise the v0.10.0 per-reconcile Running-branch
// status refresh would flip LastTransitionTime every 10s.
func TestSetCondition_PreservesLastTransitionTimeWhenUnchanged(t *testing.T) {
	original := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	status := migrav1alpha1.MigraineReleaseStatus{
		Conditions: []metav1.Condition{
			{
				Type:               migrav1alpha1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrav1alpha1.ReasonMigrationRunning,
				Message:            "still running",
				LastTransitionTime: original,
			},
		},
	}

	// Identical (Status + Reason + Message) update.
	setCondition(&status, metav1.Condition{
		Type:    migrav1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  migrav1alpha1.ReasonMigrationRunning,
		Message: "still running",
	})

	assert.Equal(t, original.Time, status.Conditions[0].LastTransitionTime.Time,
		"LastTransitionTime must be preserved when condition state is unchanged")
}

func TestSetCondition_RefreshesLastTransitionTimeOnReasonChange(t *testing.T) {
	old := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	status := migrav1alpha1.MigraineReleaseStatus{
		Conditions: []metav1.Condition{
			{
				Type:               migrav1alpha1.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             migrav1alpha1.ReasonMigrationRunning,
				Message:            "running",
				LastTransitionTime: old,
			},
		},
	}

	setCondition(&status, metav1.Condition{
		Type:    migrav1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  migrav1alpha1.ReasonImagePullError, // ← changed
		Message: "image pull failed",
	})

	assert.NotEqual(t, old.Time, status.Conditions[0].LastTransitionTime.Time,
		"LastTransitionTime must update when Reason changes")
	assert.Equal(t, migrav1alpha1.ReasonImagePullError, status.Conditions[0].Reason)
}

func TestSetCondition_NewConditionGetsTimestamp(t *testing.T) {
	status := migrav1alpha1.MigraineReleaseStatus{}
	before := time.Now()
	setCondition(&status, metav1.Condition{
		Type:    migrav1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  migrav1alpha1.ReasonPending,
		Message: "pending",
	})
	assert.Len(t, status.Conditions, 1)
	assert.False(t, status.Conditions[0].LastTransitionTime.IsZero())
	//nolint:staticcheck // QF1008: .Time selector kept — metav1.Time.Equal takes *Time, not time.Time
	assert.True(t, status.Conditions[0].LastTransitionTime.Time.After(before) ||
		status.Conditions[0].LastTransitionTime.Time.Equal(before),
		"new condition should have current LastTransitionTime")
}

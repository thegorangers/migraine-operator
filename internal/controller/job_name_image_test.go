package controller

import (
	"context"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

// The Job name decides whether the controller creates a run or adopts the one
// already there. Leaving the migraine image out of it means upgrading the
// image is invisible: the controller finds a Job with the same name, adopts
// the failed run made by the previous image, and never retries with the new
// one. Observed in the cluster — a release stayed Failed across an image
// upgrade until the Job was deleted by hand.
func TestMigrationJobName_ImageIsPartOfTheIdentity(t *testing.T) {
	t.Parallel()

	const (
		release  = "svc"
		tag      = "abc123"
		migTag   = "v0.0.2"
		migHash  = "sha256:deadbeef"
		deployID = "111-222"
	)

	before := migrationJobName(release, tag, migTag, migHash, deployID, "migraine:0.3.2-alpine")
	after := migrationJobName(release, tag, migTag, migHash, deployID, "migraine:1.1.0-alpine")

	require.NotEqual(t, before, after,
		"a different migraine image is a different desired state and needs its own Job")
}

func TestMigrationJobName_StableForTheSameInputs(t *testing.T) {
	t.Parallel()

	a := migrationJobName("svc", "abc", "v1", "h", "d", "img")
	b := migrationJobName("svc", "abc", "v1", "h", "d", "img")

	require.Equal(t, a, b)
}

// A Kubernetes object name cannot exceed 63 characters.
func TestMigrationJobName_FitsTheNameLimit(t *testing.T) {
	t.Parallel()

	name := migrationJobName(
		"a-very-long-service-name-that-eats-the-whole-budget-and-then-some",
		"tag", "v1", "hash", "deploy", "ghcr.io/thegorangers/migraine:1.1.0-alpine")

	require.LessOrEqual(t, len(name), 63)
}

func TestMigrationRunFingerprint_FullSHA256(t *testing.T) {
	t.Parallel()

	base := migrav1.MigrationAttemptStatus{
		Tag:            "abc123",
		MigrationTag:   "v0.0.2",
		MigrationsHash: "sha256:deadbeef",
		DeployID:       "111-222",
		MigraineImage:  "migraine:1.1.0-alpine",
	}
	fp := migrationRunFingerprint(base)
	require.Regexp(t, regexp.MustCompile(`^sha256:[0-9a-f]{64}$`), fp)
	assert.Equal(t, fp, migrationRunFingerprint(base))

	mutations := []func(*migrav1.MigrationAttemptStatus){
		func(a *migrav1.MigrationAttemptStatus) { a.Tag = "def456" },
		func(a *migrav1.MigrationAttemptStatus) { a.MigrationTag = "v0.0.3" },
		func(a *migrav1.MigrationAttemptStatus) { a.MigrationsHash = "sha256:beef" },
		func(a *migrav1.MigrationAttemptStatus) { a.DeployID = "111-223" },
		func(a *migrav1.MigrationAttemptStatus) { a.MigraineImage = "migraine:1.2.0-alpine" },
	}
	for _, mutate := range mutations {
		changed := base
		mutate(&changed)
		assert.NotEqual(t, fp, migrationRunFingerprint(changed),
			"every run input must contribute to the full fingerprint")
	}
}

func ownedJobForRelease(release *migrav1.MigraineRelease, fingerprint string) *batchv1.Job {
	name := migrationJobName(
		release.Name, release.Spec.Tag, "", "", "", release.Spec.MigraineImage,
	)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: release.Namespace,
			UID:       types.UID("uid-existing"),
			Annotations: map[string]string{
				annotationRunFingerprint: fingerprint,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       "MigraineRelease",
				Name:       release.Name,
				UID:        release.UID,
				Controller: ptr.To(true),
			}},
		},
	}
}

func TestControllerOwnedByRelease_AcceptsServedOwnerVersions(t *testing.T) {
	t.Parallel()

	release := newTestRelease()
	for _, tc := range []struct {
		name     string
		apiVer   string
		kind     string
		uid      types.UID
		controls bool
		want     bool
	}{
		{name: "v1 owner", apiVer: "migraine.gorangers.dev/v1", kind: "MigraineRelease", uid: release.UID, controls: true, want: true},
		{name: "legacy v1alpha1 owner from v1.6.0", apiVer: "migraine.gorangers.dev/v1alpha1", kind: "MigraineRelease", uid: release.UID, controls: true, want: true},
		{name: "legacy v1beta1 owner", apiVer: "migraine.gorangers.dev/v1beta1", kind: "MigraineRelease", uid: release.UID, controls: true, want: true},
		{name: "different group rejected", apiVer: "other.example.com/v1", kind: "MigraineRelease", uid: release.UID, controls: true, want: false},
		{name: "unknown version rejected", apiVer: "migraine.gorangers.dev/v2", kind: "MigraineRelease", uid: release.UID, controls: true, want: false},
		{name: "different kind rejected", apiVer: "migraine.gorangers.dev/v1alpha1", kind: "Other", uid: release.UID, controls: true, want: false},
		{name: "different UID rejected", apiVer: "migraine.gorangers.dev/v1alpha1", kind: "MigraineRelease", uid: types.UID("other-uid"), controls: true, want: false},
		{name: "non-controller owner rejected", apiVer: "migraine.gorangers.dev/v1alpha1", kind: "MigraineRelease", uid: release.UID, controls: false, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "job",
					Namespace: release.Namespace,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: tc.apiVer,
						Kind:       tc.kind,
						Name:       release.Name,
						UID:        tc.uid,
						Controller: ptr.To(tc.controls),
					}},
				},
			}
			assert.Equal(t, tc.want, jobOwnedByRelease(job, release))
		})
	}
}

func TestReconcile_AdoptsJobWithMatchingOwnerAndFingerprint(t *testing.T) {
	release := newTestRelease()
	attempt := migrav1.MigrationAttemptStatus{
		Tag:           release.Spec.Tag,
		MigraineImage: release.Spec.MigraineImage,
	}
	existing := ownedJobForRelease(release, migrationRunFingerprint(attempt))

	r, cl := newReconciler(release, existing)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.NoError(t, err)

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.Equal(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Equal(t, existing.Name, updated.Status.JobName)
	assert.Equal(t, existing.UID, updated.Status.ObservedJobUID)
}

func TestReconcile_RefusesAdoptionOnFingerprintMismatch(t *testing.T) {
	release := newTestRelease()
	existing := ownedJobForRelease(release, "sha256:0000000000000000000000000000000000000000000000000000000000000000")

	r, cl := newReconciler(release, existing)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.ErrorContains(t, err, "fingerprint")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Empty(t, updated.Status.ObservedJobUID, "a colliding Job must never be recorded as our run")
}

func TestReconcile_RefusesAdoptionOnMissingFingerprint(t *testing.T) {
	release := newTestRelease()
	existing := ownedJobForRelease(release, "")
	existing.Annotations = nil

	r, cl := newReconciler(release, existing)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.ErrorContains(t, err, "fingerprint")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Empty(t, updated.Status.ObservedJobUID)
}

func TestReconcile_RefusesAdoptionOnForeignOwner(t *testing.T) {
	release := newTestRelease()
	attempt := migrav1.MigrationAttemptStatus{
		Tag:           release.Spec.Tag,
		MigraineImage: release.Spec.MigraineImage,
	}
	existing := ownedJobForRelease(release, migrationRunFingerprint(attempt))
	existing.OwnerReferences[0].UID = types.UID("uid-other-release")

	r, cl := newReconciler(release, existing)
	_, err := r.Reconcile(context.Background(), requestFor(release))
	require.ErrorContains(t, err, "owner")

	var updated migrav1.MigraineRelease
	require.NoError(t, cl.Get(context.Background(), requestFor(release).NamespacedName, &updated))
	assert.NotEqual(t, migrav1.PhaseRunning, updated.Status.Phase)
	assert.Empty(t, updated.Status.ObservedJobUID)
}

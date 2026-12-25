package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// migrationJobName returns a deterministic Job name for (release, tag, migrationTag, migrationsHash, deployId).
// Deterministic names let concurrent reconciles converge on the same Job via AlreadyExists,
// preventing the race where a stale client cache causes multiple Create() calls per deploy.
// deployId is a per-deploy nonce (e.g. CI pipeline+job ID); it ensures a retry of a prior deploy
// produces a distinct Job name so the operator re-runs the migration instead of adopting a stale
// completed Job with the same (tag, migrationTag, migrationsHash).
//
// The migraine image is part of the identity too. Without it, upgrading the
// image is invisible to the controller: it finds a Job with the same name,
// adopts the failed run made by the previous image and never retries with the
// new one — a release then stays Failed across an upgrade until someone
// deletes the Job by hand.
//
// For image-sourced catalogues, the resolved source identity (image + path)
// is mixed in as well: changing the application image or directory while
// keeping the same deploy tag must produce a distinct Job, never a no-op or
// adoption of the previous catalogue's run.
func migrationJobName(
	releaseName, tag, migrationTag, migrationsHash, deployId, migraineImage, sourceIdentity string,
) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s", tag, migrationTag, migrationsHash, deployId, migraineImage, sourceIdentity)
	short := hex.EncodeToString(h.Sum(nil))[:10]

	prefix := fmt.Sprintf("%s-migrate-", releaseName)
	const maxLen = 63
	if len(prefix)+len(short) > maxLen {
		prefix = prefix[:maxLen-len(short)]
	}
	return prefix + short
}

// resolvedSourceIdentity returns the canonical identity of an image-sourced
// catalogue. The default path is resolved so an unset path and "/migrations"
// name the same source. ConfigMap sources return "" because their content
// hash already participates directly in the Job identity.
func resolvedSourceIdentity(src migrav1.SourceSpec) string {
	if src.Image == "" {
		return ""
	}
	sourcePath := src.Path
	if sourcePath == "" {
		sourcePath = defaultSourcePath
	}
	return fmt.Sprintf("image=%s|path=%s", src.Image, sourcePath)
}

const (
	annotationRunFingerprint = "migraine.gorangers.dev/run-fingerprint"
	releaseKind              = "MigraineRelease"
)

// migrationRunFingerprint returns the full SHA-256 identity of the resolved
// inputs that name and configure a migration Job. Job names carry only a
// 10-hex-character digest; the annotation keeps all 64 hex characters so a
// name collision is caught before an unrelated Job is adopted.
func migrationRunFingerprint(attempt migrav1.MigrationAttemptStatus) string {
	// JSON field order is deterministic and length-delimited, so inputs that
	// contain the separator characters used in migrationJobName cannot collide
	// by shifting bytes across field boundaries.
	payload, _ := json.Marshal(struct {
		Tag            string `json:"tag"`
		MigrationTag   string `json:"migrationTag"`
		MigrationsHash string `json:"migrationsHash"`
		DeployID       string `json:"deployId"`
		MigraineImage  string `json:"migraineImage"`
		SourceIdentity string `json:"sourceIdentity,omitempty"`
	}{
		Tag:            attempt.Tag,
		MigrationTag:   attempt.MigrationTag,
		MigrationsHash: attempt.MigrationsHash,
		DeployID:       attempt.DeployID,
		MigraineImage:  attempt.MigraineImage,
		SourceIdentity: attempt.SourceIdentity,
	})
	sum := sha256.Sum256(payload)

	return "sha256:" + hex.EncodeToString(sum[:])
}

// defaultJobTTL is the fallback TTL applied when MigraineRelease.spec.jobTTLSecondsAfterFinished
// is nil. Matches the kubebuilder default on the CRD field. 24h is long enough for an operator
// to inspect a failed Job's logs but short enough that history doesn't pile up across deploys.
const defaultJobTTL int32 = 86400

// defaultMigrationResources is what the migration container requests when
// spec.jobResources is unset.
//
// Requests only, deliberately. A pod with no requests is QoS class BestEffort:
// the kubelet evicts it first under node pressure, and a namespace whose
// ResourceQuota mandates requests refuses to schedule it at all — one kills a
// migration mid-apply, the other hangs the release. Requests fix both.
//
// Limits are left unset because they can only make things worse here: a memory
// limit turns an unexpectedly large migration into an OOMKill partway through,
// which is the failure mode this whole file works to avoid, and a CPU limit
// throttles a transaction while it holds locks. Clusters that require limits
// set them explicitly through spec.jobResources.
//
// The numbers cover migraine parsing a catalogue and streaming statements;
// they are a floor for scheduling, not a measured ceiling.
func defaultMigrationResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
}

// defaultInitResources covers the init containers, which untar a file and
// exit. They are sized independently of spec.jobResources: the scheduler takes
// the maximum of the init requests and the sum of the main ones, so inflating
// init to match a large migration request would raise the pod's scheduling bar
// for work that never needs it.
func defaultInitResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10m"),
			corev1.ResourceMemory: resource.MustParse("32Mi"),
		},
	}
}

// migrationResources merges spec.jobResources over the defaults per quantity.
// Wholesale replacement would let someone who sets only a limit drop both
// default requests and land the pod back in BestEffort without noticing.
func migrationResources(release *migrav1.MigraineRelease) corev1.ResourceRequirements {
	out := defaultMigrationResources()
	if release.Spec.JobResources == nil {
		return out
	}

	for name, q := range release.Spec.JobResources.Requests {
		if out.Requests == nil {
			out.Requests = corev1.ResourceList{}
		}
		out.Requests[name] = q
	}
	for name, q := range release.Spec.JobResources.Limits {
		if out.Limits == nil {
			out.Limits = corev1.ResourceList{}
		}
		out.Limits[name] = q
	}

	return out
}

// historyVolumeName and historyMountPath name the archived catalogue of the
// version currently applied.
//
// The mount path is a convention shared with migraine rather than a flag the
// operator passes: an unknown flag would break every deployment still running
// an older migraine image, whereas a directory an older binary never looks at
// costs nothing.
// migrationsTarKey is where CI puts the base64-encoded tar of the migration
// directory, and where an archived catalogue keeps the same bytes.
const migrationsTarKey = "migrations.tar.b64"

const (
	historyRawMountPath  = "/raw-history"
	historyVolumeName    = "migrations-history"
	historyRawVolumeName = "migrations-history-raw"
	historyMountPath     = "/work/history"
	// migrationsMountPath is where the catalogue is assembled and where
	// migraine is pointed with -d. It appears in the volume mount, in both
	// initContainer commands, and in the CLI args; they have to agree.
	migrationsMountPath = "/work/migrations"
	// defaultSourcePath is where an image-source catalogue lives inside the
	// application image when spec.source.path is not set.
	defaultSourcePath = "/migrations"
	// busyboxInitImage is the multi-arch index digest of busybox:1.37, pinned so
	// catalogue/history extraction never drifts on a mutable tag.
	busyboxInitImage = "busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"
	// yesFlag skips migraine's interactive confirmation: a Job has no one to
	// answer it.
	yesFlag = "--yes"
	// applyCommand is the migraine subcommand a migration Job runs.
	applyCommand = "apply"
	// migrationsVolumeName names the volume the catalogue is assembled in.
	migrationsVolumeName = "migrations"
	// migrationRunAsUser and migrationFSGroup give every container in the
	// migration pod the same non-root identity. Application images commonly
	// default to root, so the pod pins a non-root UID explicitly (restricted
	// Pod Security requires runAsNonRoot regardless of the image's USER), and
	// fsGroup makes kubelet grant the EmptyDir volumes group write access so
	// the non-root init containers can populate them.
	migrationRunAsUser int64 = 1000
	migrationFSGroup   int64 = 2000
)

// migrationPodSecurityContext satisfies restricted Pod Security Standards
// (seccomp RuntimeDefault, non-root execution) and lets the non-root init
// containers write to the EmptyDir volumes through fsGroup.
func migrationPodSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   new(true),
		RunAsUser:      new(migrationRunAsUser),
		FSGroup:        new(migrationFSGroup),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// migrationContainerSecurityContext applies to every init and main container:
// no privilege escalation, no Linux capabilities, and a read-only root
// filesystem. Only the EmptyDir catalogue/history volumes are writable.
func migrationContainerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
		ReadOnlyRootFilesystem: new(true),
	}
}

// normalizeCataloguePermissions makes extracted entries readable by group and
// other without chmodding the EmptyDir mount point itself. Kubelet owns that
// directory as root:<fsGroup>, so a non-root init container has write access
// through the group but chmod on the mount root fails with EPERM.
func normalizeCataloguePermissions(dir string) string {
	return "find " + dir + " -mindepth 1 -exec chmod u=rwX,go=rX {} +"
}

// HistoryConfigMapName is the archive holding the catalogue that produced the
// currently applied schema, keyed by its content hash.
//
// Keyed by hash and not by tag: the same tag can carry different catalogues —
// that is why the controller already tracks migrationsHash — and keying by tag
// would let one silently overwrite another.
func HistoryConfigMapName(releaseName, migrationsHash string) string {
	const maxNameLen = 253

	name := fmt.Sprintf("%s-migrations-%s", releaseName, shortHash(migrationsHash))
	if len(name) > maxNameLen {
		name = name[:maxNameLen]
	}

	return name
}

// shortHash reduces a content hash to something a Kubernetes object name can
// hold.
//
// Hashes arrive carrying their algorithm — "sha256:ebe2620df364a5d13" — and a
// colon is legal in neither an object name nor a label value, so the prefix is
// dropped rather than truncated into.
func shortHash(h string) string {
	if i := strings.LastIndex(h, ":"); i >= 0 {
		h = h[i+1:]
	}

	h = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return -1
		}
	}, h)

	// Not truncated. The hash is what keeps two catalogues from sharing an
	// archive, and cutting it to a fixed width undoes that for any pair whose
	// hashes begin alike — silently, which is the failure keying by hash
	// exists to prevent. A sha256 digest plus a release name stays well inside
	// the 253-character limit for an object name.
	return h
}

// hashLabelValue renders a content hash as a label value: same sanitising, but
// labels allow the full 63 characters.
func hashLabelValue(h string) string {
	const maxLabelLen = 63

	if i := strings.LastIndex(h, ":"); i >= 0 {
		h = h[i+1:]
	}

	if len(h) > maxLabelLen {
		h = h[:maxLabelLen]
	}

	return h
}

// jobExecutionSpecMatches compares the execution-relevant Job/Pod fields that
// buildMigrationJob owns against an existing same-name Job. Kubernetes injects
// server defaults (dnsPolicy, schedulerName, terminationGracePeriodSeconds,
// imagePullPolicy, terminationMessagePath) on readback, so comparing raw
// PodSpec structs would reject legitimate AlreadyExists adoptions. Every
// controller-configured field is compared with semantic equality so quantity
// formatting differences (100m vs 0.1) and server defaults do not cause false
// mismatches, while any altered image, command, args, env, volume, resource,
// or security context fails closed.
func jobExecutionSpecMatches(existing, expected *batchv1.Job) (bool, string) {
	gotSpec, wantSpec := existing.Spec, expected.Spec
	if !equality.Semantic.DeepEqual(gotSpec.BackoffLimit, wantSpec.BackoffLimit) {
		return false, "backoffLimit"
	}
	if !equality.Semantic.DeepEqual(gotSpec.TTLSecondsAfterFinished, wantSpec.TTLSecondsAfterFinished) {
		return false, "ttlSecondsAfterFinished"
	}
	if !equality.Semantic.DeepEqual(gotSpec.ActiveDeadlineSeconds, wantSpec.ActiveDeadlineSeconds) {
		return false, "activeDeadlineSeconds"
	}

	gotPod, wantPod := gotSpec.Template.Spec, wantSpec.Template.Spec
	if gotPod.RestartPolicy != wantPod.RestartPolicy {
		return false, "pod.restartPolicy"
	}
	if !equality.Semantic.DeepEqual(gotPod.SecurityContext, wantPod.SecurityContext) {
		return false, "pod.securityContext"
	}
	if !equality.Semantic.DeepEqual(gotPod.AutomountServiceAccountToken, wantPod.AutomountServiceAccountToken) {
		return false, "pod.automountServiceAccountToken"
	}
	if !equality.Semantic.DeepEqual(nonEmptyPullSecrets(gotPod.ImagePullSecrets), nonEmptyPullSecrets(wantPod.ImagePullSecrets)) {
		return false, "pod.imagePullSecrets"
	}
	if !migrationContainersMatch(gotPod.InitContainers, wantPod.InitContainers) {
		return false, "pod.initContainers"
	}
	if !migrationContainersMatch(gotPod.Containers, wantPod.Containers) {
		return false, "pod.containers"
	}
	if len(gotPod.Volumes) != len(wantPod.Volumes) {
		return false, "pod.volumes"
	}
	for i := range wantPod.Volumes {
		gotVol, wantVol := gotPod.Volumes[i], wantPod.Volumes[i]
		if !equality.Semantic.DeepEqual(volumeWithDefaults(gotVol), volumeWithDefaults(wantVol)) {
			return false, fmt.Sprintf("pod.volumes[%d]", i)
		}
	}
	return true, ""
}

func volumeWithDefaults(volume corev1.Volume) corev1.Volume {
	if volume.ConfigMap != nil && volume.ConfigMap.DefaultMode == nil {
		configMap := *volume.ConfigMap
		configMap.DefaultMode = new(corev1.ConfigMapVolumeSourceDefaultMode)
		volume.ConfigMap = &configMap
	}
	return volume
}

func nonEmptyPullSecrets(in []corev1.LocalObjectReference) []corev1.LocalObjectReference {
	if len(in) == 0 {
		return nil
	}
	return in
}

func migrationContainersMatch(got, want []corev1.Container) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		gc, wc := got[i], want[i]
		if gc.Name != wc.Name ||
			gc.Image != wc.Image ||
			!equality.Semantic.DeepEqual(gc.Command, wc.Command) ||
			!equality.Semantic.DeepEqual(gc.Args, wc.Args) ||
			!equality.Semantic.DeepEqual(gc.Env, wc.Env) ||
			!equality.Semantic.DeepEqual(gc.Resources, wc.Resources) ||
			!equality.Semantic.DeepEqual(gc.SecurityContext, wc.SecurityContext) ||
			!equality.Semantic.DeepEqual(gc.VolumeMounts, wc.VolumeMounts) {
			return false
		}
	}
	return true
}

func buildMigrationJob(
	release *migrav1.MigraineRelease, migrationTag, jobName, historyHash string,
) *batchv1.Job {
	backoffLimit := int32(0)

	ttl := defaultJobTTL
	if release.Spec.JobTTLSecondsAfterFinished != nil {
		ttl = *release.Spec.JobTTLSecondsAfterFinished
	}

	var initContainers []corev1.Container
	var volumes []corev1.Volume
	migrationsMount := corev1.VolumeMount{Name: migrationsVolumeName, MountPath: migrationsMountPath}

	if release.Spec.Source.ConfigMapRef != nil {
		// ConfigMap mode: CI stores a base64-encoded tar of the migrations directory
		// in the "migrations.tar.b64" key. An initContainer decodes and extracts it.
		volumes = []corev1.Volume{
			{
				Name: "migrations-raw",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							// Mount the immutable per-attempt snapshot created from
							// the validated bytes, never the mutable source ConfigMap.
							Name: sourceSnapshotConfigMapName(jobName),
						},
					},
				},
			},
			{
				Name: migrationsVolumeName,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			},
		}
		initContainers = []corev1.Container{{
			Name:            "untar-migrations",
			Resources:       defaultInitResources(),
			Image:           busyboxInitImage,
			SecurityContext: migrationContainerSecurityContext(),
			// Minimal read permissions (u=rwX,go=rX) let the non-root migraine
			// container read the catalogue without leaving world-writable files.
			Command: []string{"sh", "-c", "base64 -d /raw/" + migrationsTarKey + " | tar -xf - -C " + migrationsMountPath +
				" && " + normalizeCataloguePermissions(migrationsMountPath)},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "migrations-raw", MountPath: "/raw", ReadOnly: true},
				migrationsMount,
			},
		}}
	} else {
		// Image mode: initContainer copies migrations from app image.
		sourcePath := release.Spec.Source.Path
		if sourcePath == "" {
			sourcePath = defaultSourcePath
		}
		appImage := fmt.Sprintf("%s:%s", release.Spec.Source.Image, release.Spec.Tag)

		initContainers = []corev1.Container{{
			Name:            "copy-migrations",
			Resources:       defaultInitResources(),
			Image:           appImage,
			SecurityContext: migrationContainerSecurityContext(),
			// Copy the *contents* of sourcePath ("/.") rather than the
			// directory itself: the EmptyDir mount point already exists, so
			// copying the directory would nest it as /work/migrations/<base>.
			Command:      []string{"cp", "-r", path.Clean(sourcePath) + "/.", migrationsMountPath},
			VolumeMounts: []corev1.VolumeMount{migrationsMount},
		}}
		volumes = []corev1.Volume{{
			Name: migrationsVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		}}
	}

	// The archived catalogue is attached on every run. The operator cannot
	// tell a rollback from a forward apply — direction is decided by migraine
	// from the state of the database, and tags here are opaque strings with no
	// ordering — so it supplies the data and lets migraine decide whether the
	// data is needed.
	volumeMounts := []corev1.VolumeMount{migrationsMount}

	if historyHash != "" {
		historyRawMount := corev1.VolumeMount{
			Name: historyRawVolumeName, MountPath: historyRawMountPath, ReadOnly: true,
		}
		historyMount := corev1.VolumeMount{Name: historyVolumeName, MountPath: historyMountPath}

		volumes = append(volumes,
			corev1.Volume{
				Name: historyRawVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: HistoryConfigMapName(release.Name, historyHash),
						},
						// Optional matters: without it a missing archive leaves
						// the pod in ContainerCreating indefinitely — a hang
						// rather than a failure — and the archive is
						// legitimately absent on a first deploy, with history
						// disabled, or after eviction.
						Optional: new(true),
					},
				},
			},
			corev1.Volume{
				Name:         historyVolumeName,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			},
		)

		// The archive holds the catalogue the way CI ships it: one
		// base64-encoded tar. Mounted straight, the history directory would
		// contain that single file and no .down.sql at all, and the rollback
		// would silently fall back to the copy recorded at apply time.
		//
		// The archive may be absent, so extraction must not fail the pod:
		// missing history is a fallback, not an error.
		initContainers = append(initContainers, corev1.Container{
			Name:            "untar-history",
			Resources:       defaultInitResources(),
			Image:           busyboxInitImage,
			SecurityContext: migrationContainerSecurityContext(),
			Command:         []string{"sh", "-c", HistoryExtractScript(historyRawMountPath, historyMountPath)},
			VolumeMounts:    []corev1.VolumeMount{historyRawMount, historyMount},
		})

		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      historyVolumeName,
			MountPath: historyMountPath,
			ReadOnly:  true,
		})
	}

	// Convert imagePullSecrets.
	pullSecrets := make([]corev1.LocalObjectReference, 0, len(release.Spec.ImagePullSecrets))
	for _, name := range release.Spec.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: name})
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: release.Namespace,
			Labels: map[string]string{
				labelRelease: release.Name,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: migrav1.GroupVersion.String(),
				Kind:       releaseKind,
				Name:       release.Name,
				UID:        release.UID,
				Controller: new(true),
			}},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttl,
			// nil when unset, which is the default: Kubernetes then imposes no
			// deadline, and a migration is never terminated by a number nobody
			// chose for it.
			ActiveDeadlineSeconds: release.Spec.JobActiveDeadlineSeconds,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:    corev1.RestartPolicyNever,
					ImagePullSecrets: pullSecrets,
					SecurityContext:  migrationPodSecurityContext(),
					// Migration pods never call the Kubernetes API: the DSN comes
					// from a Secret-backed env var and the catalogue from volumes.
					// Leave ServiceAccountName empty (default) and never mount a
					// ServiceAccount token, even if a namespace sets one up.
					AutomountServiceAccountToken: new(false),
					InitContainers:               initContainers,
					Containers: []corev1.Container{{
						Name:            "migraine",
						Resources:       migrationResources(release),
						Image:           release.Spec.MigraineImage,
						SecurityContext: migrationContainerSecurityContext(),
						Args:            buildMigraineArgs(migrationTag),
						Env: []corev1.EnvVar{{
							Name: "MIGRAINE_DSN",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: release.Spec.DSN.SecretRef.Name,
									},
									Key: release.Spec.DSN.SecretRef.Key,
								},
							},
						}},
						VolumeMounts: volumeMounts,
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

// jobOwnedByRelease reports whether the Job carries a controller owner
// reference back to this exact MigraineRelease (matched by UID).
func jobOwnedByRelease(job *batchv1.Job, release *migrav1.MigraineRelease) bool {
	return controllerOwnedByRelease(job, release)
}

func controllerOwnedByRelease(obj metav1.Object, release *migrav1.MigraineRelease) bool {
	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.Kind != releaseKind || owner.UID != release.UID {
		return false
	}
	// Jobs and catalogue archives created by pre-v1 releases (including
	// v1.6.0, which wrote v1alpha1 owner references) must remain adoptable
	// after the controller switches to the v1 storage version.
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	return err == nil &&
		gv.Group == migrav1.GroupVersion.Group &&
		(gv.Version == migrav1.GroupVersion.Version ||
			gv.Version == "v1alpha1" ||
			gv.Version == "v1beta1")
}

func buildMigraineArgs(migrationTag string) []string {
	args := []string{applyCommand, yesFlag, "-d", migrationsMountPath}
	if migrationTag != "" {
		args = append(args, "--tag", migrationTag)
	}
	return args
}

// HistoryExtractScript is the shell that unpacks an archived catalogue into
// the directory migraine searches for down migrations.
//
// It is exported so a test can run this exact string rather than a
// paraphrase of it. The contract it implements spans two repositories — the
// operator produces the directory, migraine reads it — and neither side's
// tests could see the other. What slipped through that gap was mounting the
// archive as the tar CI ships instead of its contents: the directory held one
// .b64 file, migraine found no .down.sql, and the rollback fell back to the
// copy recorded at apply time while still reporting success.
//
// A missing archive is not an error: no history is a documented fallback.
func HistoryExtractScript(rawDir, destDir string) string {
	archive := rawDir + "/" + migrationsTarKey

	return "if [ -f " + archive + " ]; then " +
		"base64 -d " + archive + " | tar -xf - -C " + destDir +
		" && " + normalizeCataloguePermissions(destDir) + "; " +
		"else echo 'no archived catalogue mounted; rollback will use the recorded copy'; fi"
}

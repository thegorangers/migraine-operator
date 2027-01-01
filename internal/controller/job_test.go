package controller

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	migrav1 "github.com/thegorangers/migraine-operator/api/v1"
)

func newTestRelease() *migrav1.MigraineRelease {
	return &migrav1.MigraineRelease{
		Name:      "test-migrations",
		Namespace: "production",
		UID:       "test-uid-123",
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v1.2.0",
			Source: migrav1.SourceSpec{
				Image: "registry.example.com/my-service",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{
					Name: "my-db-creds",
					Key:  "dsn",
				},
			},
		},
	}
}

func TestBuildMigrationJob_BusyboxInitImagePinnedByDigest(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{ConfigMapRef: &migrav1.ConfigMapRef{Name: "catalogue"}}
	job := buildMigrationJob(release, "", "test-job", "sha256:abc")
	require.Len(t, job.Spec.Template.Spec.InitContainers, 2)
	for _, c := range job.Spec.Template.Spec.InitContainers {
		assert.Regexp(t, `^busybox:1\.37@sha256:[0-9a-f]{64}$`, c.Image,
			"busybox init containers must be pinned by immutable digest")
	}
}

func TestBuildMigrationJob_DigestSource(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source.Image = "registry.example.com:5000/team/catalogue@sha256:" + strings.Repeat("a", 64)
	job := buildMigrationJob(release, "v3", "test-job", "")
	require.Equal(t, release.Spec.Source.Image, job.Spec.Template.Spec.InitContainers[0].Image)
	assert.Contains(t, job.Spec.Template.Spec.Containers[0].Args, "v3")
}

func TestBuildMigrationJob_ImageSource(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "", "test-job", "")

	// Job metadata
	assert.Equal(t, "production", job.Namespace)
	assert.Equal(t, "test-job", job.Name)
	assert.Equal(t, "test-migrations", job.Labels["migraine.gorangers.dev/release"])

	// Owner reference
	require.Len(t, job.OwnerReferences, 1)
	assert.Equal(t, "test-migrations", job.OwnerReferences[0].Name)
	assert.Equal(t, "MigraineRelease", job.OwnerReferences[0].Kind)

	// Init container copies migrations from app image
	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, "copy-migrations", initC.Name)
	assert.Equal(t, "registry.example.com/my-service:v1.2.0", initC.Image)

	// Main container runs migraine
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "migraine", mainC.Name)
	assert.Equal(t, "ghcr.io/thegorangers/migraine:alpine", mainC.Image)
	assert.Contains(t, mainC.Args, "apply")
	assert.Contains(t, mainC.Args, "--yes")
	assert.Contains(t, mainC.Args, "-d")
	assert.NotContains(t, mainC.Args, "--tag")

	// DSN from secret
	require.Len(t, mainC.Env, 1)
	assert.Equal(t, "MIGRAINE_DSN", mainC.Env[0].Name)
	assert.Equal(t, "my-db-creds", mainC.Env[0].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "dsn", mainC.Env[0].ValueFrom.SecretKeyRef.Key)

	// EmptyDir volume for image mode
	require.Len(t, job.Spec.Template.Spec.Volumes, 1)
	assert.Equal(t, "migrations", job.Spec.Template.Spec.Volumes[0].Name)
	assert.NotNil(t, job.Spec.Template.Spec.Volumes[0].EmptyDir)
}

func TestBuildMigrationJob_ConfigMapSource(t *testing.T) {
	release := &migrav1.MigraineRelease{
		Name:      "test-cm",
		Namespace: "default",
		UID:       "uid-cm",
		Spec: migrav1.MigraineReleaseSpec{
			Tag: "v2.0.0",
			Source: migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "my-migrations"},
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: migrav1.DSNSpec{
				SecretRef: migrav1.SecretKeyRef{Name: "db", Key: "dsn"},
			},
		},
	}

	job := buildMigrationJob(release, "", "test-job", "")

	// InitContainer untars migrations from ConfigMap
	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, "untar-migrations", initC.Name)
	assert.Equal(t, busyboxInitImage, initC.Image)
	assert.Contains(t, initC.Command[2], "base64 -d")
	assert.Contains(t, initC.Command[2], "tar -xf")
	require.Len(t, initC.VolumeMounts, 2)
	assert.Equal(t, "migrations-raw", initC.VolumeMounts[0].Name)
	assert.True(t, initC.VolumeMounts[0].ReadOnly)
	assert.Equal(t, "migrations", initC.VolumeMounts[1].Name)

	// Two volumes: ConfigMap (raw) + EmptyDir (extracted)
	require.Len(t, job.Spec.Template.Spec.Volumes, 2)
	assert.Equal(t, "migrations-raw", job.Spec.Template.Spec.Volumes[0].Name)
	require.NotNil(t, job.Spec.Template.Spec.Volumes[0].ConfigMap)
	assert.Equal(t, sourceSnapshotConfigMapName("test-job"), job.Spec.Template.Spec.Volumes[0].ConfigMap.Name)
	assert.Equal(t, "migrations", job.Spec.Template.Spec.Volumes[1].Name)
	require.NotNil(t, job.Spec.Template.Spec.Volumes[1].EmptyDir)

	// Main container
	mainC := job.Spec.Template.Spec.Containers[0]
	assert.NotContains(t, mainC.Args, "--tag")
	assert.Contains(t, mainC.Args, "apply")
}

func TestBuildMigrationJob_ImagePullSecrets(t *testing.T) {
	release := newTestRelease()
	release.Spec.ImagePullSecrets = []string{"gitlab-registry", "ghcr-pull-secret"}
	job := buildMigrationJob(release, "", "test-job", "")

	require.Len(t, job.Spec.Template.Spec.ImagePullSecrets, 2)
	assert.Equal(t, "gitlab-registry", job.Spec.Template.Spec.ImagePullSecrets[0].Name)
	assert.Equal(t, "ghcr-pull-secret", job.Spec.Template.Spec.ImagePullSecrets[1].Name)
}

func TestBuildMigrationJob_DefaultPath(t *testing.T) {
	release := newTestRelease()
	release.Spec.Source.Path = ""
	job := buildMigrationJob(release, "", "test-job", "")

	initC := job.Spec.Template.Spec.InitContainers[0]
	assert.Contains(t, initC.Command, "/migrations/.")
}

func TestBuildMigrationJob_BackoffLimit(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.BackoffLimit)
	assert.Equal(t, int32(0), *job.Spec.BackoffLimit)
}

func TestBuildMigrationJob_DefaultTTL(t *testing.T) {
	release := newTestRelease()
	release.Spec.JobTTLSecondsAfterFinished = nil
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, defaultJobTTL, *job.Spec.TTLSecondsAfterFinished)
}

func TestBuildMigrationJob_ExplicitTTL(t *testing.T) {
	release := newTestRelease()
	ttl := int32(3600)
	release.Spec.JobTTLSecondsAfterFinished = &ttl
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, int32(3600), *job.Spec.TTLSecondsAfterFinished)
}

func TestBuildMigrationJob_ZeroTTL(t *testing.T) {
	release := newTestRelease()
	zero := int32(0)
	release.Spec.JobTTLSecondsAfterFinished = &zero
	job := buildMigrationJob(release, "", "test-job", "")

	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, int32(0), *job.Spec.TTLSecondsAfterFinished, "explicit 0 must be honored, not replaced by default")
}

func TestBuildMigrationJob_WithMigrationTag(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "v1.0.0", "test-job", "")

	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"apply", "--yes", "-d", "/work/migrations", "--tag", "v1.0.0"}, mainC.Args)
}

func TestBuildMigrationJob_WithoutMigrationTag(t *testing.T) {
	release := newTestRelease()
	job := buildMigrationJob(release, "", "test-job", "")

	mainC := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"apply", "--yes", "-d", "/work/migrations"}, mainC.Args)
	assert.NotContains(t, mainC.Args, "--tag")
}

func TestMigrationJobName_DeterministicForSameInputs(t *testing.T) {
	a := migrationJobName("svc", "abc123", "v1.0.0", "sha256:xyz", "pipeline-42-job-100", "img", "")
	b := migrationJobName("svc", "abc123", "v1.0.0", "sha256:xyz", "pipeline-42-job-100", "img", "")
	assert.Equal(t, a, b, "same inputs must produce same job name (controller-runtime retry, stale cache)")
}

func TestMigrationJobName_DifferentDeployIdProducesDifferentName(t *testing.T) {
	// Rollback scenario: (tag, migrationTag, migrationsHash) identical to a previously-completed
	// Job, but deployId differs (GitLab retry assigns new CI_JOB_ID). Must produce a different name
	// so the operator creates a fresh Job instead of adopting the stale completed one.
	baseline := migrationJobName("payments-service", "55d699cf", "v0.0.2", "sha256:aaa", "2453429175-13923769741", "img", "")
	retry := migrationJobName("payments-service", "55d699cf", "v0.0.2", "sha256:aaa", "2453429175-13923986859", "img", "")
	assert.NotEqual(t, baseline, retry, "different deployId must produce different job name")
}

func TestMigrationJobName_EmptyDeployIdBackwardCompat(t *testing.T) {
	// Services on old CI without deployId: empty string, deterministic behavior preserved.
	a := migrationJobName("svc", "tag1", "v1", "sha:x", "", "img", "")
	b := migrationJobName("svc", "tag1", "v1", "sha:x", "", "img", "")
	assert.Equal(t, a, b)
}

func TestMigrationJobName_PrefixedWithReleaseName(t *testing.T) {
	name := migrationJobName("my-service", "tag1", "v1", "sha:x", "nonce", "img", "")
	assert.Contains(t, name, "my-service-migrate-")
	assert.LessOrEqual(t, len(name), 63, "k8s name length limit")
}

func TestJobSecurity_PodAndContainerContexts(t *testing.T) {
	t.Parallel()

	cases := map[string]func(*migrav1.MigraineRelease) string{
		"image source": func(*migrav1.MigraineRelease) string { return "" },
		"configmap source": func(r *migrav1.MigraineRelease) string {
			r.Spec.Source = migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "my-migrations"},
			}
			return ""
		},
		"configmap source with history": func(r *migrav1.MigraineRelease) string {
			r.Spec.Source = migrav1.SourceSpec{
				ConfigMapRef: &migrav1.ConfigMapRef{Name: "my-migrations"},
			}
			return "sha256:abc123"
		},
	}

	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			release := newTestRelease()
			historyHash := setup(release)
			job := buildMigrationJob(release, "v1.0.0", "test-job", historyHash)
			podSpec := job.Spec.Template.Spec

			// Migration pods never call the Kubernetes API: the DSN arrives
			// through a Secret-backed env var and the catalogue via volumes.
			require.NotNil(t, podSpec.AutomountServiceAccountToken)
			assert.False(t, *podSpec.AutomountServiceAccountToken)
			assert.Empty(t, podSpec.ServiceAccountName)

			// Pod-level non-root + fsGroup lets restricted PSA admit the pod
			// even when the third-party source image defaults to root, and
			// lets the non-root init containers write to the EmptyDir volumes.
			require.NotNil(t, podSpec.SecurityContext)
			require.NotNil(t, podSpec.SecurityContext.SeccompProfile)
			assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, podSpec.SecurityContext.SeccompProfile.Type)
			require.NotNil(t, podSpec.SecurityContext.RunAsNonRoot)
			assert.True(t, *podSpec.SecurityContext.RunAsNonRoot)
			require.NotNil(t, podSpec.SecurityContext.RunAsUser)
			assert.Positive(t, *podSpec.SecurityContext.RunAsUser)
			require.NotNil(t, podSpec.SecurityContext.FSGroup)
			assert.Positive(t, *podSpec.SecurityContext.FSGroup)

			containers := append([]corev1.Container{}, podSpec.InitContainers...)
			containers = append(containers, podSpec.Containers...)
			require.NotEmpty(t, containers)
			for _, c := range containers {
				require.NotNilf(t, c.SecurityContext, "container %s must have a security context", c.Name)
				require.NotNilf(t, c.SecurityContext.AllowPrivilegeEscalation, "container %s", c.Name)
				assert.Falsef(t, *c.SecurityContext.AllowPrivilegeEscalation, "container %s", c.Name)
				require.NotNilf(t, c.SecurityContext.Capabilities, "container %s", c.Name)
				assert.Containsf(t, c.SecurityContext.Capabilities.Drop, corev1.Capability("ALL"), "container %s", c.Name)
				require.NotNilf(t, c.SecurityContext.ReadOnlyRootFilesystem, "container %s", c.Name)
				assert.Truef(t, *c.SecurityContext.ReadOnlyRootFilesystem, "container %s", c.Name)
			}
		})
	}
}

func TestJobSecurity_NoPermissiveChmod(t *testing.T) {
	t.Parallel()

	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{
		ConfigMapRef: &migrav1.ConfigMapRef{Name: "my-migrations"},
	}
	job := buildMigrationJob(release, "v1.0.0", "test-job", "sha256:abc123")

	for _, c := range job.Spec.Template.Spec.InitContainers {
		for _, arg := range c.Command {
			assert.NotContains(t, arg, "777", "world-writable permissions must not be used")
			assert.NotContains(t, arg, "a+w")
			assert.NotContains(t, arg, "o+w")
		}
	}
	assert.NotContains(t, HistoryExtractScript("/raw", "/dest"), "chmod -R 755")

	// Kubelet owns the EmptyDir mount point as root:<fsGroup>; a non-root
	// init container can write inside via fsGroup but cannot chmod the mount
	// root itself (EPERM). Normalize only the extracted entries inside it.
	untarCmd := job.Spec.Template.Spec.InitContainers[0].Command[2]
	assert.Contains(t, untarCmd, "find /work/migrations -mindepth 1 -exec chmod u=rwX,go=rX {} +")
	assert.NotContains(t, untarCmd, "chmod -R")
	assert.Contains(t, HistoryExtractScript("/raw", "/dest"),
		"find /dest -mindepth 1 -exec chmod u=rwX,go=rX {} +")
}

func TestJobSecurity_DSNOnlyFromSecretRef(t *testing.T) {
	t.Parallel()

	release := newTestRelease()
	job := buildMigrationJob(release, "", "test-job", "")
	mainC := job.Spec.Template.Spec.Containers[0]

	require.Len(t, mainC.Env, 1)
	assert.Equal(t, "MIGRAINE_DSN", mainC.Env[0].Name)
	assert.Empty(t, mainC.Env[0].Value, "DSN must never be inlined into the pod spec")
	require.NotNil(t, mainC.Env[0].ValueFrom)
	require.NotNil(t, mainC.Env[0].ValueFrom.SecretKeyRef)
	assert.Equal(t, "my-db-creds", mainC.Env[0].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "dsn", mainC.Env[0].ValueFrom.SecretKeyRef.Key)

	// Container configuration diagnostics name the missing Secret/key only;
	// kubelet never places Secret data there, and the controller must not
	// synthesize the DSN value into its status message.
	secretValue := "postgres://user:super-secret-password@db.example.com:5432/app"
	msg, ok := podContainerConfigError([]corev1.Pod{{
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{
						Reason:  "CreateContainerConfigError",
						Message: `couldn't find key dsn in Secret production/my-db-creds`,
					},
				},
			}},
		},
	}})
	require.True(t, ok)
	assert.NotContains(t, msg, secretValue)
	assert.NotContains(t, msg, "super-secret-password")
}

func TestJobShape_ImageCopyPlacesContentsAtMountRoot(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		sourcePath string
		wantArg    string
	}{
		"custom path":        {sourcePath: "/app/db/migrations", wantArg: "/app/db/migrations/."},
		"custom nested path": {sourcePath: "/srv/app/migrations", wantArg: "/srv/app/migrations/."},
		"trailing slash":     {sourcePath: "/app/migrations/", wantArg: "/app/migrations/."},
		"default path":       {sourcePath: "", wantArg: "/migrations/."},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			release := newTestRelease()
			release.Spec.Source.Path = tc.sourcePath
			job := buildMigrationJob(release, "", "test-job", "")

			require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
			initC := job.Spec.Template.Spec.InitContainers[0]
			assert.Equal(t, []string{"cp", "-r", tc.wantArg, migrationsMountPath}, initC.Command)
		})
	}
}

func TestJobShape_ImageCopyCommandFlattensDirectory(t *testing.T) {
	t.Parallel()

	release := newTestRelease()
	release.Spec.Source.Path = "/migrations"
	job := buildMigrationJob(release, "", "test-job", "")
	initC := job.Spec.Template.Spec.InitContainers[0]

	// Stage a fake image filesystem: /migrations holds changelog.yml at its
	// root plus a version subdirectory.
	srcRoot := t.TempDir()
	srcDir := filepath.Join(srcRoot, "migrations")
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "v0.0.1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "changelog.yml"), []byte("version: v0.0.1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "v0.0.1", "001_init.up.sql"), []byte("SELECT 1;\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "v0.0.1", "001_init.down.sql"), []byte("SELECT 1;\n"), 0o644))

	destDir := filepath.Join(t.TempDir(), "work-migrations")
	require.NoError(t, os.MkdirAll(destDir, 0o775))

	// Rewrite only the container paths to our temp dirs and execute the
	// exact argv the Job uses.
	require.Equal(t, []string{"cp", "-r", "/migrations/.", migrationsMountPath}, initC.Command)
	out, err := exec.Command(initC.Command[0], initC.Command[1], srcDir+"/.", destDir).CombinedOutput() //nolint:gosec
	require.NoError(t, err, "copy failed: %s", out)

	// changelog.yml must be directly at the root of /work/migrations, not
	// nested under /work/migrations/migrations/.
	assert.FileExists(t, filepath.Join(destDir, "changelog.yml"))
	assert.NoFileExists(t, filepath.Join(destDir, "migrations", "changelog.yml"))
	assert.FileExists(t, filepath.Join(destDir, "v0.0.1", "001_init.down.sql"))
}

func TestJobShape_ConfigMapUntarExtractsAtMountRoot(t *testing.T) {
	t.Parallel()

	// Build a minimal catalogue tar whose entries are rooted at the archive
	// root (the layout CI ships).
	var buf bytes.Buffer
	gz := tar.NewWriter(&buf)
	for name, body := range map[string]string{
		"./":                       "",
		"./changelog.yml":          "version: v0.0.1\n",
		"./v0.0.1/001_init.up.sql": "SELECT 1;\n",
	} {
		if name == "./" {
			require.NoError(t, gz.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755}))
			continue
		}
		require.NoError(t, gz.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: name, Mode: 0o600, Size: int64(len(body)),
		}))
		_, err := gz.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, gz.Close())

	rawDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(rawDir, migrationsTarKey),
		[]byte(base64.StdEncoding.EncodeToString(buf.Bytes())),
		0o600,
	))
	destDir := filepath.Join(t.TempDir(), "work-migrations")
	require.NoError(t, os.MkdirAll(destDir, 0o775))

	release := newTestRelease()
	release.Spec.Source = migrav1.SourceSpec{
		ConfigMapRef: &migrav1.ConfigMapRef{Name: "my-migrations"},
	}
	job := buildMigrationJob(release, "", "test-job", "")
	script := job.Spec.Template.Spec.InitContainers[0].Command[2]
	script = strings.ReplaceAll(script, "/raw", rawDir)
	script = strings.ReplaceAll(script, migrationsMountPath, destDir)

	out, err := exec.Command("sh", "-c", script).CombinedOutput() //nolint:gosec
	require.NoError(t, err, "untar failed: %s", out)

	assert.FileExists(t, filepath.Join(destDir, "changelog.yml"))
	assert.FileExists(t, filepath.Join(destDir, "v0.0.1", "001_init.up.sql"))

	// Permissions must allow reading the catalogue without leaving any
	// world-writable files or directories behind.
	require.NoError(t, filepath.Walk(destDir, func(path string, info os.FileInfo, err error) error {
		require.NoError(t, err)
		assert.Zero(t, info.Mode().Perm()&0o002, "path %s must not be world-writable", path)
		return nil
	}))
}

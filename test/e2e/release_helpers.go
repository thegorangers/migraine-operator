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
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/test/utils"
)

const (
	defaultOperatorImage = "example.com/migraine-operator:v0.0.1"
	defaultMigraineImage = "migraine-e2e-cli:a7d1d4d"
	migraineDSNKey       = "dsn"
	releaseKindMigraine  = "MigraineRelease"
	kubectlGet           = "get"
	kubectlLogs          = "logs"
)

type namespaceContextKey struct{}

// WithNamespace scopes the harness helpers in ctx to a specific test namespace.
func WithNamespace(ctx context.Context, namespace string) context.Context {
	return context.WithValue(ctx, namespaceContextKey{}, namespace)
}

// NamespaceFromContext returns the harness namespace stored in ctx.
func NamespaceFromContext(ctx context.Context) (string, error) {
	ns, ok := ctx.Value(namespaceContextKey{}).(string)
	if !ok || ns == "" {
		return "", fmt.Errorf("harness namespace is missing from context")
	}
	return ns, nil
}

// Fixture describes the inputs of a deterministic MigraineRelease fixture.
type Fixture struct {
	Namespace     string
	Name          string
	Tag           string
	MigrationTag  string
	DeployID      string
	DSNSecretName string
	ConfigMapName string
	SourceImage   string
	MigraineImage string
	HistoryLimit  *int32
}

// NewMigraineRelease builds a v1.MigraineRelease from a deterministic fixture.
func NewMigraineRelease(fixture Fixture) *v1.MigraineRelease {
	source := v1.SourceSpec{Path: "/migrations"}
	if fixture.ConfigMapName != "" {
		source.ConfigMapRef = &v1.ConfigMapRef{Name: fixture.ConfigMapName}
	} else {
		source.Image = fixture.SourceImage
	}
	image := fixture.MigraineImage
	if image == "" {
		image = configuredMigraineImage()
	}
	var tagFrom *v1.TagFrom
	if fixture.DeployID != "" {
		tagFrom = &v1.TagFrom{ConfigMapKeyRef: v1.ConfigMapKeyRef{
			Name: fixture.Name + "-deploy-id", Key: "deployId",
		}}
	}
	return &v1.MigraineRelease{
		TypeMeta: metav1.TypeMeta{
			APIVersion: v1.GroupVersion.String(),
			Kind:       releaseKindMigraine,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      fixture.Name,
			Namespace: fixture.Namespace,
		},
		Spec: v1.MigraineReleaseSpec{
			Tag:           fixture.Tag,
			DeployIDFrom:  tagFrom,
			Source:        source,
			MigraineImage: image,
			DSN: v1.DSNSpec{SecretRef: v1.SecretKeyRef{
				Name: fixture.DSNSecretName, Key: migraineDSNKey,
			}},
			HistoryLimit: fixture.HistoryLimit,
		},
	}
}

// Revision is one row of the migraine_revisions bookkeeping table.
type Revision struct {
	ID        string     `json:"id"`
	Tag       string     `json:"tag"`
	Name      string     `json:"name"`
	Checksum  string     `json:"checksum"`
	DownSQL   string     `json:"down_sql"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

// QueryRevisionState returns all migraine_revisions rows (active and
// soft-deleted) ordered by creation time for the namespace bound to ctx.
func QueryRevisionState(ctx context.Context) ([]Revision, error) {
	ns, err := NamespaceFromContext(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT COALESCE(json_agg(row_to_json(r) ORDER BY created_at), '[]'::json) FROM (
		SELECT id::text, tag, name, checksum, COALESCE(down_sql, '') AS down_sql, created_at, deleted_at
		FROM migraine_revisions
	) r;`
	raw, err := queryPostgres(ctx, ns, query)
	if err != nil {
		return nil, err
	}
	var revisions []Revision
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &revisions); err != nil {
		return nil, fmt.Errorf("decode migraine_revisions JSON: %w", err)
	}
	return revisions, nil
}

// LoadMigrationImage ensures imageRef is a pinned local image and loads it
// into the isolated Kind cluster. When MIGRAINE_CLI_ROOT is set, the real
// migraine CLI binary is built from that checkout before packaging the image.
func LoadMigrationImage(ctx context.Context, imageRef string) error {
	if err := validatePinnedImage(imageRef); err != nil {
		return err
	}
	cliRoot := os.Getenv("MIGRAINE_CLI_ROOT")
	if cliRoot != "" {
		if err := buildCLIFromCheckout(ctx, cliRoot, imageRef); err != nil {
			return err
		}
	} else if _, err := runCommand(exec.CommandContext(ctx, "docker", "image", "inspect", imageRef)); err != nil {
		return fmt.Errorf("local image %q not found and MIGRAINE_CLI_ROOT is unset: %w", imageRef, err)
	}
	if err := utils.LoadImageToKindClusterWithName(imageRef); err != nil {
		return fmt.Errorf("load image %q into Kind: %w", imageRef, err)
	}
	return nil
}

func buildCLIFromCheckout(ctx context.Context, cliRoot, imageRef string) error {
	tmpDir, err := os.MkdirTemp("", "migraine-cli-image-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	binPath := filepath.Join(tmpDir, "migraine")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", binPath, "./cmd/cli")
	build.Dir = cliRoot
	// The alpine base image uses musl, so the CLI must be statically linked.
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if _, err := runCommand(build); err != nil {
		return fmt.Errorf("build migraine CLI from %s: %w", cliRoot, err)
	}

	dockerfile := "FROM alpine:3.21\n" +
		"COPY migraine /usr/local/bin/migraine\n" +
		"USER 65532:65532\n" +
		"ENTRYPOINT [\"/usr/local/bin/migraine\"]\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	if _, err := runCommand(exec.CommandContext(ctx, "docker", "build", "-q", "-t", imageRef, tmpDir)); err != nil {
		return fmt.Errorf("package migraine CLI image %q: %w", imageRef, err)
	}
	return nil
}

func configuredMigraineImage() string {
	if v := os.Getenv("MIGRAINE_IMG"); v != "" {
		return v
	}
	return defaultMigraineImage
}

func configuredOperatorImage() string {
	if v := os.Getenv("OPERATOR_IMG"); v != "" {
		return v
	}
	return defaultOperatorImage
}

// validatePinnedImage rejects untagged references and the floating "latest" tag.
func validatePinnedImage(ref string) error {
	if ref == "" {
		return fmt.Errorf("image reference must not be empty")
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon < lastSlash || lastColon == len(ref)-1 {
		return fmt.Errorf("image reference %q must carry an explicit tag", ref)
	}
	if ref[lastColon+1:] == "latest" {
		return fmt.Errorf("image reference %q must not use the floating 'latest' tag", ref)
	}
	return nil
}

// requireKindContext fails fast if the current kubeconfig context is not the
// isolated Kind cluster selected for this run.
func requireKindContext(g gomega.Gomega) {
	cluster := os.Getenv("KIND_CLUSTER")
	if cluster == "" {
		cluster = "migraine-operator-test-e2e"
	}
	out, err := utils.Run(exec.Command("kubectl", "config", "current-context"))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	want := "kind-" + cluster
	g.Expect(strings.TrimSpace(out)).To(gomega.Equal(want),
		"refusing to run e2e against a non-isolated kubeconfig context")
}

func createHarnessNamespace(g gomega.Gomega, prefix string) string {
	suffix, err := randomHex(3)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	name := fmt.Sprintf("e2e-%s-%s", prefix, suffix)
	_, err = utils.Run(exec.Command("kubectl", "create", "namespace", name))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = utils.Run(exec.Command("kubectl", "label", "namespace", name,
		"pod-security.kubernetes.io/enforce=restricted"))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	return name
}

func cleanupHarnessNamespace(namespace string) {
	_, err := utils.Run(exec.Command("kubectl", "delete", "namespace", namespace,
		"--wait=true", "--timeout=180s"))
	if err != nil {
		_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "failed to delete harness namespace %s: %v\n", namespace, err)
	}
}

// rotatedCacheDirs tracks per-run kubectl discovery caches created when the
// e2e suite swaps CRD versions on the same Kind endpoint.
var rotatedCacheDirs []string

// rotateKubectlDiscoveryCache points KUBECACHEDIR at a fresh empty directory
// so kubectl re-reads the API discovery document after a CRD version swap.
func rotateKubectlDiscoveryCache(g gomega.Gomega) {
	dir, err := os.MkdirTemp("", "migraine-kubecache-*")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(os.Setenv("KUBECACHEDIR", dir)).To(gomega.Succeed())
	rotatedCacheDirs = append(rotatedCacheDirs, dir)
}

func cleanupRotatedDiscoveryCaches() {
	for _, dir := range rotatedCacheDirs {
		_ = os.RemoveAll(dir)
	}
	rotatedCacheDirs = nil
}

// ensureManagerForHarness installs CRDs and deploys the controller-manager so
// a standalone Go smoke test can run even when the Ginkgo Manager spec was
// filtered out (or already tore its installation down).
func ensureManagerForHarness(g gomega.Gomega) {
	_, err := utils.Run(exec.Command("make", "docker-build", "IMG="+managerImage))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(utils.LoadImageToKindClusterWithName(managerImage)).To(gomega.Succeed())

	_, err = utils.Run(exec.Command("make", "install"))
	g.Expect(err).NotTo(gomega.HaveOccurred())

	if _, err := utils.Run(exec.Command("kubectl", "get", "namespace", namespace)); err != nil {
		_, err = utils.Run(exec.Command("kubectl", "create", "namespace", namespace))
		g.Expect(err).NotTo(gomega.HaveOccurred())
	}
	_, err = utils.Run(exec.Command("kubectl", "label", "--overwrite", "namespace", namespace,
		"pod-security.kubernetes.io/enforce=restricted"))
	g.Expect(err).NotTo(gomega.HaveOccurred())

	_, err = utils.Run(exec.Command("make", "deploy", "IMG="+managerImage))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = utils.Run(exec.Command("kubectl", "wait", "--for=condition=Available",
		"deployment/migraine-operator-controller-manager", "-n", namespace, "--timeout=120s"))
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func cleanupManagerForHarness() {
	_, _ = utils.Run(exec.Command("make", "undeploy"))
	_, _ = utils.Run(exec.Command("make", "uninstall"))
	_, _ = utils.Run(exec.Command("kubectl", "delete", "namespace", namespace,
		"--ignore-not-found", "--wait=true", "--timeout=120s"))
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func randomHexName(prefix string) (string, error) {
	suffix, err := randomHex(4)
	if err != nil {
		return "", err
	}
	return prefix + "-" + suffix, nil
}

// runCommand executes cmd and strips any DSN values or passwords from output
// before it can surface in an error message or GinkgoWriter.
func runCommand(cmd *exec.Cmd) (string, error) {
	if cmd.Dir == "" {
		dir, _ := utils.GetProjectDir()
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	scrubbed := redactSecrets(string(out))
	if err != nil {
		return scrubbed, fmt.Errorf("command %s failed: %w: %s", cmd.Path, err, scrubbed)
	}
	return scrubbed, nil
}

func runKubectl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	return runCommand(cmd)
}

func redactSecrets(text string) string {
	out := text
	for _, key := range []string{"MIGRAINE_E2E_DSN", "POSTGRES_PASSWORD"} {
		if v := os.Getenv(key); v != "" {
			out = strings.ReplaceAll(out, v, "[REDACTED]")
		}
	}
	// Mask credentials inside any postgres://user:password@host URLs.
	for {
		idx := strings.Index(out, "postgres://")
		if idx < 0 {
			break
		}
		prefix := out[:idx+len("postgres://")]
		cred, tail, ok := strings.Cut(out[idx+len("postgres://"):], "@")
		if !ok {
			break
		}
		user, _, ok := strings.Cut(cred, ":")
		if !ok {
			break
		}
		out = prefix + user + ":[REDACTED]@" + tail
	}
	return out
}

func applyMigraineRelease(ctx context.Context, release *v1.MigraineRelease) error {
	if deployID := os.Getenv("E2E_DEPLOY_ID"); deployID != "" {
		release.Spec.DeployIDFrom = nil
	}
	payload, err := json.Marshal(release)
	if err != nil {
		return err
	}
	// Retry while the embedded conversion webhook finishes starting up.
	deadline := time.Now().Add(90 * time.Second)
	var lastErr error
	for {
		cmd := exec.CommandContext(ctx, "kubectl", "apply", "-f", "-")
		cmd.Stdin = bytes.NewReader(payload)
		if _, lastErr = runCommand(cmd); lastErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("apply MigraineRelease: %w", lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func waitForReleaseApplied(ctx context.Context, g gomega.Gomega, namespace, name string) {
	deadline := time.Now().Add(3 * time.Minute)
	var lastErr error
	for {
		if lastErr = checkReleasePhase(ctx, namespace, name); lastErr == nil {
			return
		}
		if errors.Is(lastErr, errReleaseFailed) || time.Now().After(deadline) {
			g.Expect(lastErr).NotTo(gomega.HaveOccurred(), collectHarnessDiagnostics(ctx, namespace, name))
			return
		}
		select {
		case <-ctx.Done():
			g.Expect(ctx.Err()).NotTo(gomega.HaveOccurred())
			return
		case <-time.After(2 * time.Second):
		}
	}
}

var errReleaseFailed = errors.New("migraine release failed")

func checkReleasePhase(ctx context.Context, namespace, name string) error {
	out, err := runKubectl(ctx, kubectlGet, "migrainerelease", name, "-n", namespace, "-o", "json")
	if err != nil {
		return err
	}
	var rel v1.MigraineRelease
	if err := json.Unmarshal([]byte(out), &rel); err != nil {
		return err
	}
	if rel.Status.Phase == v1.PhaseFailed {
		return fmt.Errorf("%w: release %s reason=%v", errReleaseFailed, name, rel.Status.Conditions)
	}
	if rel.Status.Phase != v1.PhaseApplied {
		return fmt.Errorf("release %s phase=%q", name, rel.Status.Phase)
	}
	return nil
}

// collectHarnessDiagnostics gathers release, Job, Pod, and operator logs with
// DSN credentials redacted. It is evaluated only on failure or timeout.
func collectHarnessDiagnostics(ctx context.Context, namespace, releaseName string) string {
	var buf bytes.Buffer
	for _, args := range [][]string{
		{kubectlGet, releaseKindMigraine, releaseName, "-n", namespace, "-o", "yaml"},
		{kubectlGet, "pods,jobs,events", "-n", namespace},
	} {
		appendKubectlOutput(ctx, &buf, args...)
	}
	pods, err := runKubectl(ctx, kubectlGet, "pods", "-n", namespace, "-o",
		"jsonpath={.items[*].metadata.name}")
	if err == nil {
		for pod := range strings.FieldsSeq(pods) {
			if !strings.HasPrefix(pod, "postgres-") {
				appendKubectlOutput(ctx, &buf, kubectlLogs, pod, "-n", namespace,
					"--all-containers", "--tail=100")
			}
		}
	}
	appendKubectlOutput(ctx, &buf, kubectlLogs, "-n", "migraine-operator-system",
		"-l", "control-plane=controller-manager", "-c", "manager", "--tail=150")
	return redactSecrets(buf.String())
}

func appendKubectlOutput(ctx context.Context, buf *bytes.Buffer, args ...string) {
	out, err := runKubectl(ctx, args...)
	if err != nil {
		_, _ = fmt.Fprintf(buf, "kubectl %s: %v\n", strings.Join(args, " "), err)
		return
	}
	_, _ = fmt.Fprintf(buf, "--- kubectl %s ---\n%s\n", strings.Join(args, " "), out)
}

func assertTableExists(ctx context.Context, g gomega.Gomega, namespace, table string) {
	out, err := queryPostgres(ctx, namespace,
		fmt.Sprintf("SELECT to_regclass('public.%s');", table))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(strings.TrimSpace(out)).To(gomega.Equal(table), "expected table %q to exist in PostgreSQL", table)
}

func assertNoDSNLeak(ctx context.Context, g gomega.Gomega, namespace, releaseName, dsnSecretName string) {
	dsnOut, err := runKubectl(ctx, "get", "secret", dsnSecretName, "-n", namespace,
		"-o", "jsonpath={.data."+migraineDSNKey+"}")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	decoded, err := base64.StdEncoding.DecodeString(dsnOut)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	password := extractPassword(string(decoded))
	g.Expect(password).NotTo(gomega.BeEmpty())

	for _, args := range [][]string{
		{"get", "migrainerelease", releaseName, "-n", namespace, "-o", "yaml"},
		{"logs", "-n", namespace, "-l", "migraine.gorangers.dev/release=" + releaseName, "--all-containers"},
	} {
		out, err := runKubectl(ctx, args...)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(out).NotTo(gomega.ContainSubstring(password))
	}
}

func extractPassword(dsn string) string {
	rest := strings.TrimPrefix(dsn, "postgres://")
	cred, _, ok := strings.Cut(rest, "@")
	if !ok {
		return ""
	}
	_, password, ok := strings.Cut(cred, ":")
	if !ok {
		return ""
	}
	return password
}

// buildTestdataCatalogueTarB64 packs test/e2e/testdata/migrations into the
// base64-encoded tar consumed by the operator's ConfigMap source.
func buildTestdataCatalogueTarB64() (string, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	// utils.Run chdirs the process to the repo root, so resolve testdata
	// relative to this source file rather than the mutable working directory.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("resolve testdata path")
	}
	root := filepath.Join(filepath.Dir(thisFile), "testdata", "migrations")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: rel, Mode: 0o644, Size: int64(len(data)),
		}); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		return "", err
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

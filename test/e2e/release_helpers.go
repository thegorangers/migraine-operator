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
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/onsi/gomega"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/test/utils"
)

const (
	defaultOperatorImage = "example.com/migraine-operator:v0.0.1"
	defaultMigraineImage = "migraine-e2e-cli:a7d1d4d"
	requiredCLIRevision  = "a7d1d4de4165785642c9b797d98628df7013033f"
	ociRevisionLabel     = "org.opencontainers.image.revision"
	migraineDSNKey       = "dsn"
	releaseKindMigraine  = "MigraineRelease"
	kubectlGet           = "get"
	kubectlLogs          = "logs"
	outputYAML           = "yaml"
	diagOperatorLogs     = "operator logs"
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

// LoadMigrationImage builds (or verifies) a pinned local CLI image whose
// OCI revision label matches the expected CLI commit, then loads it into Kind.
// When MIGRAINE_CLI_ROOT is set, its HEAD must equal MIGRAINE_CLI_REF (default
// requiredCLIRevision) and the checkout must be completely clean.
func LoadMigrationImage(ctx context.Context, imageRef string) error {
	if err := validatePinnedImage(imageRef); err != nil {
		return err
	}
	expectedRef := os.Getenv("MIGRAINE_CLI_REF")
	if expectedRef == "" {
		expectedRef = requiredCLIRevision
	}
	if cliRoot := os.Getenv("MIGRAINE_CLI_ROOT"); cliRoot != "" {
		revision, err := verifyCLICheckout(ctx, cliRoot, expectedRef)
		if err != nil {
			return err
		}
		if err := buildCLIFromCheckout(ctx, cliRoot, imageRef, revision); err != nil {
			return err
		}
		expectedRef = revision
	}
	labels, err := inspectImageLabels(ctx, imageRef)
	if err != nil {
		return fmt.Errorf("inspect local image %q (MIGRAINE_CLI_ROOT unset or build failed): %w", imageRef, err)
	}
	if err := verifyImageRevision(labels, expectedRef); err != nil {
		return fmt.Errorf("image %q failed source verification: %w", imageRef, err)
	}
	if err := utils.LoadImageToKindClusterWithName(imageRef); err != nil {
		return fmt.Errorf("load image %q into Kind: %w", imageRef, err)
	}
	return nil
}

func verifyCLICheckout(ctx context.Context, cliRoot, expectedRef string) (string, error) {
	head, err := gitOutput(ctx, cliRoot, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve CLI checkout HEAD: %w", err)
	}
	want, err := gitOutput(ctx, cliRoot, "rev-parse", "--verify", expectedRef+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve expected CLI ref %q: %w", expectedRef, err)
	}
	if head != want {
		return "", fmt.Errorf("CLI checkout HEAD %s does not match expected ref %s (%s)", head, expectedRef, want)
	}
	status, err := gitOutput(ctx, cliRoot, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("check CLI checkout cleanliness: %w", err)
	}
	if status != "" {
		return "", fmt.Errorf("CLI checkout %s has uncommitted or untracked changes", cliRoot)
	}
	return head, nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := runCommand(cmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func inspectImageLabels(ctx context.Context, imageRef string) (map[string]string, error) {
	format := "{{json .Config.Labels}}"
	out, err := runCommand(exec.CommandContext(ctx, "docker", "image", "inspect", "--format", format, imageRef))
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(trimmed), &labels); err != nil {
		return nil, fmt.Errorf("decode image labels: %w", err)
	}
	return labels, nil
}

func verifyImageRevision(labels map[string]string, expectedSHA string) error {
	if expectedSHA == "" {
		return fmt.Errorf("expected CLI revision is empty")
	}
	got := labels[ociRevisionLabel]
	if got == "" {
		return fmt.Errorf("image is missing required label %s", ociRevisionLabel)
	}
	if got != expectedSHA {
		return fmt.Errorf("image %s=%s does not match expected CLI commit %s", ociRevisionLabel, got, expectedSHA)
	}
	return nil
}

func buildCLIFromCheckout(ctx context.Context, cliRoot, imageRef, revision string) error {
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
		"LABEL " + ociRevisionLabel + "=" + revision + "\n" +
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
	if lastColon <= lastSlash || lastColon == len(ref)-1 {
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

func cleanupHarnessNamespace(g gomega.Gomega, namespace string) {
	_, err := utils.Run(exec.Command("kubectl", "delete", "namespace", namespace,
		"--wait=true", "--timeout=180s"))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to delete harness namespace %s", namespace)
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

func cleanupManagerForHarness(g gomega.Gomega) {
	_, err := utils.Run(exec.Command("make", "undeploy"))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to undeploy harness manager")
	// config/default already includes ../crd, so `make undeploy` removes the
	// CRDs too; keep the explicit uninstall idempotent while still checking errors.
	_, err = utils.Run(exec.Command("make", "uninstall", "ignore-not-found=true"))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to uninstall harness CRDs")
	_, err = utils.Run(exec.Command("kubectl", "delete", "namespace", namespace,
		"--ignore-not-found", "--wait=true", "--timeout=120s"))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to delete harness manager namespace")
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

// runCommand executes cmd and returns RAW, unredacted combined output so
// security assertions cannot be masked by redaction. Only error messages
// formatted for humans are redacted.
func runCommand(cmd *exec.Cmd) (string, error) {
	if cmd.Dir == "" {
		dir, _ := utils.GetProjectDir()
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("command %s failed: %w: %s", cmd.Path, err, redactSecrets(string(out)))
	}
	return string(out), nil
}

func runKubectl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	return runCommand(cmd)
}

var (
	secretsMu           sync.RWMutex
	knownSecrets        = make(map[string]struct{})
	postgresCredPattern = regexp.MustCompile(`(postgres://[^:/@\s]+:)[^@\s]*(@)`)
)

// registerSecret records a DSN and its password so human-facing diagnostics
// redact them even when a driver or tool echoes the password on its own.
// Raw assertion paths never consult this registry.
func registerSecret(dsn string) {
	if dsn == "" {
		return
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	knownSecrets[dsn] = struct{}{}
	if pw := extractPassword(dsn); len(pw) >= 8 {
		knownSecrets[pw] = struct{}{}
	}
}

func redactSecrets(text string) string {
	out := postgresCredPattern.ReplaceAllString(text, "${1}[REDACTED]${2}")
	secretsMu.RLock()
	defer secretsMu.RUnlock()
	for secret := range knownSecrets {
		out = strings.ReplaceAll(out, secret, "[REDACTED]")
	}
	for _, key := range []string{"MIGRAINE_E2E_DSN", "POSTGRES_PASSWORD"} {
		if v := os.Getenv(key); v != "" {
			out = strings.ReplaceAll(out, v, "[REDACTED]")
		}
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
			// Sanitize before Gomega prints the assertion error; raw Conditions
			// remain available only in the local 0600 diagnostics file.
			g.Expect(sanitizeError(lastErr)).NotTo(gomega.HaveOccurred(),
				collectHarnessDiagnostics(ctx, namespace, name))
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

// formatReleaseFailure builds the PhaseFailed error from the Ready condition
// with its message redacted so the early-failure path can never print a DSN.
func formatReleaseFailure(name string, conditions []metav1.Condition) error {
	for _, cond := range conditions {
		if cond.Type == v1.ConditionReady {
			return fmt.Errorf("%w: release %s reason=%s message=%s",
				errReleaseFailed, name, cond.Reason, redactSecrets(cond.Message))
		}
	}
	return fmt.Errorf("%w: release %s has no Ready condition", errReleaseFailed, name)
}

// sanitizeError strips registered DSNs, passwords, and inline postgres://
// credentials from any error text before it reaches a Ginkgo/Gomega log.
func sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errReleaseFailed) {
		return fmt.Errorf("%w: %s", errReleaseFailed, redactSecrets(err.Error()))
	}
	return errors.New(redactSecrets(err.Error()))
}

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
		return formatReleaseFailure(name, rel.Status.Conditions)
	}
	if rel.Status.Phase != v1.PhaseApplied {
		return fmt.Errorf("release %s phase=%q", name, rel.Status.Phase)
	}
	return nil
}

// collectHarnessDiagnostics gathers raw release, Job, Pod, event, and operator
// output, then returns a human-safe redacted view for failure messages.
func collectHarnessDiagnostics(ctx context.Context, namespace, releaseName string) string {
	return redactSecrets(collectHarnessDiagnosticsRaw(ctx, namespace, releaseName))
}

func collectHarnessDiagnosticsRaw(ctx context.Context, namespace, releaseName string) string {
	var buf bytes.Buffer
	if namespace != "" {
		for _, args := range [][]string{
			{kubectlGet, releaseKindMigraine, releaseName, "-n", namespace, "-o", outputYAML},
			{kubectlGet, "pods,jobs,events", "-n", namespace},
		} {
			appendKubectlOutput(ctx, &buf, args...)
		}
		for _, pod := range nonPostgresPods(ctx, namespace) {
			appendKubectlOutput(ctx, &buf, kubectlLogs, pod, "-n", namespace,
				"--all-containers", "--tail=100")
		}
	}
	appendKubectlOutput(ctx, &buf, kubectlLogs, "-n", "migraine-operator-system",
		"-l", "control-plane=controller-manager", "-c", "manager", "--tail=200")
	return buf.String()
}

// reportHarnessFailure preserves raw diagnostics in a private (0600) file
// under TMPDIR and returns only the redacted text plus the evidence path.
func reportHarnessFailure(ctx context.Context, namespace, releaseName string) string {
	raw := collectHarnessDiagnosticsRaw(ctx, namespace, releaseName)
	path, redacted, err := preserveRawDiagnostics(raw)
	if err != nil {
		return redacted + fmt.Sprintf("\n(could not preserve raw diagnostics: %v)\n", err)
	}
	return redacted + fmt.Sprintf("\n[raw diagnostics preserved at %s (mode 0600)]\n", path)
}

func preserveRawDiagnostics(raw string) (path, redacted string, err error) {
	redacted = redactSecrets(raw)
	f, err := os.CreateTemp("", "migraine-e2e-diagnostics-*.log")
	if err != nil {
		return "", redacted, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return "", redacted, err
	}
	_, werr := f.WriteString(raw)
	cerr := f.Close()
	if werr != nil {
		return "", redacted, werr
	}
	if cerr != nil {
		return "", redacted, cerr
	}
	return f.Name(), redacted, nil
}

func appendKubectlOutput(ctx context.Context, buf *bytes.Buffer, args ...string) {
	out, err := runKubectl(ctx, args...)
	if err != nil {
		_, _ = fmt.Fprintf(buf, "kubectl %s: %v\n", strings.Join(args, " "), err)
		return
	}
	_, _ = fmt.Fprintf(buf, "--- kubectl %s ---\n%s\n", strings.Join(args, " "), out)
}

func nonPostgresPods(ctx context.Context, namespace string) []string {
	pods, err := runKubectl(ctx, kubectlGet, "pods", "-n", namespace, "-o",
		"jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil
	}
	var names []string
	for pod := range strings.FieldsSeq(pods) {
		if !strings.HasPrefix(pod, "postgres-") {
			names = append(names, pod)
		}
	}
	return names
}

func assertTableExists(ctx context.Context, g gomega.Gomega, namespace, table string) {
	out, err := queryPostgres(ctx, namespace,
		fmt.Sprintf("SELECT to_regclass('public.%s');", table))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(strings.TrimSpace(out)).To(gomega.Equal(table), "expected table %q to exist in PostgreSQL", table)
}

// assertNoDSNInRawOutputs checks RAW, unredacted evidence. Callers must never
// pass redacted text here, or a real DSN/password leak would be hidden.
func assertNoDSNInRawOutputs(outputs map[string]string, dsn string) error {
	if dsn == "" {
		return fmt.Errorf("DSN is empty; cannot verify secret isolation")
	}
	password := extractPassword(dsn)
	if password == "" {
		return fmt.Errorf("DSN has no password component")
	}
	for source, raw := range outputs {
		if strings.Contains(raw, dsn) {
			return fmt.Errorf("full DSN leaked into %s", source)
		}
		if strings.Contains(raw, password) {
			return fmt.Errorf("DSN password leaked into %s", source)
		}
	}
	return nil
}

func assertNoDSNLeak(ctx context.Context, g gomega.Gomega, namespace, releaseName, dsnSecretName string) {
	dsnOut, err := runKubectl(ctx, kubectlGet, "secret", dsnSecretName, "-n", namespace,
		"-o", "jsonpath={.data."+migraineDSNKey+"}")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	decoded, err := base64.StdEncoding.DecodeString(dsnOut)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	dsn := string(decoded)

	rawOutputs := make(map[string]string)
	for key, args := range map[string][]string{
		"release yaml":      {kubectlGet, releaseKindMigraine, releaseName, "-n", namespace, "-o", outputYAML},
		"release status":    {kubectlGet, releaseKindMigraine, releaseName, "-n", namespace, "-o", "json"},
		"kubernetes events": {kubectlGet, "events", "-n", namespace, "-o", outputYAML},
		diagOperatorLogs: {kubectlLogs, "-n", "migraine-operator-system",
			"-l", "control-plane=controller-manager", "-c", "manager", "--tail=500"},
	} {
		out, err := runKubectl(ctx, args...)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		rawOutputs[key] = out
	}
	for _, pod := range nonPostgresPods(ctx, namespace) {
		out, err := runKubectl(ctx, kubectlLogs, pod, "-n", namespace, "--all-containers")
		g.Expect(err).NotTo(gomega.HaveOccurred())
		rawOutputs["migration pod "+pod+" logs"] = out
	}
	g.Expect(assertNoDSNInRawOutputs(rawOutputs, dsn)).To(gomega.Succeed(),
		"DSN leak detected; redacted diagnostics:\n%s", collectHarnessDiagnostics(ctx, namespace, releaseName))
}

func assertMigrationEventsRecorded(ctx context.Context, g gomega.Gomega, namespace, releaseName string) {
	// events.k8s.io/v1 does not support the involvedObject.name field selector,
	// so list the isolated namespace's Events and filter by Regarding in Go.
	out, err := runKubectl(ctx, kubectlGet, "events.events.k8s.io", "-n", namespace, "-o", "json")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	var list eventsv1.EventList
	g.Expect(json.Unmarshal([]byte(out), &list)).To(gomega.Succeed())
	reasons := make(map[string]bool)
	for _, ev := range list.Items {
		if ev.Regarding.Name == releaseName && ev.Regarding.Kind == releaseKindMigraine {
			reasons[ev.Reason] = true
		}
	}
	g.Expect(reasons).To(gomega.HaveKey("MigrationStarted"), "expected events.k8s.io MigrationStarted event")
	g.Expect(reasons).To(gomega.HaveKey("MigrationApplied"), "expected events.k8s.io MigrationApplied event")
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

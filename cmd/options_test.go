package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/yaml"
)

func TestParseWatchNamespaces(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{name: "empty means cluster-wide", raw: "", want: nil},
		{name: "only commas and spaces", raw: " , , ", want: nil},
		{name: "single namespace", raw: "team-a", want: []string{"team-a"}},
		{
			name: "trims whitespace, drops empty entries and deduplicates",
			raw:  " team-a,team-b,team-a,, team-c ,team-b ",
			want: []string{"team-a", "team-b", "team-c"},
		},
		{name: "invalid namespace with inner space", raw: "team a", wantErr: true},
		{name: "invalid uppercase namespace", raw: "Team-A", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseWatchNamespaces(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestManagerOptionsWatchNamespaces(t *testing.T) {
	t.Parallel()

	for _, empty := range [][]string{nil, {}} {
		opts := managerOptions(empty)
		assert.Nil(t, opts.Cache.DefaultNamespaces, "cluster-wide mode must not set DefaultNamespaces")
		assert.Equal(t, "migraine-operator.gorangers.dev", opts.LeaderElectionID)
		assert.NotNil(t, opts.Scheme)
	}

	opts := managerOptions([]string{"team-a", "team-b", "team-a"})
	require.Len(t, opts.Cache.DefaultNamespaces, 2)
	for _, ns := range []string{"team-a", "team-b"} {
		cfg, ok := opts.Cache.DefaultNamespaces[ns]
		assert.True(t, ok, "expected namespace %q in DefaultNamespaces", ns)
		assert.Equal(t, cache.Config{}, cfg)
	}
}

// TestNamespacedRBACRender renders the namespaced installation fixture and
// verifies the privilege split: cluster-scoped RBAC keeps only CRD and
// admission-webhook configuration rights; working resources (including any
// Secret access) are confined to namespace-scoped Roles.
func TestNamespacedRBACRender(t *testing.T) {
	t.Parallel()

	kustomize := filepath.Join("..", "bin", "kustomize")
	if _, err := os.Stat(kustomize); err != nil {
		t.Skipf("kustomize binary not built at %s (run make kustomize): %v", kustomize, err)
	}

	out := buildKustomize(t, kustomize, filepath.Join("..", "hack", "testdata", "with-namespaced"))
	watched := buildKustomize(t, kustomize, filepath.Join("..", "hack", "testdata", "with-namespaced", "watched"))
	out = append(append(out, []byte("\n---\n")...), watched...)

	clusterRoles := map[string]rbacv1.ClusterRole{}
	var clusterRoleBindings []rbacv1.ClusterRoleBinding
	var roles []rbacv1.Role
	var roleBindings []rbacv1.RoleBinding
	var deployments []appsv1.Deployment

	for doc := range bytes.SplitSeq(out, []byte("\n---\n")) {
		var tm struct {
			Kind string `json:"kind"`
		}
		require.NoError(t, yaml.Unmarshal(doc, &tm))
		switch tm.Kind {
		case "Deployment":
			var d appsv1.Deployment
			require.NoError(t, yaml.Unmarshal(doc, &d))
			deployments = append(deployments, d)
		case "ClusterRole":
			var cr rbacv1.ClusterRole
			require.NoError(t, yaml.Unmarshal(doc, &cr))
			clusterRoles[cr.Name] = cr
		case "ClusterRoleBinding":
			var crb rbacv1.ClusterRoleBinding
			require.NoError(t, yaml.Unmarshal(doc, &crb))
			clusterRoleBindings = append(clusterRoleBindings, crb)
		case "Role":
			var r rbacv1.Role
			require.NoError(t, yaml.Unmarshal(doc, &r))
			roles = append(roles, r)
		case "RoleBinding":
			var rb rbacv1.RoleBinding
			require.NoError(t, yaml.Unmarshal(doc, &rb))
			roleBindings = append(roleBindings, rb)
		}
	}

	managerCR, ok := clusterRoles["migraine-operator-manager-role"]
	require.True(t, ok, "rendered namespaced manifests must contain manager ClusterRole")
	assert.Equal(t, []string{"admissionregistration.k8s.io", "apiextensions.k8s.io"}, ruleGroups(managerCR.Rules),
		"namespaced ClusterRole must keep only CRD and webhook configuration rules")

	for _, crb := range clusterRoleBindings {
		bound, found := clusterRoles[crb.RoleRef.Name]
		require.True(t, found, "ClusterRoleBinding %s references unknown ClusterRole %s", crb.Name, crb.RoleRef.Name)
		assert.NotContains(t, ruleGroups(bound.Rules), "migraine.gorangers.dev",
			"ClusterRoleBinding %s must not grant working-resource rights", crb.Name)
		assert.NotContains(t, ruleResources(bound.Rules), "secrets",
			"ClusterRoleBinding %s must not grant Secret access", crb.Name)
	}

	var workingRoles []rbacv1.Role
	var certRoles []rbacv1.Role
	for _, r := range roles {
		if r.Name == "migraine-operator-leader-election-role" {
			continue
		}
		if hasResource(r.Rules, "secrets") {
			certRoles = append(certRoles, r)
		} else {
			workingRoles = append(workingRoles, r)
		}
	}

	require.NotEmpty(t, workingRoles, "expected namespace-scoped working Role(s)")
	namespaces := make([]string, 0, len(workingRoles))
	for _, r := range workingRoles {
		assert.NotEmpty(t, r.Namespace, "working Role must be namespaced")
		namespaces = append(namespaces, r.Namespace)
		assert.Contains(t, ruleGroups(r.Rules), "migraine.gorangers.dev")
		assert.NotContains(t, ruleResources(r.Rules), "secrets",
			"working reconciliation must not read Secrets (namespace %s)", r.Namespace)
		assert.NotContains(t, ruleGroups(r.Rules), "apiextensions.k8s.io")
		assert.NotContains(t, ruleGroups(r.Rules), "admissionregistration.k8s.io")
	}
	assert.Contains(t, namespaces, "migraine-operator-system")
	assert.Contains(t, namespaces, "team-a", "watched namespace must receive the working Role")

	require.Len(t, certRoles, 1, "exactly one Role should grant Secret access for the webhook cert")
	assert.Equal(t, "migraine-operator-system", certRoles[0].Namespace,
		"Secret access must be limited to the operator namespace")

	var watchedSecretBindings int
	for _, rb := range roleBindings {
		for _, certRole := range certRoles {
			if rb.RoleRef.Name == certRole.Name && rb.Namespace != certRole.Namespace {
				watchedSecretBindings++
			}
		}
	}
	assert.Zero(t, watchedSecretBindings, "cert Secret Role must not be bound outside the operator namespace")

	require.Len(t, deployments, 1)
	managerContainer := deployments[0].Spec.Template.Spec.Containers[0]
	assert.Contains(t, managerContainer.Args, "--watch-namespaces=$(WATCH_NAMESPACES)")
	var watchEnv *corev1.EnvVar
	for i := range managerContainer.Env {
		if managerContainer.Env[i].Name == "WATCH_NAMESPACES" {
			watchEnv = &managerContainer.Env[i]
		}
	}
	require.NotNil(t, watchEnv, "manager container must expose WATCH_NAMESPACES")
	assert.Equal(t, "team-a", watchEnv.Value)

	// Guard against drift between the working markers (ClusterRole in
	// config/default) and the hand-maintained namespaced working Role.
	baseCRs := parseManagerClusterRole(t, buildKustomize(t, kustomize, filepath.Join("..", "config", "default")))
	var baseWorkingRules []rbacv1.PolicyRule
	for _, r := range baseCRs.Rules {
		groups := ruleGroups([]rbacv1.PolicyRule{r})
		if groups[0] == "" || groups[0] == "batch" || groups[0] == "migraine.gorangers.dev" {
			baseWorkingRules = append(baseWorkingRules, r)
		}
	}
	assert.Equal(t, baseWorkingRules, workingRoles[0].Rules,
		"namespaced working Role rules must match the working subset of the generated ClusterRole")
}

func buildKustomize(t *testing.T, kustomize, dir string) []byte {
	t.Helper()
	out, err := exec.Command(kustomize, "build", "--load-restrictor=LoadRestrictionsNone", dir).CombinedOutput()
	require.NoError(t, err, "kustomize build %s failed: %s", dir, out)
	return out
}

func parseManagerClusterRole(t *testing.T, raw []byte) rbacv1.ClusterRole {
	t.Helper()
	for doc := range bytes.SplitSeq(raw, []byte("\n---\n")) {
		var cr rbacv1.ClusterRole
		require.NoError(t, yaml.Unmarshal(doc, &cr))
		if cr.Kind == "ClusterRole" && cr.Name == "migraine-operator-manager-role" {
			return cr
		}
	}
	t.Fatal("migraine-operator-manager-role ClusterRole not found")
	return rbacv1.ClusterRole{}
}

func ruleGroups(rules []rbacv1.PolicyRule) []string {
	var groups []string
	for _, r := range rules {
		for _, g := range r.APIGroups {
			if !slices.Contains(groups, g) {
				groups = append(groups, g)
			}
		}
	}
	return groups
}

func ruleResources(rules []rbacv1.PolicyRule) []string {
	var res []string
	for _, r := range rules {
		for _, name := range r.Resources {
			if !slices.Contains(res, name) {
				res = append(res, name)
			}
		}
	}
	return res
}

func hasResource(rules []rbacv1.PolicyRule, resource string) bool {
	return slices.Contains(ruleResources(rules), resource)
}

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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/thegorangers/migraine-operator/test/utils"
)

// TestAdmissionValidatesAllServedVersions exercises the mutating and
// validating admission webhooks through the real kube-apiserver for each
// served MigraineRelease version (v1, v1alpha1, v1beta1). The CRD OpenAPI
// schema permits image+configMapRef together, so only the validating webhook
// can reject it, and the mutating webhook is responsible for defaulting path.
func TestAdmissionValidatesAllServedVersions(t *testing.T) {
	setupWorkflowManager(t)
	g := NewWithT(t)
	ctx := context.Background()
	ns := createHarnessNamespace(g, "admission")
	defer cleanupHarnessNamespace(g, ns)

	for _, ver := range []string{"v1", "v1beta1", "v1alpha1"} {
		t.Run(ver, func(t *testing.T) {
			manifest := fmt.Sprintf(`apiVersion: migraine.gorangers.dev/%s
kind: MigraineRelease
metadata:
  name: invalid-both
  namespace: %s
spec:
  tag: v1.0.0
  source:
    image: example.com/app:v1
    configMapRef:
      name: catalogue
  dsn:
    secretRef:
      name: db
      key: dsn
`, ver, ns)
			cmd := exec.CommandContext(ctx, "kubectl", "apply", "-f", "-")
			cmd.Stdin = bytes.NewBufferString(manifest)
			out, err := utils.Run(cmd)
			g.Expect(err).To(HaveOccurred(), "invalid create via %s must be denied by the validating webhook: %s", ver, out)
			g.Expect(out).To(ContainSubstring("mutually exclusive"), "unexpected rejection for %s: %s", ver, out)
		})
	}

	// A valid v1beta1 create must pass conversion + validating admission and
	// receive the mutating webhook's default source.path.
	valid := fmt.Sprintf(`apiVersion: migraine.gorangers.dev/v1beta1
kind: MigraineRelease
metadata:
  name: beta-defaulted
  namespace: %s
spec:
  tag: v1.0.0
  source:
    image: example.com/app:v1
  dsn:
    secretRef:
      name: db
      key: dsn
`, ns)
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "-f", "-")
	cmd.Stdin = bytes.NewBufferString(valid)
	out, err := utils.Run(cmd)
	g.Expect(err).NotTo(HaveOccurred(), "valid v1beta1 create failed: %s", out)

	raw, err := runKubectl(ctx, kubectlGet, "migrainerelease", "beta-defaulted", "-n", ns, "-o", "json")
	g.Expect(err).NotTo(HaveOccurred())
	var obj unstructured.Unstructured
	g.Expect(json.Unmarshal([]byte(raw), &obj)).To(Succeed())
	path, found, err := unstructured.NestedString(obj.Object, "spec", "source", "path")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(path).To(Equal("/migrations"))
}

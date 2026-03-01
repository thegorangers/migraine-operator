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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMigraineReleaseSpec(t *testing.T) {
	release := &MigraineRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-release",
			Namespace: "default",
		},
		Spec: MigraineReleaseSpec{
			Tag: "v1.2.0",
			Source: SourceSpec{
				Image: "registry.example.com/my-service",
				Path:  "/migrations",
			},
			MigraineImage: "ghcr.io/thegorangers/migraine:alpine",
			DSN: DSNSpec{
				SecretRef: SecretKeyRef{
					Name: "my-db-creds",
					Key:  "dsn",
				},
			},
		},
	}

	assert.Equal(t, "v1.2.0", release.Spec.Tag)
	assert.Equal(t, "registry.example.com/my-service", release.Spec.Source.Image)
	assert.Equal(t, "/migrations", release.Spec.Source.Path)
	assert.Equal(t, "my-db-creds", release.Spec.DSN.SecretRef.Name)
}

func TestMigraineReleaseStatus(t *testing.T) {
	release := &MigraineRelease{}
	release.Status.Phase = PhasePending
	release.Status.CurrentTag = ""

	assert.Equal(t, MigraineReleasePhase("Pending"), release.Status.Phase)
	assert.Empty(t, release.Status.CurrentTag)
}

func TestPhaseConstants(t *testing.T) {
	phases := []MigraineReleasePhase{PhasePending, PhaseRunning, PhaseApplied, PhaseFailed}
	expected := []string{"Pending", "Running", "Applied", "Failed"}

	require.Len(t, phases, len(expected))
	for i, p := range phases {
		assert.Equal(t, expected[i], string(p))
	}
}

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

package v1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
	v1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
	v1beta1 "github.com/thegorangers/migraine-operator/api/v1beta1"
)

var _ = Describe("MigraineRelease Webhook", func() {
	var (
		obj       *migrainev1.MigraineRelease
		oldObj    *migrainev1.MigraineRelease
		validator MigraineReleaseCustomValidator
		defaulter MigraineReleaseCustomDefaulter
	)

	validSpec := func() migrainev1.MigraineReleaseSpec {
		return migrainev1.MigraineReleaseSpec{
			Tag:    "v1",
			Source: migrainev1.SourceSpec{Image: "foo:v1"},
			DSN:    migrainev1.DSNSpec{SecretRef: migrainev1.SecretKeyRef{Name: "db", Key: "dsn"}},
		}
	}

	BeforeEach(func() {
		obj = &migrainev1.MigraineRelease{Spec: validSpec()}
		oldObj = &migrainev1.MigraineRelease{Spec: validSpec()}
		validator = MigraineReleaseCustomValidator{}
		defaulter = MigraineReleaseCustomDefaulter{}
	})

	Context("Validating webhook", func() {
		It("rejects setting both image and configMapRef", func() {
			obj.Spec.Source.ConfigMapRef = &migrainev1.ConfigMapRef{Name: "src"}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("mutually exclusive")))
		})

		It("requires a migration source", func() {
			obj.Spec.Source = migrainev1.SourceSpec{}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("source")))
		})

		It("requires tag or tagFrom", func() {
			obj.Spec.Tag = ""
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("tag")))
		})

		It("rejects setting both tag and tagFrom", func() {
			obj.Spec.TagFrom = &migrainev1.TagFrom{
				ConfigMapKeyRef: migrainev1.ConfigMapKeyRef{Name: "cm", Key: "tag"},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("mutually exclusive")))
		})

		It("requires DSN secretRef name and key", func() {
			obj.Spec.DSN.SecretRef.Key = ""
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("dsn")))
		})

		It("accepts a valid release", func() {
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects changing the DSN secret name on update but allows key rotation", func() {
			newObj := obj.DeepCopy()
			newObj.Spec.DSN.SecretRef.Name = "new-secret"
			_, err := validator.ValidateUpdate(ctx, oldObj, newObj)
			Expect(err).To(MatchError(ContainSubstring("immutable")))

			newObj.Spec.DSN.SecretRef.Name = "db"
			newObj.Spec.DSN.SecretRef.Key = "dsn-v2"
			_, err = validator.ValidateUpdate(ctx, oldObj, newObj)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Defaulting webhook", func() {
		It("fills source.path for image sources when unset", func() {
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.Source.Path).To(Equal("/migrations"))
		})

		It("preserves an explicit source.path", func() {
			obj.Spec.Source.Path = "/custom"
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.Source.Path).To(Equal("/custom"))
		})

		It("does not set source.path for ConfigMap sources", func() {
			obj.Spec.Source = migrainev1.SourceSpec{ConfigMapRef: &migrainev1.ConfigMapRef{Name: "src"}}
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.Source.Path).To(BeEmpty())
		})
	})

	Context("Served alpha and beta versions through the v1 hub", func() {
		It("validates a v1beta1 create through conversion + the v1 validating webhook", func() {
			// The CRD OpenAPI schema alone allows image + configMapRef together;
			// only the validating webhook rejects it. If this create fails, the
			// API server converted v1beta1 -> v1 and invoked the v1 webhook.
			beta := &v1beta1.MigraineRelease{}
			beta.Name = "beta-invalid"
			beta.Namespace = "default"
			beta.Spec = v1beta1.MigraineReleaseSpec{
				Tag: "v1",
				Source: v1beta1.SourceSpec{
					Image:        "foo:v1",
					ConfigMapRef: &v1beta1.ConfigMapRef{Name: "src"},
				},
				DSN: v1beta1.DSNSpec{SecretRef: v1beta1.SecretKeyRef{Name: "db", Key: "dsn"}},
			}
			err := k8sClient.Create(ctx, beta)
			Expect(err).To(MatchError(ContainSubstring("mutually exclusive")))
		})

		It("round-trips a v1alpha1 resource through the v1 storage version", func() {
			alpha := &v1alpha1.MigraineRelease{}
			alpha.Name = "alpha-roundtrip"
			alpha.Namespace = "default"
			alpha.Spec = v1alpha1.MigraineReleaseSpec{
				Tag:    "v1.2.3",
				Source: v1alpha1.SourceSpec{Image: "foo:v1"},
				DSN:    v1alpha1.DSNSpec{SecretRef: v1alpha1.SecretKeyRef{Name: "db", Key: "dsn"}},
			}
			Expect(k8sClient.Create(ctx, alpha)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, alpha) })

			var hub migrainev1.MigraineRelease
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: alpha.Name, Namespace: alpha.Namespace}, &hub)).To(Succeed())
			Expect(hub.Spec.Tag).To(Equal("v1.2.3"))
			Expect(hub.Spec.Source.Path).To(Equal("/migrations"))
		})
	})
})

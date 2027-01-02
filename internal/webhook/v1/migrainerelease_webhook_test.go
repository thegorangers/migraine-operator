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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
		It("allows finalizer cleanup on a stored invalid digest without allowing spec edits", func() {
			oldObj.Spec.Source.Image = "example.org/catalogue@sha256:bad"
			oldObj.Finalizers = []string{"example.org/cleanup"}
			obj = oldObj.DeepCopy()
			obj.Finalizers = nil
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
			obj.Spec.Tag = "other"
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
		})

		It("accepts pinned catalogue images and rejects malformed or ambiguous digests", func() {
			digest := "sha256:" + strings.Repeat("a", 64)
			obj.Spec.Source.Image = "example.org:5000/catalogue@" + digest
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			for _, image := range []string{"repo@", "repo@sha256:abc", "repo@sha256:" + strings.Repeat("G", 64),
				"repo@sha256:" + strings.Repeat("A", 64), "repo@sha256:" + strings.Repeat("a", 63),
				"repo@sha256:" + strings.Repeat("a", 65), "repo@sha512:" + strings.Repeat("a", 128),
				"@" + digest, "repo:tag@" + digest, "repo@" + digest + ":tag", "bad name@" + digest} {
				obj.Spec.Source.Image = image
				_, err = validator.ValidateCreate(ctx, obj)
				Expect(err).To(MatchError(ContainSubstring("spec.source.image")), image)
				_, err = validator.ValidateUpdate(ctx, oldObj, obj)
				Expect(err).To(HaveOccurred(), image)
			}
		})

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

	Context("Admission rules across every served version", func() {
		It("registers mutating and validating rules for v1, v1alpha1, and v1beta1", func() {
			var mut admissionv1.MutatingWebhookConfiguration
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "mutating-webhook-configuration"}, &mut)).To(Succeed())
			var val admissionv1.ValidatingWebhookConfiguration
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "validating-webhook-configuration"}, &val)).To(Succeed())
			for _, rule := range append(mut.Webhooks[0].Rules, val.Webhooks[0].Rules...) {
				Expect(rule.APIVersions).To(ConsistOf("v1", "v1alpha1", "v1beta1"))
			}
		})

		for _, apiVersion := range []string{"migraine.gorangers.dev/v1", "migraine.gorangers.dev/v1beta1", "migraine.gorangers.dev/v1alpha1"} {
			It("rejects invalid creates and DSN secret renames through "+apiVersion, func() {
				newObj := func(name string, spec map[string]any) *unstructured.Unstructured {
					return &unstructured.Unstructured{Object: map[string]any{
						"apiVersion": apiVersion,
						"kind":       "MigraineRelease",
						"metadata":   map[string]any{"name": name, "namespace": "default"},
						"spec":       spec,
					}}
				}
				baseSpec := map[string]any{
					"tag":    "v1.0.0",
					"source": map[string]any{"image": "foo:v1"},
					"dsn":    map[string]any{"secretRef": map[string]any{"name": "db", "key": "dsn"}},
				}
				invalid := map[string]any{
					"tag": "v1.0.0",
					"source": map[string]any{
						"image":        "foo:v1",
						"configMapRef": map[string]any{"name": "src"},
					},
					"dsn": map[string]any{"secretRef": map[string]any{"name": "db", "key": "dsn"}},
				}
				err := k8sClient.Create(ctx, newObj("bad-source", invalid))
				Expect(err).To(MatchError(ContainSubstring("mutually exclusive")), apiVersion)

				noTag := map[string]any{
					"source": map[string]any{"image": "foo:v1"},
					"dsn":    map[string]any{"secretRef": map[string]any{"name": "db", "key": "dsn"}},
				}
				err = k8sClient.Create(ctx, newObj("no-tag", noTag))
				Expect(err).To(MatchError(ContainSubstring("tag")), apiVersion)

				valid := newObj("valid-"+strings.TrimPrefix(apiVersion, "migraine.gorangers.dev/"), baseSpec)
				pinned := valid.DeepCopy()
				pinned.SetName("pinned-" + strings.TrimPrefix(apiVersion, "migraine.gorangers.dev/"))
				image := "registry.example.org:5000/catalogue@sha256:" + strings.Repeat("a", 64)
				Expect(unstructured.SetNestedField(pinned.Object, image, "spec", "source", "image")).To(Succeed())
				Expect(k8sClient.Create(ctx, pinned)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, pinned) })
				actual, found, err := unstructured.NestedString(pinned.Object, "spec", "source", "image")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				Expect(actual).To(Equal(image))
				invalidPin := pinned.DeepCopy()
				Expect(unstructured.SetNestedField(invalidPin.Object, "repo@sha256:bad", "spec", "source", "image")).To(Succeed())
				Expect(k8sClient.Update(ctx, invalidPin)).To(MatchError(ContainSubstring("spec.source.image")))

				Expect(k8sClient.Create(ctx, valid)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, valid) })
				// Confirm defaulting ran through the mutating webhook for this served version.
				specMap, found, _ := unstructured.NestedMap(valid.Object, "spec")
				Expect(found).To(BeTrue())
				Expect(specMap["source"]).To(HaveKeyWithValue("path", "/migrations"))

				renamed := valid.DeepCopy()
				specMap, _, _ = unstructured.NestedMap(renamed.Object, "spec")
				specMap["dsn"] = map[string]any{"secretRef": map[string]any{"name": "other-db", "key": "dsn"}}
				_ = unstructured.SetNestedMap(renamed.Object, specMap, "spec")
				err = k8sClient.Update(ctx, renamed)
				Expect(err).To(MatchError(ContainSubstring("immutable")), apiVersion)
			})
		}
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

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

// Package v1 implements validating, defaulting, and conversion webhooks
// for the MigraineRelease v1 CRD (the storage version and conversion hub).
package v1

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	migrainev1 "github.com/thegorangers/migraine-operator/api/v1"
	"github.com/thegorangers/migraine-operator/internal/sourceimage"
)

// SetupMigraineReleaseWebhookWithManager registers the validating, defaulting,
// and conversion webhooks for MigraineRelease with the manager. Called from
// cmd/main.go.
func SetupMigraineReleaseWebhookWithManager(mgr ctrl.Manager) error {
	registerVersionedAdmissionWebhooks(mgr)
	return ctrl.NewWebhookManagedBy(mgr, &migrainev1.MigraineRelease{}).
		WithDefaulter(&MigraineReleaseCustomDefaulter{}).
		WithValidator(&MigraineReleaseCustomValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-migraine-gorangers-dev-v1-migrainerelease,mutating=true,failurePolicy=fail,sideEffects=None,groups=migraine.gorangers.dev,resources=migrainereleases,verbs=create;update,versions=v1;v1alpha1;v1beta1,name=mmigrainerelease-v1.kb.io,admissionReviewVersions=v1

// MigraineReleaseCustomDefaulter applies defaults to MigraineRelease objects
// on admission. Today: fills spec.source.path with "/migrations" when source
// is an image and the path is unset. Mirrors the kubebuilder default marker
// so older API clients still get the default applied server-side.
type MigraineReleaseCustomDefaulter struct{}

// Default implements webhook.CustomDefaulter so a webhook will be registered
// for the Kind MigraineRelease.
func (d *MigraineReleaseCustomDefaulter) Default(_ context.Context, mr *migrainev1.MigraineRelease) error {
	// Default Source.Path only on image-source. Skip the defaulting if
	// ConfigMapRef is also set — the validator will reject the object as
	// mutually-exclusive, and a defaulted Path on the rejected echo would
	// be misleading during debugging.
	if mr.Spec.Source.Image != "" && mr.Spec.Source.ConfigMapRef == nil && mr.Spec.Source.Path == "" {
		mr.Spec.Source.Path = "/migrations"
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-migraine-gorangers-dev-v1-migrainerelease,mutating=false,failurePolicy=fail,sideEffects=None,groups=migraine.gorangers.dev,resources=migrainereleases,verbs=create;update,versions=v1;v1alpha1;v1beta1,name=vmigrainerelease-v1.kb.io,admissionReviewVersions=v1

// MigraineReleaseCustomValidator implements admission validation for
// MigraineRelease.
//
// Rules:
//   - exactly one of spec.tag / spec.tagFrom must be set
//   - spec.source must specify exactly one of image / configMapRef
//   - spec.dsn.secretRef.name and key must be set
//   - spec.dsn.secretRef.name is immutable post-creation (rotation requires
//     a new MigraineRelease + delete-old to avoid migrating against a
//     surprise database)
type MigraineReleaseCustomValidator struct{}

// ValidateCreate implements webhook.CustomValidator for MigraineRelease creation.
func (v *MigraineReleaseCustomValidator) ValidateCreate(_ context.Context, mr *migrainev1.MigraineRelease) (admission.Warnings, error) {
	return nil, validateSpec(&mr.Spec)
}

// ValidateUpdate implements webhook.CustomValidator for MigraineRelease updates.
func (v *MigraineReleaseCustomValidator) ValidateUpdate(_ context.Context, oldMR, newMR *migrainev1.MigraineRelease) (admission.Warnings, error) {
	// Stored references may predate digest validation. Metadata-only updates
	// must still allow the controller to add and remove its finalizer.
	if equality.Semantic.DeepEqual(oldMR.Spec, newMR.Spec) {
		return nil, nil
	}
	if oldMR.Spec.DSN.SecretRef.Name != "" &&
		oldMR.Spec.DSN.SecretRef.Name != newMR.Spec.DSN.SecretRef.Name {
		return nil, errors.New("spec.dsn.secretRef.name is immutable post-creation")
	}
	return nil, validateSpec(&newMR.Spec)
}

// ValidateDelete implements webhook.CustomValidator for MigraineRelease deletion.
func (v *MigraineReleaseCustomValidator) ValidateDelete(_ context.Context, _ *migrainev1.MigraineRelease) (admission.Warnings, error) {
	return nil, nil
}

func validateSpec(spec *migrainev1.MigraineReleaseSpec) error {
	// source must specify exactly one of image / configMapRef
	hasImage := spec.Source.Image != ""
	hasCM := spec.Source.ConfigMapRef != nil
	switch {
	case !hasImage && !hasCM:
		return errors.New("spec.source must set either image or configMapRef")
	case hasImage && hasCM:
		return errors.New("spec.source.image and spec.source.configMapRef are mutually exclusive")
	}

	if err := sourceimage.Validate(spec.Source.Image); err != nil {
		return err
	}

	// exactly one of tag / tagFrom
	hasTag := spec.Tag != ""
	hasTagFrom := spec.TagFrom != nil
	switch {
	case !hasTag && !hasTagFrom:
		return errors.New("spec.tag or spec.tagFrom is required")
	case hasTag && hasTagFrom:
		return errors.New("spec.tag and spec.tagFrom are mutually exclusive")
	}

	if spec.DSN.SecretRef.Name == "" {
		return errors.New("spec.dsn.secretRef.name is required")
	}
	if spec.DSN.SecretRef.Key == "" {
		return errors.New("spec.dsn.secretRef.key is required")
	}
	return nil
}
